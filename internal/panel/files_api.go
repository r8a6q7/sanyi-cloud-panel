package panel

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
