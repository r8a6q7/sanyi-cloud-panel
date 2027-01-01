// 其余模块 API：文件、计划任务、防火墙、SSL、Docker、应用商店、设置。
package main

import (
	"bufio"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------- 文件 ----------
func safePath(rel string) (string, error) {
	if rel == "" {
		rel = "."
	}
	base, err := filepath.Abs(NginxWebRoot)
	if err != nil {
		return "", err
	}
	// 用户从别处复制来一个完整路径时，别把它当相对路径又拼一层：
	// /www/wwwroot/site 会被拼成 /www/wwwroot/www/wwwroot/site，看着"创建成功"，
	// 目录却不在他看的地方。落在站点根内的绝对路径直接认，根外的照旧拒绝。
	if filepath.IsAbs(rel) {
		clean := filepath.Clean(rel)
		switch {
		case clean == string(filepath.Separator):
			// 有人习惯把站点根写成 "/"。这本来就是根，不是"跑到网站外面"。
			rel = "."
		case withinDir(clean, base):
			if r, e := filepath.Rel(base, clean); e == nil {
				rel = r
			}
		default:
			return "", os.ErrPermission
		}
	}
	p, err := filepath.Abs(filepath.Join(base, rel))
	if err != nil {
		return "", err
	}
	if !withinDir(p, base) {
		return "", os.ErrPermission
	}
	// 软链二次校验：站点目录里可能本来就放着符号链接（如 current -> releases/x），
	// 只看字面路径会被软链带出站点根，进而以 root 身份读写 /etc 等目录。
	realBase := base
	if rb, e := filepath.EvalSymlinks(base); e == nil {
		realBase = rb
	}
	// 目标已存在：校验它解析软链后的真实位置；
	// 目标还不存在（新建文件/目录）：校验其父目录的真实位置。
	if rp, e := filepath.EvalSymlinks(p); e == nil {
		if !withinDir(rp, realBase) {
			return "", os.ErrPermission
		}
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(p)); e == nil && !withinDir(rp, realBase) {
		return "", os.ErrPermission
	}
	return p, nil
}

// withinDir 判断 p 是否在 dir 内（或就是 dir 本身），避免 /www/wwwroot2 冒充 /www/wwwroot。
func withinDir(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(os.PathSeparator))
}

