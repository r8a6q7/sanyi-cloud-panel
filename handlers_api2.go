// 其余模块 API：文件、计划任务、防火墙、SSL、Docker、应用商店、设置。
package main

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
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
	rel := r.URL.Query().Get("path")
	rel = strings.Trim(rel, "/")
	p, err := safePath(rel)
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
	entries := []fe{}
	names, err := os.ReadDir(p)
	if err != nil {
		names = nil
	}
	for _, e := range names {
		full := filepath.Join(p, e.Name())
		isDir := e.IsDir()
		var size int64
		mtime := ""
		if fi, err := os.Stat(full); err == nil {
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
	okJSON(w, map[string]any{
		"current": cur, "parent": parent, "base": NginxWebRoot, "entries": entries,
	}, "ok")
}

func apiFilesRead(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	p, err := safePath(rel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	// 只允许读文本且限制大小：直接 os.ReadFile 一个几十 GB 的日志会把内存打爆。
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		failJSON(w, "文件不存在或不是文本文件", 1)
		return
	}
	const maxRead = 20 << 20 // 20MB
	if fi.Size() > maxRead {
		failJSON(w, "文件过大（超过 20MB），请用「下载」或命令行查看", 1)
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		failJSON(w, "文件不存在或不是文本文件", 1)
		return
	}
	okJSON(w, map[string]any{"content": string(b), "path": rel}, "ok")
}

func apiFilesWrite(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	rel := strVal(m, "path")
	content := strVal(m, "content")
	p, err := safePath(rel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		failJSON(w, "保存失败", 1)
		return
	}
	db.logOp(sessionOf(r).Username, "编辑文件", rel)
	okJSON(w, nil, "保存成功")
}

func apiFilesMkdir(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	base, err := safePath(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	name := strVal(m, "name")
	if !validName(name) {
		failJSON(w, "名称不合法（不能为空、不能含 / \\ 或 ..）", 1)
		return
	}
	dest := filepath.Join(base, name)
	if !withinBase(dest) {
		failJSON(w, "无权访问", 1)
		return
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		failJSON(w, "创建失败", 1)
		return
	}
	okJSON(w, nil, "目录创建成功")
}

func apiFilesMkfile(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	base, err := safePath(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	name := strVal(m, "name")
	if !validName(name) {
		failJSON(w, "名称不合法（不能为空、不能含 / \\ 或 ..）", 1)
		return
	}
	dest := filepath.Join(base, name)
	if !withinBase(dest) {
		failJSON(w, "无权访问", 1)
		return
	}
	if err := os.WriteFile(dest, []byte(""), 0o644); err != nil {
		failJSON(w, "创建失败", 1)
		return
	}
	okJSON(w, nil, "文件创建成功")
}

func apiFilesDelete(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	p, err := safePath(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	// 不允许删除站点根目录本身：挪走会把这个目录下所有网站文件清空。
	base, _ := filepath.Abs(NginxWebRoot)
	if ap, e := filepath.Abs(p); e == nil && ap == base {
		failJSON(w, "不能删除整个站点根目录，请进入具体目录再删", 1)
		return
	}
	if _, err := moveToTrash(p); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "删除", strVal(m, "path"))
	okJSON(w, nil, "已放进回收站，30 天内可还原")
}

func apiFilesRename(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	p, err := safePath(strVal(m, "path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	name := strVal(m, "name")
	if !validName(name) {
		failJSON(w, "名称不合法（不能为空、不能含 / \\ 或 ..）", 1)
		return
	}
	dest := filepath.Join(filepath.Dir(p), name)
	if !withinBase(dest) {
		failJSON(w, "无权访问", 1)
		return
	}
	if err := os.Rename(p, dest); err != nil {
		failJSON(w, "重命名失败", 1)
		return
	}
	okJSON(w, nil, "重命名成功")
}

func apiFilesDownload(w http.ResponseWriter, r *http.Request) {
	p, err := safePath(r.URL.Query().Get("path"))
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	if !isFile(p) {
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
	http.ServeFile(w, r, p)
}

func apiFilesUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 300<<20) // 上传上限 300MB
	rel := r.FormValue("path")
	file, header, err := r.FormFile("file")
	if err != nil || header == nil || header.Filename == "" {
		failJSON(w, "未选择文件", 1)
		return
	}
	defer file.Close()
	if header.Size > 256<<20 {
		failJSON(w, "文件过大（上限 256MB）", 1)
		return
	}
	// 文件名必须过白名单：形如 "../../etc/cron.d/x" 的文件名，配合
	// filepath.Base 会让写入目标跳回上级目录，以 root 身份写任意位置。
	name := header.Filename
	if !validName(name) {
		failJSON(w, "文件名不合法（不能含 / \\ 或 ..），请改名后再传", 1)
		return
	}
	p, err := safePath(rel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	dst := filepath.Join(p, name)
	// 最终目标再确认一次没越界（防软链/边界写法）
	if !withinBase(dst) {
		failJSON(w, "无权访问", 1)
		return
	}
	// 先往同目录的临时文件里写，写完整了再改名字顶上去。
	// 直接往目标写的话，中途出错（磁盘满最常见）会把原来那个文件毁成半截：
	// 用户只看到一句"写入失败"，以为没动，其实站已经白了。
	perm := fs.FileMode(0o644)
	if fi, statErr := os.Stat(dst); statErr == nil {
		perm = fi.Mode().Perm() // 覆盖已有文件时沿用原权限，别把只读文件顶成谁都能读
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".sanyi-upload-*")
	if err != nil {
		failJSON(w, "上传失败：临时文件建不出来，先看磁盘是不是满了", 1)
		return
	}
	tmpDst := out.Name()
	// Close 的错误必须查：磁盘满的时候，往往是 Close 才把错误吐出来。
	_, copyErr := fileCopy(out, file)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpDst)
		failJSON(w, "写入失败，原来那个文件没动（多半是磁盘满了）", 1)
		return
	}
	_ = os.Chmod(tmpDst, perm)
	if err := os.Rename(tmpDst, dst); err != nil {
		_ = os.Remove(tmpDst)
		failJSON(w, "替换没成，原来那个文件没动", 1)
		return
	}
	db.logOp(sessionOf(r).Username, "上传", header.Filename)
	okJSON(w, nil, "上传成功")
}

// fileCopy 抽成变量，测试才能模拟"写到一半磁盘满了"。
var fileCopy = io.Copy

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// ---------- 计划任务 ----------
func apiCronList(w http.ResponseWriter, r *http.Request) {
	okJSON(w, db.Crons, "ok")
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
	okJSON(w, visibleCerts(r), "ok")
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
		failJSON(w, "域名不能为空", 1)
		return
	}
	id := db.next("ssl_certs")
	db.Certs = append(db.Certs, SSLCert{
		ID: id, Domain: domain, Issuer: strVal(m, "issuer"),
		ValidFrom: strVal(m, "valid_from"), ValidTo: strVal(m, "valid_to"),
		Status: "valid", Remark: strVal(m, "remark"), CreatedAt: now(),
	})
	db.save()
	db.logOp(sessionOf(r).Username, "登记证书", domain)
	okJSON(w, map[string]any{"id": id}, "证书登记成功")
}

func apiSSLDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Certs {
		if db.Certs[i].ID == id {
			db.Certs = append(db.Certs[:i], db.Certs[i+1:]...)
			db.save()
			okJSON(w, nil, "证书已删除")
			return
		}
	}
	failJSON(w, "证书不存在", 1)
}

// apiSSLApply 真实调用 acme.sh 申请并安装证书（可能耗时几十秒）。
func apiSSLApply(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := strVal(m, "domain")
	if domain == "" {
		failJSON(w, "域名不能为空", 1)
		return
	}
	cert, err := issueCertificate(domain, strVal(m, "email"))
	if err != nil {
		db.logOp(sessionOf(r).Username, "申请证书失败", domain)
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "申请证书", domain)
	okJSON(w, map[string]any{"id": cert.ID, "domain": cert.Domain}, "证书申请成功，已经装好")
}

// apiSSLRenew 手动续期；force=1 时强制续。
func apiSSLRenew(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var domain string
	for _, c := range db.Certs {
		if c.ID == id {
			domain = c.Domain
		}
	}
	if domain == "" {
		failJSON(w, "证书不存在", 1)
		return
	}
	if !certBelongsTo(r, domain) {
		failJSON(w, "这个证书对应的域名不属于你", 1)
		return
	}
	force := r.URL.Query().Get("force") == "1"
	if err := renewCertificate(domain, force); err != nil {
		db.logOp(sessionOf(r).Username, "续期证书失败", domain)
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "续期证书", domain)
	okJSON(w, nil, "证书已续期")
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
func apiDockerInstall(w http.ResponseWriter, r *http.Request) {
	if !sysGuardGate(w, r, "在系统里装 Docker（会改软件源、装系统包、开系统服务）") {
		return
	}
	if err := dockerInstall(); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "安装Docker", "")
	okJSON(w, nil, "Docker 装好了，已经跑起来")
}

// apiDockerDaemon 启动已装但没在跑的 Docker 服务。
func apiDockerDaemon(w http.ResponseWriter, r *http.Request) {
	if !dockerInstalled() {
		failJSON(w, "还没装 Docker，先点「帮我装 Docker」", 1)
		return
	}
	if !sysGuardGate(w, r, "启动系统里的 Docker 服务") {
		return
	}
	if err := startDockerDaemon(); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "启动Docker", "")
	okJSON(w, nil, "Docker 服务已启动")
}