func humanSize(size int64) string {
	f := float64(size)
	for _, u := range []string{"B", "KB", "MB", "GB", "TB"} {
		if f < 1024 {
			if u == "B" {
				return itoa(int(size)) + " B"
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1024
	}
	return fmt.Sprintf("%.1f PB", f)
}

// validName 校验“新建/重命名”时传入的单个文件名。
// 这是路径穿越的关键入口：name 若含 / \ 或 .. 就能跳出站点根目录，
// 以 root 身份写入任意位置，必须严格拒绝。
func validName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return false
	}
	if strings.ContainsAny(name, "/\\") {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// withinBase 二次确认最终路径没有越出站点根目录（防符号链接/边界写法）。
func withinBase(p string) bool {
	base, err := filepath.Abs(NginxWebRoot)
	if err != nil {
		return false
	}
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	if !withinDir(ap, base) {
		return false
	}
	realBase := base
	if rb, e := filepath.EvalSymlinks(base); e == nil {
		realBase = rb
	}
	if rp, e := filepath.EvalSymlinks(ap); e == nil {
		if !withinDir(rp, realBase) {
			return false
		}
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(ap)); e == nil && !withinDir(rp, realBase) {
		return false
	}
	return true
}

func apiFilesList(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	// 用户把服务器上的绝对路径贴进来（比如 /etc）：范围内的直接认，
	// 范围外的要说明白"只看这个范围"，别悄悄当成相对路径，翻出一个空目录让人以为文件没了。
	if strings.HasPrefix(rel, "/") {
		base, _ := filepath.Abs(sc.Base)
		clean := filepath.Clean(rel)
		if !withinDir(clean, base) {
			failJSON(w, sc.outsideMsg(rel), 1)
			return
		}
		if r, e := filepath.Rel(base, clean); e == nil {
			rel = r
		}
	}
	rel = strings.Trim(rel, "/")
	// 范围根自己就不在了：先说这件事。往下走只会得到一句"无权访问"——
	// 软链校验拿一个不存在的路径去比，必然越界，用户看到的就是莫名其妙的拒绝。
	if sc.Base != "" && !dirExists(sc.Base) {
		if sc.SiteName != "" {
			failJSON(w, "这个网站的目录在服务器上已经找不到了（"+sc.Base+"）。回「我的网站」在那一行点「补一个空目录」，补完再回来传文件", 1)
		} else {
			failJSON(w, "这个位置在服务器上已经不在了（"+sc.Base+"），先确认路径对不对", 1)
		}
		return
	}
	p, err := sc.pathIn(rel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	// 相对展示路径（相对站点根目录）
	cur := rel
	parent := ""
	if strings.Contains(cur, "/") {
		parent = cur[:strings.LastIndex(cur, "/")]
	}
	type fe struct {
		Name    string `json:"name"`
		IsDir   bool   `json:"is_dir"`
		Size    int64  `json:"size"`
		SizeStr string `json:"size_str"`
		Mtime   string `json:"mtime"`
		Rel     string `json:"rel"`
	}
	// 目录本身不在了，就别往下当成"空目录"返回。
	// 以前这里把读目录的错误吞成空列表：用户看到一页"这个文件夹是空的"，
	// 以为文件被自己弄丢了，其实是整个目录都没了（换机器只搬台账、手删过）。
	if !dirExists(p) {
		switch {
		case rel == "" && sc.SiteName != "":
			failJSON(w, "这个网站的目录在服务器上已经找不到了（"+p+"）。回「我的网站」在那一行点「补一个空目录」，补完再回来传文件", 1)
		case rel == "":
			failJSON(w, "这个位置在服务器上已经不在了（"+p+"）", 1)
		default:
			failJSON(w, "这个目录不在了（"+rel+"），回上一级看看", 1)
		}
		return
	}
	entries := []fe{}
	names, err := siteReadDirIn(sc.Base, p)
	if err != nil {
		names = nil
	}
	for _, e := range names {
		full := filepath.Join(p, e.Name())
		isDir := e.IsDir()
		var size int64
		mtime := ""
		if fi, err := siteStatIn(sc.Base, full); err == nil {
			size = 0
			if !isDir {
				size = fi.Size()
			}
			mtime = fi.ModTime().Format("2006-01-02 15:04")
		}
		relOf := e.Name()
		if cur != "" {
			relOf = cur + "/" + e.Name()
		}
		entries = append(entries, fe{
			Name: e.Name(), IsDir: isDir, Size: size,
			SizeStr: humanSize(size), Mtime: mtime, Rel: relOf,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	out := map[string]any{
		"current": cur, "parent": parent, "base": sc.Base, "entries": entries,
		"locked": sc.Locked, "site_id": sc.SiteID, "site_name": sc.SiteName,
	}
	if sc.Locked {
		// 站点管理员不需要看到服务器的绝对路径，给了也只是噪音
		out["base"] = ""
		// 名下有多个站时页面要给他一个下拉；只有一个就一条，也照样给
		list := make([]map[string]any, 0, len(sc.Choices))
		for _, s := range sc.Choices {
			list = append(list, map[string]any{"id": s.ID, "name": s.Name, "domain": s.Domain})
		}
		out["choices"] = list
	}
	// 空间额度：页面顶上要显示"还能放多少"。管理员或没设上限时是 unlimited。
	out["quota"] = quotaForSiteRoot(sc.Base)
	okJSON(w, out, "ok")
}

func apiFilesRead(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	p, err := sc.pathIn(rel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	// 只允许读文本且限制大小：直接读一个几十 GB 的日志会把内存打爆。
	fi, err := siteStatIn(sc.Base, p)
	if err != nil || fi.IsDir() {
		failJSON(w, "文件不存在或不是文本文件", 1)
		return
	}
	const maxRead = 20 << 20 // 20MB
	if fi.Size() > maxRead {
		failJSON(w, "文件过大（超过 20MB），请用「下载」或命令行查看", 1)
		return
	}
	b, err := siteReadFileIn(sc.Base, p)
	if err != nil {
		failJSON(w, "文件不存在或不是文本文件", 1)
		return
	}
	okJSON(w, map[string]any{"content": string(b), "path": rel}, "ok")
}

func apiFilesWrite(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	rel := strVal(m, "path")
	content := strVal(m, "content")
	p, err := sc.pathIn(rel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	if aiRejectIfPathBusy(w, p) {
		return
	}
	// 在线保存也算空间：文件本来就在的话，实际只多出「新内容 - 旧大小」。
	// 这个差额懒得精算，直接按新内容的大小卡——宁可早一步提醒，也别让人
	// 用「编辑保存」一点一点往站里灌，把别人的盘吃满。
	if why := quotaDiskRefusal(p, int64(len(content))); why != "" {
		failJSON(w, why, 1)
		return
	}
	if err := siteWriteFileAtomicIn(sc.Base, p, []byte(content), 0o644); err != nil {
		failJSON(w, "保存失败", 1)
		return
	}
	if owner := ownerOfPath(p); owner > 0 {
		quotaDiskInvalidate(owner)
	}
	db.logOp(sessionOf(r).Username, "编辑文件", rel)
	okJSON(w, nil, "保存成功")
}

func apiFilesMkdir(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	base, err := sc.pathIn(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	if aiRejectIfPathBusy(w, base) {
		return
	}
	name := strVal(m, "name")
	if !validName(name) {
		failJSON(w, "名称不合法（不能为空、不能含 / \\ 或 ..）", 1)
		return
	}
	dest := filepath.Join(base, name)
	if !sc.within(dest) {
		failJSON(w, "无权访问", 1)
		return
	}
	if err := siteMkdirAllIn(sc.Base, dest, 0o755); err != nil {
		failJSON(w, "创建失败", 1)
		return
	}
	okJSON(w, nil, "目录创建成功")
}

func apiFilesMkfile(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	base, err := sc.pathIn(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	if aiRejectIfPathBusy(w, base) {
		return
	}
	name := strVal(m, "name")
	if !validName(name) {
		failJSON(w, "名称不合法（不能为空、不能含 / \\ 或 ..）", 1)
		return
	}
	dest := filepath.Join(base, name)
	if !sc.within(dest) {
		failJSON(w, "无权访问", 1)
		return
	}
	if err := siteWriteFileIn(sc.Base, dest, []byte(""), 0o644); err != nil {
		failJSON(w, "创建失败", 1)
		return
	}
	okJSON(w, nil, "文件创建成功")
}

func apiFilesDelete(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	p, err := sc.pathIn(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	// 不允许删除根目录本身：挪走会把这个目录下所有网站文件清空。
	if sc.isBase(p) {
		failJSON(w, "不能删除整个站点根目录，请进入具体目录再删", 1)
		return
	}
	if aiRejectIfPathBusy(w, p) {
		return
	}
	if _, err := moveToTrash(p); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	if owner := ownerOfPath(p); owner > 0 {
		quotaDiskInvalidate(owner)
	}
	db.logOp(sessionOf(r).Username, "删除", strVal(m, "path"))
	okJSON(w, nil, "已放进回收站，30 天内可还原")
}

func apiFilesRename(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	p, err := sc.pathIn(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	name := strVal(m, "name")
	if !validName(name) {
		failJSON(w, "名称不合法（不能为空、不能含 / \\ 或 ..）", 1)
		return
	}
	if sc.isBase(p) {
		failJSON(w, "站点根目录不能改名", 1)
		return
	}
	dest := filepath.Join(filepath.Dir(p), name)
	if !sc.within(dest) {
		failJSON(w, "无权访问", 1)
		return
	}
	if aiRejectIfPathBusy(w, p) {
		return
	}
	if dest == p {
		failJSON(w, "名字没变，不用改", 1)
		return
	}
	// 目标已存在时直接拒绝：底层 rename 会静默覆盖，等于把同名的那个文件删了。
	// 这种"点一下就没了一个文件"的事不能靠人小心，得拦在入口。
	if _, err := siteStatIn(sc.Base, dest); err == nil {
		failJSON(w, "这个名字已经有了，换一个。改名不会覆盖已有的文件", 1)
		return
	}
	if err := siteRenameIn(sc.Base, p, dest); err != nil {
		failJSON(w, "重命名失败："+err.Error(), 1)
		return
	}
	okJSON(w, nil, "重命名成功")
}

func apiFilesDownload(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	p, err := sc.pathIn(r.URL.Query().Get("path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	// 通过根句柄打开：路径再怎么构造也出不了这个范围
	f, err := siteOpenIn(sc.Base, p)
	if err != nil {
		failJSON(w, "文件不存在", 1)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		failJSON(w, "文件不存在", 1)
		return
	}
	// 文件名回填到响应头：去掉引号与换行，避免响应头注入/截断
	fname := filepath.Base(p)
	fname = strings.Map(func(c rune) rune {
		if c == '"' || c == '\r' || c == '\n' || c < 0x20 {
			return -1
		}
		return c
	}, fname)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+fname+"\"")
	http.ServeContent(w, r, fname, fi.ModTime(), f)
}

// 一次最多传多大：单个文件 256MB，一次请求合计 1GB。
// 整站的源码包经常几十上百 MB，原来一次只能 300MB，多传几个就传不动了。
const (
	uploadPartMax  = 256 << 20
	uploadTotalMax = 1 << 30
)

// countReader 只数有多少字节流过去，用来判断单个文件有没有超限。
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// validRelPath 校验"文件夹里的相对路径"，比如 assets/css/a.css。
// 上传文件夹时浏览器会带上这种带斜杠的路径，必须逐段过白名单——
// 否则一个 "../../etc/cron.d/x" 就能以 root 身份写到站外去。
func validRelPath(rel string) bool {
	rel = strings.ReplaceAll(rel, "\\", "/")
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" || len(rel) > 400 {
		return false
	}
	segs := strings.Split(rel, "/")
	if len(segs) > 12 { // 网站用不到这么深，太深的多半是构造出来的
		return false
	}
	for _, seg := range segs {
		if !validName(seg) {
			return false
		}
	}
	return true
}

// apiFilesUpload 一次能传多个文件，也能把整个文件夹拖进来。
//
// 老写法用 r.FormFile，只认第一个 part；而且 multipart 解析超过 32MB 会先
// 落到 /tmp 再复制一遍——传一个几百兆的整站，等于占双倍磁盘、走两遍 IO。
// 现在改边读边写：请求体直接流进站点目录里的临时文件，改名顶上，一次到位。
//
// 前端按 "rels" 字段顺序给出每个文件的相对路径（文件夹上传时是 a/b/c.css），
// 没有 rels 就退回用 filename，老调用方不受影响。
func apiFilesUpload(w http.ResponseWriter, r *http.Request) {
	// 合计上限跟着"机器档位"走（省流量 200MB / 普通 1GB / 放开 2GB），
	// 不再是写死的 1GB——小机器上一个 900MB 的包能把盘和流量一起吃掉。
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	// 这条请求在 storeGuard 里是豁免全局锁的（读请求体、写磁盘都很慢），
	// 所以凡是碰台账的地方都得自己拿锁。限额读的是设置。
	storeMu.RLock()
	lim := currentUploadLimit()
	storeMu.RUnlock()
	r.Body = http.MaxBytesReader(w, r.Body, lim.TotalMax)
	// 同名文件默认不顶掉，先回一句问"要不要覆盖"；带了这个头才真覆盖。
	overwrite := r.Header.Get("X-Sanyi-Overwrite") == "1"
	mr, err := r.MultipartReader()
	if err != nil {
		failJSON(w, "没收到文件内容（浏览器可能太旧），换个浏览器或把文件拖进来试试", 1)
		return
	}
	var (
		baseRel   string
		rels      []string
		saved     []string
		skipped   []string
		conflicts []string
	)
	// 站点管理员的空间额度：这次请求还能写多少字节。
	// 一次请求里可能带几十个文件，所以额度在请求内逐份递减，而不是每份都重新全盘算一遍。
	// nil = 不限（管理员、没设上限、或者目录不属于任何人的站）。
	var budget *int64
	var budgetOwner int
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			var tooBig *http.MaxBytesError
			if errors.As(perr, &tooBig) {
				failJSON(w, "一次传得太多了（这台机器这一档合计上限 "+humanSize(lim.TotalMax)+
					"）。分几批传，或者先打成压缩包再传", 1)
				return
			}
			failJSON(w, "传到一半断了（网络不稳？）。已经传上去的文件都还在，重传没传完的就行", 1)
			return
		}
		switch part.FormName() {
		case "path":
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			baseRel = strings.TrimSpace(string(b))
		case "rels":
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			rels = append(rels, string(b))
		case "file":
			if budget == nil {
				if parent, e := sc.pathIn(baseRel); e == nil {
					// 这条请求不占全局锁（见 pathSelfLocked），读台账要自己拿读锁
					storeMu.RLock()
					owner, left := quotaDiskLeft(parent)
					storeMu.RUnlock()
					if owner > 0 && left >= 0 {
						budget, budgetOwner = &left, owner
					}
				}
			}
			if name, why, clashed := saveOneUpload(part, baseRel, &rels, overwrite, lim, sc, budget); clashed {
				conflicts = append(conflicts, name)
			} else if why != "" {
				skipped = append(skipped, why)
			} else if name != "" {
				saved = append(saved, name)
			}
		}
		_ = part.Close()
	}

	// 传完了：这个人的空间数变了，把缓存丢掉，下一次判断用的是新数。
	if budgetOwner > 0 && len(saved) > 0 {
		quotaDiskInvalidate(budgetOwner)
	}

	// 有同名文件又没确认覆盖：一个都不写，问一句再传。
	// 以前是直接顶上，用户传错一版、批量传重名，旧文件说没就没，连提示都没有。
	if len(conflicts) > 0 && !overwrite {
		sort.Strings(conflicts)
		show := conflicts
		if len(show) > 5 {
			show = show[:5]
		}
		msg := "有 " + itoa(len(conflicts)) + " 个同名文件（" + strings.Join(show, "、")
		if len(conflicts) > len(show) {
			msg += " 等"
		}
		msg += "）。覆盖就是换成新传的这份，旧文件会放进回收站，30 天内能还原。确定覆盖吗？"
		failJSON(w, msg, 2)
		return
	}

	switch {
	case len(saved) == 0 && len(skipped) == 0:
		failJSON(w, "未选择文件", 1)
	case len(saved) == 0:
		failJSON(w, "都没传成："+strings.Join(skipped, "；"), 1)
	case len(skipped) > 0:
		okJSON(w, map[string]any{"saved": saved, "skipped": skipped},
			"传好 "+itoa(len(saved))+" 个，另有 "+itoa(len(skipped))+" 个没传成："+strings.Join(skipped, "；"))
	default:
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "上传", strings.Join(saved, "、"))
		storeMu.Unlock()
		msg := "传好了"
		if len(saved) == 1 {
			msg = "传好了：" + saved[0]
		} else {
			msg = "传好了 " + itoa(len(saved)) + " 个文件"
		}
		okJSON(w, map[string]any{"saved": saved, "skipped": skipped}, msg)
	}
}

// saveOneUpload 落一个文件。返回 (写进去的相对路径, 没传成的原因, 是不是撞了同名文件)。
// 三项都空/假表示这个 part 根本不是文件，不用管。
func saveOneUpload(part *multipart.Part, baseRel string, rels *[]string, overwrite bool, lim uploadLimit, sc filesScope, budget *int64) (string, string, bool) {
	name := part.FileName()
	if name == "" {
		return "", "", false
	}
	// 提示里只放前 60 个字符：碰到构造出来的超长文件名，提示框会被撑爆
	short := name
	if len([]rune(short)) > 60 {
		short = string([]rune(short)[:60]) + "…"
	}
	rel := ""
	if len(*rels) > 0 {
		rel, *rels = (*rels)[0], (*rels)[1:]
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		// 有些浏览器会把整个路径塞进 filename（"C:\\fakepath\\a.txt"）。
		// 当真子路径用会在站里建出一串叫 C: 的怪目录，只取最后一段。
		rel = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	rel = strings.TrimPrefix(rel, "./")
	if !validRelPath(rel) {
		return "", short + "（名字里带了 .. 或乱七八糟的字符）", false
	}
	parent, err := sc.pathIn(baseRel)
	if err != nil {
		return "", short + "（要传到的目录不在你管的范围里）", false
	}
	// 目录被删了还停在旧页面，是最常见的一种"传不上去"，
	// 底层会报一个含糊的错，页面只能说"磁盘满了"——纯误导，先讲清楚。
	if fi, serr := os.Stat(parent); serr != nil || !fi.IsDir() {
		return "", short + "（要传到的目录不在了，刷新页面回到存在的目录再传）", false
	}
	// 总根（/www/wwwroot）下面全是各网站的目录。文件直接扔这儿，等于落在所有网站外面，
	// 界面上还不报错，用户根本找不到自己传的东西。让先点进一个网站。
	// 站点管理员的范围本来就是某一个站，他的根就是网站根目录，不适用这条。
	if !sc.Locked && sc.isBase(parent) {
		return "", short + "（这里是放各个网站的文件夹，先点进一个网站再往里传）", false
	}
	dst := filepath.Join(parent, filepath.FromSlash(rel))
	if !sc.within(dst) {
		return "", short + "（目标位置跑到网站外面去了）", false
	}
	if _, busy := aiBusySiteOfPath(dst); busy {
		return "", short + "（这个站正在发布新版本，等它跑完再传）", false
	}
	// 同名文件：不确认就不动，把名字带回去让上层统一问一句。
	var oldMode os.FileMode
	var undoOverwrite func()
	if fi, serr := os.Stat(dst); serr == nil {
		if fi.IsDir() {
			return "", short + "（同名的是个文件夹，不能当文件覆盖）", false
		}
		if !overwrite {
			return filepath.ToSlash(rel), "", true
		}
		oldMode = fi.Mode().Perm()
		// 确认覆盖了：旧文件先挪进回收站再写新的。传错一版、批量重名，旧文件也能捞回来。
		// 回收站这一下要改台账（db.Trash + save），而上传这条请求不占全局锁，
		// 所以这一段自己拿写锁——不然跟别的请求一起改内存，会崩或者丢记录。
		storeMu.Lock()
		item, terr := moveToTrash(dst)
		storeMu.Unlock()
		if terr != nil {
			return "", short + "（旧文件没能放进回收站，为防丢失这次没覆盖）", false
		}
		// 写新文件要是失败，得把旧文件放回原处：不然站上首页直接 404，
		// 用户只看到一句"写入失败"，还以为原来的还在。
		undoOverwrite = func() {
			storeMu.Lock()
			putTrashBack(item.ID, dst)
			storeMu.Unlock()
		}
	}
	if dir := filepath.Dir(dst); dir != filepath.Clean(parent) {
		if err := siteMkdirAllIn(sc.Base, dir, 0o755); err != nil {
			return "", short + "（子文件夹建不出来，多半是磁盘满了）", false
		}
	}
	// 进门先看这是什么文件：偷看前 12 个字节判类型（不消耗数据，落盘一个字节不差）。
	// 视频一律不收——不是嫌大，是流量扛不住；把 .mp4 改成 .jpg 也骗不过这里，
	// 判断看的是文件头，后缀只是兜底。
	br := bufio.NewReaderSize(part, 512)
	head := peekHead(br)
	kind := sniffUpKind(head, rel)
	if kind == kindVideo {
		return "", short + "。" + videoRefusal(), false
	}
	// 这一类在这一档里最多让多大。图片、音频按档卡；其余（代码、字体、PDF）跟着合计走。
	max := lim.limitFor(kind)
	if max <= 0 || max > uploadPartMax {
		max = uploadPartMax
	}
	// 先写同目录临时文件再改名顶上：中途出错（磁盘满最常见）不会把原来那个
	// 文件毁成半截。siteCopyIn 全程走站点根句柄，落点不可能跳出去。
	// 按类型上限+1 字节把流截住：超了当场停，不会先写完 40MB 再删。
	// 注意：后面必须读 br 而不是 part —— Peek 已经把开头几个字节吃进 bufio 的缓冲区了，
	// 再从 part 读就会丢掉文件头（小文件甚至整个变成空文件）。
	// 额度比单文件上限还紧的时候，按额度卡：超了当场停，不留半截文件。
	capBytes := max + 1
	overQuota := false
	if budget != nil && *budget <= max {
		capBytes = *budget + 1
		overQuota = true
	}
	cr := &countReader{r: io.LimitReader(br, capBytes)}
	if err := siteCopyInIn(sc.Base, dst, cr, 0o644); err != nil {
		if undoOverwrite != nil {
			undoOverwrite()
		}
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return "", short + "（一次传的合计超过 " + humanSize(lim.TotalMax) + " 了，分几批传）", false
		}
		return "", short + "（写入失败，原来那个文件没动，多半是磁盘满了）", false
	}
	if overQuota && budget != nil && cr.n > *budget {
		_ = os.Remove(dst) // #nosec G304 -- dst 已过 withinBase 校验，且这是刚写坏的自己的临时产物
		if undoOverwrite != nil {
			undoOverwrite()
		}
		return "", short + "（这个账号的网站空间只剩 " + humanSize(*budget) + " 了，放不下这个文件。先清点东西，或者让管理员把上限调高）", false
	}
	if cr.n > max {
		_ = os.Remove(dst) // #nosec G304 -- dst 已过 withinBase 校验，且这是刚写坏的自己的临时产物
		if undoOverwrite != nil {
			undoOverwrite()
		}
		if kind == kindImage || kind == kindAudio {
			return "", lim.sizeRefusal(kind, short, cr.n), false
		}
		return "", short + "（单个文件不能超过 " + humanSize(max) + "）", false
	}
	if budget != nil {
		*budget -= cr.n
	}
	// 覆盖时旧文件被挪走了，新写入的是默认 0644。原来那份要是 0640（nginx 能读、别人不能读），
	// 得给改回去，不然覆盖一次权限就松了。
	if oldMode != 0 {
		_ = os.Chmod(dst, oldMode)
	}
	// 站点目录是 root:root 的机器上，传上来就是 root:root，PHP 改不了自己这个文件
	// （改个首页、存个缓存都失败）。跟解压那边一个口径：对齐到该有人的属主。
	alignOwner(dst)
	return rel, "", false
}

// fileCopy 抽成变量，测试才能模拟"写到一半磁盘满了"。
var fileCopy = io.Copy

// ---------- 计划任务 ----------
func apiCronList(w http.ResponseWriter, r *http.Request) {
	// 复制一份再回填：系统 cron 真跑完写的那个时间戳比台账里的更可信，
	// 台账只在手动「立即执行」时才更新。
	list := make([]CronJob, len(db.Crons))
	copy(list, db.Crons)
	for i := range list {
		if t := cronLastRun(list[i].ID); t != "" && t > list[i].LastRun {
			list[i].LastRun = t
		}
	}
	okJSON(w, paginate(r, list), "ok")
}

func apiCronAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strVal(m, "name")
	timing := strVal(m, "timing")
	command := strVal(m, "command")
	if name == "" || timing == "" || command == "" {
		failJSON(w, "任务名称、时间、命令均为必填", 1)
		return
	}
	if !cronTimingValid(timing) {
		failJSON(w, "时间格式不对：请填 5 段 cron 表达式，如 0 3 * * *（每天 3 点）", 1)
		return
	}
	if !cronCommandValid(command) {
		failJSON(w, "命令不合法：不能包含换行，长度不超过 1000", 1)
		return
	}
	typ := strVal(m, "type")
	if typ == "" {
		typ = "shell"
	}
	id := db.next("cron_jobs")
	job := CronJob{
		ID: id, Name: name, Type: typ, Timing: timing,
		Command: command, Status: 1, Remark: strVal(m, "remark"), CreatedAt: now(),
	}
	// 真实写入系统 crontab：写不进去就不落记录，避免“看着有任务、其实不会跑”
	if err := applyCron(job); err != nil {
		failJSON(w, "任务已保存失败：无法写入系统 crontab（请确认以 root 运行）", 1)
		return
	}
	db.Crons = append(db.Crons, job)
	db.save()
	db.logOp(sessionOf(r).Username, "新增计划任务", name)
	okJSON(w, map[string]any{"id": id}, "任务创建成功")
}

func apiCronDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Crons {
		if db.Crons[i].ID == id {
			// 先真把系统里的定时文件删掉，删成功才从台账里去掉。
			// 反过来做的话，文件删失败就成了幽灵任务：列表里看不见，系统里照样每分钟跑。
			if err := removeCron(id); err != nil {
				failJSON(w, "系统里的定时文件没删掉（"+err.Error()+"），任务可能还在跑。"+
					"多半个权限或磁盘问题，先别关页面，再点一次删除；还不行就去 /etc/cron.d 里手动删掉 "+cronFilePath(id), 1)
				return
			}
			db.Crons = append(db.Crons[:i], db.Crons[i+1:]...)
			db.save()
			okJSON(w, nil, "任务已删除")
			return
		}
	}
	failJSON(w, "任务不存在", 1)
}

func apiCronToggle(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Crons {
		if db.Crons[i].ID == id {
			c := &db.Crons[i]
			if c.Status == 0 {
				// 重新启用：先写回系统 crontab，成功再改状态
				if err := applyCron(*c); err != nil {
					failJSON(w, "启用失败：无法写入系统 crontab", 1)
					return
				}
				c.Status = 1
			} else {
				// 停用同理：文件没删掉就等于没停，得让用户知道。
				if err := removeCron(c.ID); err != nil {
					failJSON(w, "系统里的定时文件没删掉（"+err.Error()+"），任务其实还在跑。"+
						"先别关页面，再点一次；还不行就去 /etc/cron.d 里手动删掉 "+cronFilePath(c.ID), 1)
					return
				}
				c.Status = 0
			}
			db.save()
			okJSON(w, map[string]any{"status": c.Status}, "ok")
			return
		}
	}
	failJSON(w, "任务不存在", 1)
}

func apiCronRun(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	cmd := ""
	storeMu.RLock()
	for i := range db.Crons {
		if db.Crons[i].ID == id {
			cmd = db.Crons[i].Command
			break
		}
	}
	storeMu.RUnlock()
	if cmd == "" {
		failJSON(w, "任务不存在", 1)
		return
	}
	// 命令可能跑很久（备份、打包）。先放锁再执行，避免整个面板被一条命令卡死；
	// 执行完只锁一瞬间回写「上次执行时间」。
	out := runCmdTimeout(cmd, 90*time.Second)
	storeMu.Lock()
	for i := range db.Crons {
		if db.Crons[i].ID == id && db.Crons[i].Command == cmd {
			db.Crons[i].LastRun = now()
			break
		}
	}
	db.save()
	storeMu.Unlock()
	okJSON(w, map[string]any{"ok": true, "output": out}, "执行完成")
}

// ---------- 防火墙 ----------
func apiFirewallList(w http.ResponseWriter, r *http.Request) {
	okJSON(w, db.Rules, "ok")
}

func apiFirewallAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	port := strings.TrimSpace(strVal(m, "port"))
	if port == "" {
		failJSON(w, "端口不能为空", 1)
		return
	}
	portsNorm, why := fwPorts(port)
	if why != "" {
		failJSON(w, why, 1)
		return
	}
	// 存规范形式：填 "09996" 也存成 "9996"，台账和下发命令用同一个值
	port = strings.Join(portsNorm, ",")
	direction := strVal(m, "direction")
	if direction == "" {
		direction = "in"
	}
	if direction != "in" {
		failJSON(w, "只管「谁能连进来」这一头。限制这台机器往外连（出站）先不做：写错了会让系统更新、证书续期全都失败，还特别难查", 1)
		return
	}
	protocol := strings.ToLower(strVal(m, "protocol"))
	if protocol == "" {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		failJSON(w, "协议只有 tcp 和 udp 两种", 1)
		return
	}
	src, whySrc := fwSource(strVal(m, "source"))
	if whySrc != "" {
		failJSON(w, whySrc, 1)
		return
	}
	action := strings.ToLower(strVal(m, "action"))
	if action == "" {
		action = "allow"
	}
	if action != "allow" && action != "deny" {
		failJSON(w, "动作只有「放行」和「拒绝」两种", 1)
		return
	}

	// 规则条数上限：每多一条就多一次系统调用，页面也要多渲染一行，
	// 不设上限的话台账和页面都能被拖垮。
	if len(db.Rules) >= maxFwRules {
		failJSON(w, "规则太多了（最多 "+itoa(maxFwRules)+" 条），先把不用的删掉", 1)
		return
	}

	rule := FirewallRule{
		Direction: direction, Protocol: protocol, Port: port,
		Source: src, Action: action, Remark: clipRunes(strVal(m, "remark"), 200), Status: 1, CreatedAt: now(),
	}

	// 会把自己锁在门外的规则，连登记都不登记：留着它迟早有人手滑点「生效」
	if d := fwRuleDanger(rule, Port); d != "" {
		failJSON(w, d, 1)
		return
	}

	// 要先下发，成功后再落台账。
	// 反过来做的话：改前确认档位会先回 code=2，前端带确认头重发一次，
	// 台账里就会多出一条重复规则。
	applyNow := strVal(m, "apply") == "1"
	appliedKind := ""
	if applyNow {
		zh := "把这台机器的防火墙改成：" +
			map[bool]string{true: "放行", false: "拒绝"}[action == "allow"] +
			" " + port + "/" + protocol + "（来源 " + src + "）"
		if !sysGuardGate(w, r, zh) {
			return
		}
		kind, err := fwApply(rule)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		appliedKind = kind
	}

	id := db.next("firewall_rules")
	rule.ID = id
	if applyNow {
		rule.Applied = 1
		rule.Backend = appliedKind
		rule.AppliedAt = now()
		rule.BootID = bootID()
	}
	db.mu.Lock()
	db.Rules = append(db.Rules, rule)
	db.mu.Unlock()
	db.save()
	db.logOp(sessionOf(r).Username, "新增防火墙规则", port)
	if applyNow {
		okJSON(w, map[string]any{"id": id}, "规则已在这台机器的防火墙上生效")
		return
	}
	okJSON(w, map[string]any{"id": id}, "规则已登记。要它真的生效，点右边「生效」")
}

func apiFirewallDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Rules {
		if db.Rules[i].ID != id {
			continue
		}
		// 已经打到系统上的规则，不能只在台账里删掉——那样系统里会留一条
		// 谁也看不见、谁也撤不掉的规则，下次重装面板就彻底没人知道它了
		if db.Rules[i].Applied == 1 {
			failJSON(w, "这条规则还在系统防火墙上生效，先点「撤回」再删", 1)
			return
		}
		db.mu.Lock()
		db.Rules = append(db.Rules[:i], db.Rules[i+1:]...)
		db.mu.Unlock()
		db.save()
		db.logOp(sessionOf(r).Username, "删除防火墙规则", itoa(id))
		okJSON(w, nil, "规则已删除")
		return
	}
	failJSON(w, "规则不存在", 1)
}

// ---------- SSL ----------
func apiSSLList(w http.ResponseWriter, r *http.Request) {
	// 必须拷一份再往字段上写：管理员那条路 visibleCerts 直接把 db.Certs 递出来，
	// 在它上面写字就是把"文件不在了"烙进台账，文件恢复了页面也还红着，直到重启。
	certs := append([]SSLCert(nil), visibleCerts(r)...)
	// 台账和磁盘对一遍：证书文件不在的，页面上不能还挂着"有效"。
	// 这比"显示得难看"严重得多——nginx 找不到证书文件会整个起不来，
	// 那时候所有站一起打不开，而面板上看着一切正常。
	for i := range certs {
		certs[i].FileGone = !certFilesOnDisk(certs[i])
	}
	okJSON(w, paginate(r, certs), "ok")
}

// certFilesOnDisk 这张证书的证书文件和私钥是不是都还在。
// 路径为空算"不在了"：没有路径的台账本来就不该给 nginx 用。
func certFilesOnDisk(c SSLCert) bool {
	if c.CertPath == "" || c.KeyPath == "" {
		return false
	}
	// 用 Stat 不用 Lstat：证书目录里常见的是指向 acme.sh 那边的软链，
	// 链接本身在、目标被清掉，nginx 一样读不到。Stat 跟到底才问得准。
	if _, err := os.Stat(c.CertPath); err != nil {
		return false
	}
	if _, err := os.Stat(c.KeyPath); err != nil {
		return false
	}
	return true
}

// certBelongsTo 判断某个域名是不是当前用户能管的（管理员一律能管）。
func certBelongsTo(r *http.Request, domain string) bool {
	u := currentUser(r)
	if u == nil {
		return false
	}
	if u.Role == RoleAdmin {
		return true
	}
	d := strings.ToLower(domain)
	for _, s := range db.Sites {
		if s.OwnerID == u.ID && strings.ToLower(s.Domain) == d {
			return true
		}
	}
	return false
}

func apiSSLAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := strVal(m, "domain")
	if domain == "" {
		failCode(w, codeBadParam, "域名不能为空")
		return
	}
	certPEM := strVal(m, "cert_pem")
	keyPEM := strVal(m, "key_pem")

	var certPath, keyPath string
	// 粘进来的证书到底管哪几个名字，以证书文件里的 SAN 为准。
	// 只记主域名的话，同一张证书管着的 www 在台账里等于不存在：
	// 绑 www 的站拿不到、开「让 www 当主地址」还会被拦下来说证书不全。
	var certDomains []string
	if strings.TrimSpace(certPEM) != "" || strings.TrimSpace(keyPEM) != "" {
		// 用户把证书内容粘进来了：这才是"真装上"。写到固定目录，校验能解析、
		// 私钥能对上证书，然后让站点配置去引用它。
		if strings.TrimSpace(certPEM) == "" || strings.TrimSpace(keyPEM) == "" {
			failJSON(w, "证书和私钥要一起粘进来，少一个都装不上", 1)
			return
		}
		dir := sslDirFor(domain)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			failJSON(w, "证书目录建不起来："+err.Error(), 1)
			return
		}
		cp := filepath.Join(dir, "fullchain.pem")
		kp := filepath.Join(dir, "key.pem")
		if err := os.WriteFile(cp, []byte(certPEM+"\n"), 0o600); err != nil {
			failJSON(w, "证书写不进去："+err.Error(), 1)
			return
		}
		if err := os.WriteFile(kp, []byte(keyPEM+"\n"), 0o600); err != nil {
			_ = os.Remove(cp)
			failJSON(w, "私钥写不进去："+err.Error(), 1)
			return
		}
		issuer, vf, vt, err := readCertMeta(cp)
		if err != nil {
			_ = os.Remove(cp)
			_ = os.Remove(kp)
			failJSON(w, "这段内容不是有效证书："+err.Error(), 1)
			return
		}
		if why := certKeyMatch(cp, kp); why != "" {
			_ = os.Remove(cp)
			_ = os.Remove(kp)
			failJSON(w, why, 1)
			return
		}
		certPath, keyPath = cp, kp
		certDomains = readCertDNSNames(cp)
		// 证书里带着签发机构和有效期，比手填的准
		m["issuer"] = issuer
		m["valid_from"] = vf
		m["valid_to"] = vt
	}

	id := db.next("ssl_certs")
	db.Certs = append(db.Certs, SSLCert{
		ID: id, Domain: domain, Domains: certDomains, Issuer: strVal(m, "issuer"),
		ValidFrom: strVal(m, "valid_from"), ValidTo: strVal(m, "valid_to"),
		Status: "valid", Remark: strVal(m, "remark"), CreatedAt: now(),
		CertPath: certPath, KeyPath: keyPath,
	})
	db.save()
	db.logOp(sessionOf(r).Username, "登记证书", domain)

	if certPath == "" {
		okJSON(w, map[string]any{"id": id},
			"信息记下了。但要 https 真的能用，得把证书内容粘进来，或者直接用「申请免费证书」")
		return
	}
	// 这张证书管着几个名字，就把几个名字的站都接上
	refreshNames := append([]string{domain}, certDomains...)
	var refreshErr error
	for _, n := range refreshNames {
		if e := refreshSiteConfsForDomain(n); e != nil && refreshErr == nil {
			refreshErr = e
		}
	}
	if refreshErr != nil {
		failJSON(w, "证书装好了，但站点配置重发失败（"+refreshErr.Error()+"）。去「我的网站」把这个站保存一次就接上了", 1)
		return
	}
	okJSON(w, map[string]any{"id": id}, "证书装好了，https://"+domain+" 现在能访问")
}

// certKeyMatch 确认私钥和证书是一对。装错对的话 nginx -t 过不了，
// 整机所有站点一起起不来，宁可现在就拦住。
func certKeyMatch(certPath, keyPath string) string {
	certData, err := os.ReadFile(certPath) // #nosec G304 -- 路径由程序内部拼出
	if err != nil {
		return "证书文件读不出来"
	}
	keyData, err := os.ReadFile(keyPath) // #nosec G304 -- 路径由程序内部拼出
	if err != nil {
		return "私钥文件读不出来"
	}
	cb, _ := pem.Decode(certData)
	if cb == nil {
		return "证书不是 PEM 格式"
	}
	kb, _ := pem.Decode(keyData)
	if kb == nil {
		return "私钥不是 PEM 格式"
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return "证书解析失败"
	}
	priv, err := parsePrivateKey(kb.Bytes)
	if err != nil {
		return "私钥解析失败"
	}
	pub, ok := priv.Public().(*ecdsa.PublicKey)
	if !ok {
		// RSA 私钥也支持，这里只做"公钥能不能对上"的比对
		rsaPub, ok2 := priv.Public().(*rsa.PublicKey)
		if !ok2 {
			return "私钥类型认不出来（支持 RSA / ECDSA）"
		}
		rp, ok3 := cert.PublicKey.(*rsa.PublicKey)
		if !ok3 || rp.N.Cmp(rsaPub.N) != 0 {
			return "私钥和证书不是一对，装上去 nginx 也起不来"
		}
		return ""
	}
	ep, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || ep.X.Cmp(pub.X) != 0 || ep.Y.Cmp(pub.Y) != 0 {
		return "私钥和证书不是一对，装上去 nginx 也起不来"
	}
	return ""
}

// parsePrivateKey 依次试 PKCS8 / EC / PKCS1。
func parsePrivateKey(der []byte) (crypto.Signer, error) {
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
	}
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	return nil, fmt.Errorf("不是能认的私钥格式")
}

func apiSSLDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Certs {
		if db.Certs[i].ID != id {
			continue
		}
		domain := db.Certs[i].Domain
		// 这张证书管的所有名字：只按主域名刷，绑 www 的那个独立站
		// 配置里还引着已经删掉的文件，nginx -t 当场失败，整机站点一起起不来。
		names := append([]string{domain}, db.Certs[i].Domains...)
		if !certBelongsTo(r, domain) {
			failCode(w, codeForbidden, "这个证书对应的域名不属于你")
			return
		}
		db.Certs = append(db.Certs[:i], db.Certs[i+1:]...)
		db.save()
		// 站点配置里还引着这张证书的话，得先把它从配置里摘掉。
		// 只删台账不重发，配置就指向一个被清空的路径，nginx -t 当场失败，
		// 这台机器上所有站点一起起不来。
		var refreshErr error
		for _, n := range names {
			if e := refreshSiteConfsForDomain(n); e != nil && refreshErr == nil {
				refreshErr = e
			}
		}
		if refreshErr != nil {
			failJSON(w, "证书记录已删，但站点配置没切回 HTTP（"+refreshErr.Error()+"）。去「我的网站」把这个站保存一次", 1)
			return
		}
		db.logOp(sessionOf(r).Username, "删除证书", domain)
		okJSON(w, nil, "证书已删除，站点已经改回 HTTP 访问")
		return
	}
	failCode(w, codeCertNotFound, "证书不存在")
}

// apiSSLApply 真实调用 acme.sh 申请并安装证书（可能耗时几十秒）。
// apiSSLApply 只下单，签发交给后台任务（ssl_job.go）——签发要连外网跑几十秒，
// 占着全局写锁会让整站在申请期间转圈。
func apiSSLApply(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := strings.TrimSpace(strVal(m, "domain"))
	// 从"给哪个网站申请"里选的那种：前端只报站点 id，域名由服务端自己取，
	// 用户一个字母都不用敲，也不会把 www.example.com 和 example.com 敲成两个站。
	// 手填 domain 的老路径照旧能用——脚本、AI 发布、单站点令牌都走它。
	// 只有"没手填域名"时才按站点取——用户手填了就以他填的为准，
	// 免得选错站之后怎么改都没反应，只能在两个地方来回猜。
	if sid := intFromAny(m["site_id"], 0); sid > 0 && domain == "" {
		var site *Site
		for i := range db.Sites {
			if db.Sites[i].ID == sid {
				site = &db.Sites[i]
				break
			}
		}
		if site == nil {
			failCode(w, codeSiteNotFound, "选的那个网站已经不在了，刷新页面重选一次")
			return
		}
		if !canTouchSite(r, site) {
			failCode(w, codeForbidden, "这个网站不归你管，不能给它申请证书")
			return
		}
		if strings.TrimSpace(site.Domain) == "" {
			failCode(w, codeBadParam, "这个网站还没绑域名。先去「网站」里给它绑个域名，再来申请证书")
			return
		}
		domain = site.Domain
	}
	if domain == "" {
		failCode(w, codeBadParam, "域名不能为空")
		return
	}
	// 填中文也认：后台统一用 ASCII（xn--）形态去跑 acme.sh、存证书目录，
	// 这样「王强.中国」和 xn--41t256b.xn--fiqs8s 不会变成两份证书。
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		failCode(w, codeBadParam, "域名不合法："+domain)
		return
	}
	email := strings.TrimSpace(strVal(m, "email"))
	if email != "" {
		if _, err := mail.ParseAddress(email); err != nil {
			failCode(w, codeBadParam, "邮箱格式不对："+email)
			return
		}
	}
	// 单站点级令牌：只能给绑定的站点申请证书
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		if bound == "" {
			failCode(w, codeSiteNotFound, "绑定的站点已经不在了，这串令牌没法用")
			return
		}
		if !strings.EqualFold(bound, domain) {
			failCode(w, codeForbidden, "这串令牌只能给它绑定的站点（"+bound+"）申请证书")
			return
		}
	}
	if !sslJob.begin(domain) {
		failCode(w, codeStateConflict, "已经有一个证书在申请/续期了（"+domain+"），等它完事再来")
		return
	}
	// 要不要连 www 一起：默认要。一张证书管两个名字，才不会出现
	// "主域名绿锁、www 提示不安全"这种一半好一半坏的结果。
	withWWW := true
	if v, ok := m["with_www"]; ok {
		withWWW = boolFromAny(v, true)
	}
	names := certNames(domain, withWWW)
	// 单站点级令牌的，只能给它自己那个域名申请，别借着 www 顺手扩张
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		kept := []string{}
		for _, n := range names {
			if strings.EqualFold(n, bound) || strings.EqualFold(n, "www."+strings.ToLower(bound)) ||
				strings.EqualFold("www."+n, bound) {
				kept = append(kept, n)
			}
		}
		if len(kept) == 0 {
			kept = []string{domain}
		}
		names = kept
	}

	user := sessionOf(r).Username
	go runSSLApply(domain, names, email, user)
	okJSON(w, map[string]any{"job": true, "domain": domain, "names": names},
		"正在申请证书（"+strings.Join(names, "、")+"），页面会显示进度，不用一直等着")
}

// apiSSLRenew 手动续期；force=1 时强制续。
func apiSSLRenew(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		failCode(w, codeForbidden, "客户账号只能看，证书的事交给服务你的人处理")
		return
	}
	id := pathID(r, "id")
	var domain string
	for _, c := range db.Certs {
		if c.ID == id {
			domain = c.Domain
		}
	}
	if domain == "" {
		failCode(w, codeCertNotFound, "证书不存在")
		return
	}
	if !certBelongsTo(r, domain) {
		failCode(w, codeForbidden, "这个证书对应的域名不属于你")
		return
	}
	// 单站点级令牌：只能续绑定站点的证书
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		if bound == "" {
			failCode(w, codeSiteNotFound, "绑定的站点已经不在了，这串令牌没法用")
			return
		}
		if !strings.EqualFold(bound, domain) {
			failCode(w, codeForbidden, "这串令牌只能给它绑定的站点（"+bound+"）续期")
			return
		}
	}
	force := r.URL.Query().Get("force") == "1"
	if !sslJob.begin(domain) {
		failCode(w, codeStateConflict, "已经有一个证书在申请/续期了（"+domain+"），等它完事再来")
		return
	}
	user := sessionOf(r).Username
	go runSSLRenew(domain, force, user)
	okJSON(w, map[string]any{"job": true, "domain": domain}, "正在续期，页面会显示进度")
}