// apiDockerCtl 启动/停止/重启某个容器。
func apiDockerCtl(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	action := r.PathValue("action")
	if !sysGuardGate(w, r, "动系统里正在跑的容器 "+cid+"（启动/停止/重启）") {
		return
	}
	if err := dockerAction(cid, action); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	zh := map[string]string{"start": "启动容器", "stop": "停止容器", "restart": "重启容器"}[action]
	db.logOp(sessionOf(r).Username, zh, cid)
	okJSON(w, nil, "操作成功")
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

func apiMarketInstall(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	key := strVal(m, "key")
	if !sysGuardGate(w, r, "在系统里装「"+key+"」（会改软件源、装系统包、开系统服务）") {
		return
	}
	if err := marketInstall(key); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "应用商店安装", key)
	okJSON(w, nil, "装好了，服务已经跑起来")
}

func apiMarketWordpress(w http.ResponseWriter, r *http.Request) {
	failJSON(w, "这里还没接上。要一键装 WordPress，去「我的网站」页面，在站点那一行点「装 WordPress」，会自动建库、配 PHP、装好", 1)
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

func apiSettingsPanel(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	if name := strings.TrimSpace(strVal(m, "panel_name")); name != "" {
		db.setSetting("panel_name", name)
	}
	// 档位本身不设闸门：设成「只看不动」以后还得能改回来，否则面板就锁死了。
	// 但要留日志——谁在什么时候解开过锁，得查得到。
	if mode := strings.ToLower(strings.TrimSpace(strVal(m, "sys_guard"))); mode != "" {
		switch mode {
		case sysGuardFull, sysGuardConfirm, sysGuardReadonly:
			if mode != sysGuardMode() {
				db.setSetting(sysGuardKey, mode)
				zh := map[string]string{
					sysGuardFull:     "完全放开",
					sysGuardConfirm:  "改前确认",
					sysGuardReadonly: "只看不动",
				}[mode]
				db.logOp(sessionOf(r).Username, "改系统操作保护档位", zh)
			}
		default:
			failJSON(w, "保护档位只有三种：完全放开、改前确认、只看不动", 1)
			return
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
	u := db.userByID(s.UID)
	if u == nil || !checkPassword(u.Password, old) {
		failJSON(w, "原密码错误", 1)
		return
	}
	u.Password = hashPassword(newPw)
	u.SessToken = randomToken() // 轮换会话令牌：使所有旧会话立即失效
	db.save()
	if u.Role == RoleAdmin {
		// 只有管理员改密才算"初始密码已作废"。站点管理员改自己的密码，
		// 不该把管理员的强制改密状态一起抹掉。
		db.setSetting("default_password_in_use", "0")
		_ = os.Remove(filepath.Join(DataDir, "initial_password.txt"))
	}
	db.logOp(s.Username, "修改密码", "")
	okJSON(w, nil, "密码修改成功，请重新登录")
}

func apiSettingsLogs(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("type")
	if kind == "operation" {
		okJSON(w, db.Ops, "ok")
		return
	}
	okJSON(w, db.Logins, "ok")
}