// ---------- Docker ----------
func apiDockerList(w http.ResponseWriter, r *http.Request) {
	installed := dockerInstalled()
	ok, msg := dockerDaemonOK()
	containers := []map[string]any{}
	images := []map[string]any{}
	if ok {
		containers = dockerListContainers()
		images = dockerListImages()
	}
	okJSON(w, map[string]any{
		"containers": containers,
		"images":     images,
		"status": map[string]any{
			"installed": installed,
			"running":   ok,
			"msg":       msg,
		},
	}, "ok")
}

// apiDockerInstall 一键装 Docker 并把服务拉起来。
//
// 只做三件快事：看装没装、过系统操作闸门、占坑丢后台。
// 装包那几分钟以前占着全局写锁同步跑，现在页面轮询 /api/docker/job 看进度。
func apiDockerInstall(w http.ResponseWriter, r *http.Request) {
	if dockerInstalledCheck() {
		failJSON(w, "Docker 已经装过了，不用重复装", 1)
		return
	}
	if !sysGuardGate(w, r, "在系统里装 Docker（会改软件源、装系统包、开系统服务）") {
		return
	}
	if !startBGJob(dockerJob, "docker:install", "Docker", sessionOf(r).Username, "安装Docker", dockerInstallRun) {
		failJSON(w, "正在忙别的 Docker 操作，等它干完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "开始装了，页面会显示进度，关掉页面也不影响")
}

// apiDockerDaemon 启动已装但没在跑的 Docker 服务。
func apiDockerDaemon(w http.ResponseWriter, r *http.Request) {
	if !dockerInstalledCheck() {
		failJSON(w, "还没装 Docker，先点「帮我装 Docker」", 1)
		return
	}
	if !sysGuardGate(w, r, "启动系统里的 Docker 服务") {
		return
	}
	if !startBGJob(dockerJob, "docker:daemon", "Docker 服务", sessionOf(r).Username, "启动Docker", dockerDaemonRun) {
		failJSON(w, "正在忙别的 Docker 操作，等它干完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "开始启动了，页面会显示进度")
}

// apiDockerCtl 启动/停止/重启某个容器。
func apiDockerCtl(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	action := r.PathValue("action")
	if !dockerIDRe.MatchString(cid) {
		failJSON(w, "容器名不合法，刷新页面重试", 1)
		return
	}
	if dockerCtlZh(action) == action {
		failJSON(w, "不支持的操作", 1)
		return
	}
	if !sysGuardGate(w, r, "动系统里正在跑的容器 "+cid+"（启动/停止/重启）") {
		return
	}
	zh := map[string]string{"start": "启动容器", "stop": "停止容器", "restart": "重启容器"}[action]
	if !startBGJob(dockerJob, "docker:"+cid+":"+action, "容器 "+cid, sessionOf(r).Username, zh, dockerCtlRun(cid, action)) {
		failJSON(w, "正在忙别的 Docker 操作，等它干完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "开始"+dockerCtlZh(action)+"了，页面会显示进度")
}

// apiDockerJob 页面轮询：Docker 那件事现在到哪一步、成没成。
func apiDockerJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, dockerJob.snapshot(), "ok")
}

// ---------- 应用商店 ----------
// isInstalled 查命令是否存在。用 LookPath 而不是拼 shell 命令，
// 免得哪天有人把用户输入传进来造成命令注入。
func isInstalled(name string) bool {
	if name == "" || strings.ContainsAny(name, " \t\n;&|$`'\"") {
		return false
	}
	_, err := exec.LookPath(name)
	return err == nil
}

// apiMarketInstall 点「安装」那一刻只做三件事：认出组件、过系统操作闸门、把活丢到后台。
//
// 以前这里是同步的：apt 装包 + systemctl 起服务全在请求里跑，还占着全局写锁，
// 装个环境能让全站面板等好几分钟，用户关掉页面就再也看不到结果。
// 现在立刻回一句"开始装了"，页面去轮询 /api/market/job 拿进度和结果。
func apiMarketInstall(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	key := strVal(m, "key")
	var comp *marketComp
	for i := range marketComps {
		if marketComps[i].Key == key {
			comp = &marketComps[i]
			break
		}
	}
	if comp == nil {
		failJSON(w, "没有这个组件："+key, 1)
		return
	}
	if isInstalled(comp.Bin) {
		failJSON(w, comp.Name+" 已经装好了，不用重复装", 1)
		return
	}
	if !sysGuardGate(w, r, "在系统里装「"+comp.Name+"」（会改软件源、装系统包、开系统服务）") {
		return
	}
	if !startMarketInstall(key, comp.Name, sessionOf(r).Username) {
		failJSON(w, "正在装另一个组件（"+marketCompName(marketJob.runningKey())+"），等它装完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true, "key": key},
		"开始装了，这一步要几分钟，页面会一直显示进度，关掉页面也不影响安装")
}

// apiMarketJob 前台轮询：现在装到哪一步了、装成没成。
func apiMarketJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, marketJob.snapshot(), "ok")
}

// wpDeployStart 起"后台装 WordPress"这条任务。抽成一个变量是为了两件事：
// 一是测试里换成空跑——不然点一下就开始建库、apt、下 WordPress，又慢又脏，
// 还会在测试结束后继续往台账里写；二是以后换执行器只改这一处。
var wpDeployStart = func(id int, name, domain, user string) {
	wpJobSet(id, func(j *wpJob) { *j = wpJob{Running: true} })
	// 用 safeGo 并在内部 defer 复位任务：哪怕部署中途 panic，wpJob 也不会永远卡在 running
	safeGo("WordPress部署", func() {
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("部署出了内部错误，已自动停下，看面板日志")
			}
			wpJobSet(id, func(j *wpJob) {
				j.Running = false
				j.Done = err == nil
				if err != nil {
					j.Err = err.Error()
				}
			})
		}()
		// 这条是「建站时顺手装 WordPress」，库一律在本机建（0）
		err = doWPDeploy(id, name, domain, user, 0)
	})
}

// apiMarketWordpress 「常用软件」页那个一键部署：建站 + 装 WordPress 一条龙。
// 以前这里只回一句"去别的地方点"，页面上却写着"自动建站、建库、安装"——
// 用户点一次就以为是坏的。现在真接上了。
func apiMarketWordpress(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strings.TrimSpace(strVal(m, "name"))
	domain := strings.TrimSpace(strVal(m, "domain"))
	if name == "" {
		failJSON(w, "先给网站起个名字", 1)
		return
	}
	if !safeToken(name) {
		failJSON(w, "网站名不合法：只能字母、数字、点、横线、下划线", 1)
		return
	}
	if domain != "" && !safeToken(domain) {
		failJSON(w, "域名不合法：只能字母、数字、点、横线", 1)
		return
	}
	// 没填域名就是"先用 IP 看"，别编个 name.example.com 糊上。
	// 编了假域名，站是建好了，用 IP 一打开还是"要用自己的域名访问"，
	// 小白装完第一眼就以为坏了——跟"新建网站"那边是同一个坑。
	//
	// 第一段：读锁里把重名、域名占用、端口核一遍，台账一个字都不动。
	// 发布那半秒不能占着全局写锁（一个人装 WordPress，全站页面跟着等），
	// 所以校验和记账拆成两段。
	storeMu.RLock()
	dup := ""
	for _, site := range db.Sites {
		if strings.EqualFold(site.Name, name) {
			dup = "这个网站名已经用过了，换一个"
			break
		}
	}
	domainWhy := ""
	if domain != "" {
		domainWhy = domainTaken(domain, 0)
	}
	// 没域名要占 80：一台机器只有第一个能占 IP 直达的位置，后面的自动挑端口，
	// 否则两份 default_server 一撞，nginx -t 不过，整机站点全挂。
	port := 80
	if domain == "" && !shouldBeDefault80(name) {
		port = pickFreeSitePort()
	}
	owner := 0
	if me := currentUser(r); me != nil {
		owner = me.ID
	}
	storeMu.RUnlock()
	if dup != "" {
		failJSON(w, dup, 1)
		return
	}
	if domainWhy != "" {
		failJSON(w, domainWhy, 1)
		return
	}
	d := siteDraft{
		name: name, domain: domain, root: filepath.Join(NginxWebRoot, name),
		port: port, php: 0, remark: "WordPress", owner: owner,
	}
	// 第二段：锁外建目录、写配置、发布 nginx、等它真起来，和别的建站排同一队。
	siteCreateMu.Lock()
	id, why := publishSiteDraft(d, sessionOf(r).Username, "新增站点", func() string {
		for _, site := range db.Sites {
			if strings.EqualFold(site.Name, d.name) {
				return "这个网站名刚被别人用掉了，换一个再来"
			}
		}
		if d.domain != "" {
			if dw := domainTaken(d.domain, 0); dw != "" {
				return dw
			}
		}
		return ""
	})
	siteCreateMu.Unlock()
	if why != "" {
		failJSON(w, why, 1)
		return
	}

	// 站建好了，接着在后台装 WordPress，跟"我的网站"里点那个按钮是同一套流程
	wpDeployStart(id, name, domain, sessionOf(r).Username)
	okJSON(w, map[string]any{"id": id, "site_id": id, "running": true,
		"access_url": accessURLFor(r, domain, port), "port": port},
		"网站建好了，正在装 WordPress。装完会弹出来告诉你后台账号密码")
}

// ---------- 设置 ----------
func apiSettingsGet(w http.ResponseWriter, r *http.Request) {
	s := sessionOf(r)
	u := currentUser(r)
	role := ""
	if u != nil {
		role = u.Role
	}
	// 概况数字按身份给：站点管理员看到的是「他自己」的记录条数，
	// 不是全站数字。给他全站数字既没用，也等于告诉他别人折腾了多少。
	loginCount, opCount, dbCount := len(db.Logins), len(db.Ops), len(db.Dbs)
	if u != nil && u.Role != RoleAdmin {
		loginCount, opCount, dbCount = 0, 0, 0
		for _, l := range db.Logins {
			if l.Username == s.Username {
				loginCount++
			}
		}
		for _, o := range db.Ops {
			if o.Username == s.Username {
				opCount++
			}
		}
	}
	resp := map[string]any{
		"panel_name":      db.getSetting("panel_name"),
		"panel_version":   db.getSetting("panel_version"),
		"sys_guard":       sysGuardMode(),
		"username":        s.Username,
		"role":            role,
		"login_count":     loginCount,
		"operation_count": opCount,
		"site_count":      len(visibleSites(r)),
		"db_count":        dbCount,
	}
	// 落盘出没出错只告诉管理员：这是服务器的事，站点管理员看了也帮不上忙。
	if u != nil && u.Role == RoleAdmin {
		if e, at := saveFailState(); e != "" {
			resp["save_error"] = e
			resp["save_error_at"] = at
		}
	}
	okJSON(w, resp, "ok")
}

// 面板名会印在每页标题、侧栏和通知里，长度总得有个头。
const panelNameMaxLen = 60

func apiSettingsPanel(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	// 只读期间这个接口只认一件事：把它自己关掉。要是放开了改别的字段，
	// 那"只读"就有个后门——锁着还能从这儿换面板名、松动系统保护档位。
	if readonlyOn() {
		if strVal(m, "readonly") != "0" {
			failJSON(w, "面板正设成「只给人看」，这儿只能把它关掉，别的改不了", 1)
			return
		}
		readonlySet(false)
		db.logOp(sessionOf(r).Username, "关掉整机只读", "恢复可编辑")
		okJSON(w, nil, "已恢复：现在可以正常改了")
		return
	}
	// 一次请求可能同时带好几个字段。以前是边校验边落库：前两项写进去了，
	// 第三项校验不过就直接 return 报错——用户看到"保存失败"，其实前面几项已经生效了，
	// 再打开页面发现"一半改了"，也不知道该不该信那句失败。所以改成两段：
	// 先把每个字段都验一遍，全过了再一起写进去；中间有一项不过，一个字节都不动。
	newName := strings.TrimSpace(strVal(m, "panel_name"))
	if newName != "" {
		// 面板名会出现在每个页面的标题、侧栏和 IM 通知里，长度得有个头。
		// 之前只挡空值，有人写过上万字符，之后每渲染一页都得背着它。
		if utf8.RuneCountInString(newName) > panelNameMaxLen {
			failJSON(w, fmt.Sprintf("面板名太长了，%d 个字以内（现在 %d 个）——它会印在每页标题和侧栏上；这一次什么都没改", panelNameMaxLen, utf8.RuneCountInString(newName)), 1)
			return
		}
	}
	// 档位本身不设闸门：设成「只看不动」以后还得能改回来，否则面板就锁死了。
	// 但要留日志——谁在什么时候解开过锁，得查得到。
	newGuard := strings.ToLower(strings.TrimSpace(strVal(m, "sys_guard")))
	if newGuard != "" {
		switch newGuard {
		case sysGuardFull, sysGuardConfirm, sysGuardReadonly:
		default:
			failJSON(w, "保护档位只有三种：完全放开、改前确认、只看不动；这一次什么都没改", 1)
			return
		}
	}
	// 整机只读：开了以后，除了登录/登出和这一处，所有改东西的请求都在
	// storeGuard 里被挡下（见 readonly.go）。这里只负责开关本身，并留日志。
	newRO := strings.TrimSpace(strVal(m, "readonly"))
	if newRO != "" && newRO != "1" && newRO != "0" {
		failJSON(w, "整机只读只有开和关两种；这一次什么都没改", 1)
		return
	}

	// 校验都过了，这里才开始动台账
	who := sessionOf(r).Username
	if newName != "" {
		db.setSetting("panel_name", newName)
	}
	if newGuard != "" && newGuard != sysGuardMode() {
		db.setSetting(sysGuardKey, newGuard)
		zh := map[string]string{
			sysGuardFull:     "完全放开",
			sysGuardConfirm:  "改前确认",
			sysGuardReadonly: "只看不动",
		}[newGuard]
		db.logOp(who, "改系统操作保护档位", zh)
	}
	switch newRO {
	case "1":
		if !readonlyOn() {
			readonlySet(true)
			db.logOp(who, "打开整机只读", "只给人看，不改东西")
		}
	case "0":
		if readonlyOn() {
			readonlySet(false)
			db.logOp(who, "关掉整机只读", "恢复可编辑")
		}
	}
	okJSON(w, nil, "面板设置已保存")
}

func apiSettingsPassword(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	old := strVal(m, "old")
	newPw := strVal(m, "new")
	confirm := strVal(m, "confirm")
	if len(newPw) < 6 {
		failJSON(w, "新密码长度至少 6 位", 1)
		return
	}
	if newPw != confirm {
		failJSON(w, "两次输入的新密码不一致", 1)
		return
	}
	s := sessionOf(r)

	// 这条请求不占全局锁（bcrypt 要半秒，占着就是全站跟着等），
	// 所以这里分三段：读锁抄哈希 → 锁外算 → 写锁复核后落盘。
	storeMu.RLock()
	u := db.userByID(s.UID)
	var oldHash, role string
	if u != nil {
		oldHash, role = u.Password, u.Role
	}
	storeMu.RUnlock()
	if u == nil || !checkPassword(oldHash, old) {
		failJSON(w, "原密码错误", 1)
		return
	}
	// 两件慢活都在锁外：算新哈希（bcrypt）、造新令牌。
	newHash := hashPassword(newPw)
	newToken := randomToken()

	storeMu.Lock()
	// 锁外这一小会儿，可能另一个人已经把密码改了（两个窗口同时改）。
	// 哈希对不上就说明改过，直接拒，别拿旧密码算出来的哈希盖上去。
	u = db.userByID(s.UID)
	if u == nil || u.Password != oldHash {
		storeMu.Unlock()
		failCode(w, codeStateConflict, "刚才密码在别处被改过了，重新登录再改一次")
		return
	}
	u.Password = newHash
	u.SessToken = newToken // 轮换会话令牌：使所有旧会话立即失效
	db.save()
	if role == RoleAdmin {
		// 只有管理员改密才算"初始密码已作废"。站点管理员改自己的密码，
		// 不该把管理员的强制改密状态一起抹掉。
		db.setSetting("default_password_in_use", "0")
	}
	db.logOp(s.Username, "修改密码", "")
	storeMu.Unlock()

	if role == RoleAdmin {
		_ = os.Remove(filepath.Join(DataDir, "initial_password.txt"))
	}
	okJSON(w, nil, "密码修改成功，请重新登录")
}

// settingsLogRows 是设置页日志卡一次给多少条。卡头上写的就是「最近 50 条」，
// 接口以前把整本台账全塞过去：测试机攒到 183 条，这一张卡就撑出十几屏，
// 改个密码得先滚过一整墙日志，页面看着就乱。
const settingsLogRows = 50

func apiSettingsLogs(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("type")
	storeMu.RLock()
	if kind == "operation" {
		rows := lastRowsDesc(db.Ops, settingsLogRows)
		storeMu.RUnlock()
		okJSON(w, rows, "ok")
		return
	}
	rows := lastRowsDesc(db.Logins, settingsLogRows)
	storeMu.RUnlock()
	okJSON(w, rows, "ok")
}

// lastRowsDesc 取切片末尾 n 条，并按「最后发生的排最前」返回。
// 日志是顺着发生顺序往后 append 的，原样给前端最旧的在最上面，
// 想看刚才干了啥得一直滚到底。卡头写的是「最近」，那就把最近的放最上面。
// 返回空切片而不是 nil：序列化成 [] 前端不会炸，null 会。
func lastRowsDesc[T any](s []T, n int) []T {
	out := []T{}
	if n <= 0 || len(s) == 0 {
		return out
	}
	start := len(s) - n
	if start < 0 {
		start = 0
	}
	out = make([]T, 0, len(s)-start)
	for i := len(s) - 1; i >= start; i-- {
		out = append(out, s[i])
	}
	return out
}

// apiSSLSyncNames 按证书文件里的实际名字改台账。
//
// 26 年 12 月那批证书的台账是照"申请名单"写的：名单里带 www，证书里只有主域名。
// 页面上一直写着"这一张还管 www.xxx"，实际一打开就是证书不对的红页。
// 新签发的已经以文件为准了，老记录得有人愿意按一下才改得过来——
// 读证书文件、写台账，都在这一个动作里，改完回一句人话。
func apiSSLSyncNames(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var c *SSLCert
	for i := range db.Certs {
		if db.Certs[i].ID == id {
			c = &db.Certs[i]
			break
		}
	}
	if c == nil {
		failJSON(w, "这张证书不在台账里，刷新页面看看", 1105)
		return
	}
	actual := readCertDNSNames(c.CertPath)
	if len(actual) == 0 {
		failJSON(w, "证书文件读不出来（可能被删了、或者搬机器时没带过来），台账改不了。到「网站加密锁」重新申请一次证书", 1)
		return
	}
	old := c.Domains
	if len(old) == 0 {
		old = []string{c.Domain}
	}
	miss := missingCertNames(actual, old) // 双向都看：文件里有台账里没有的，也要补上
	if len(missingCertNames(old, actual)) == 0 && len(miss) == 0 {
		okJSON(w, map[string]any{"domains": actual, "note": "台账跟证书文件本来就是一致的，没动"},
			"台账跟证书文件本来就是一致的，没动")
		return
	}
	c.Domains = actual
	db.save()
	db.logOp(sessionOf(r).Username, "按证书文件改台账", c.Domain)
	shown := make([]string, len(actual))
	for i, n := range actual {
		shown[i] = domainDisplay(n)
	}
	msg := "改好了。这张证书实际覆盖 " + strings.Join(shown, "、") + "，台账按这个记"
	if gone := missingCertNames(old, actual); len(gone) > 0 {
		shownGone := make([]string, len(gone))
		for i, n := range gone {
			shownGone[i] = domainDisplay(n)
		}
		msg += "；" + strings.Join(shownGone, "、") + " 证书里没有，拿它打开会提示证书不对，要用就单独申请一张"
	}
	okJSON(w, map[string]any{"domains": actual, "note": msg}, msg)
}
