// 导入备份包：把「备份」变成「搬家」。
// 这里做三件事：先预检（不通过就一步都不动）、再逐项落地、最后逐项报结果。
// 回退策略是「不回退」：已经成功的项保留，失败的逐条列出来。
// 原因很实在——中途整体回滚会把用户新机上原本好好的东西也卷进去，比留下半成品更糟。
package panel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// importIssue 预检结论。block 必须解决才能导，warn 是能导但要知道的坑。
type importIssue struct {
	Level string `json:"level"` // block / warn
	Text  string `json:"text"`
}

// importStep 执行结果，一项一行
type importStep struct {
	Kind string `json:"kind"` // site / db / cron
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Msg  string `json:"msg"`
}

func importDir(token string) string {
	return filepath.Join(DataDir, "import", safeFileBase(token))
}

// sweepImportDirs 清掉 24 小时前没走完的导入临时目录。
// 用户传了包、看完预检的冲突提示就走了，或者干脆关掉了页面，
// 这些目录会一直留在盘上（一个包可能几百 MB），不清就等着磁盘满。
func sweepImportDirs() {
	root := filepath.Join(DataDir, "import")
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cut := time.Now().Add(-24 * time.Hour)
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil || !info.ModTime().Before(cut) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, e.Name()))
	}
}

// apiBackupImportUpload 收包 → 解开 → 读清单 → 预检，一步不动真实环境。
func apiBackupImportUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<30)
	// 大包解析时标准库会在临时目录留副本，收完必须自己删
	defer multipartTempCleaner(r)
	file, hdr, err := r.FormFile("file")
	if err != nil || hdr == nil {
		failJSON(w, "没收到文件。选一个 .tar.gz 备份包再传", 1)
		return
	}
	defer file.Close()
	if hdr.Size > 1<<30 {
		failJSON(w, "包太大了（上限 1GB）", 1)
		return
	}

	sweepImportDirs()

	token := randomToken()
	dir := importDir(token)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		failJSON(w, "临时目录建不起来，看磁盘", 1)
		return
	}
	pkg := filepath.Join(dir, "pkg.tar.gz")
	out, err := os.Create(pkg) // #nosec G304 -- 备份包落点由数据目录 + 随机名组成，不含外部输入
	if err != nil {
		failJSON(w, "存包失败", 1)
		return
	}
	if _, err := io.Copy(out, file); err != nil {
		out.Close()
		_ = os.RemoveAll(dir)
		failJSON(w, "传一半断了，重传一次", 1)
		return
	}
	out.Close()

	xdir := filepath.Join(dir, "x")
	if _, err := extractTarGz(pkg, xdir, false); err != nil {
		_ = os.RemoveAll(dir)
		// 不要一律说成"包坏了"：空间不够、文件太多，这些原因用户能自己处理，
		// 糊成一句"解不开"等于让人白折腾。
		failJSON(w, "这个包没法解开："+err.Error(), 1)
		return
	}
	// 解开就把包删掉：留着它等于同一份数据占两倍磁盘
	_ = os.Remove(pkg)
	man, err := readManifest(xdir)
	if err != nil {
		_ = os.RemoveAll(dir)
		failJSON(w, err.Error(), 1)
		return
	}
	issues := precheckImport(man, xdir)
	canRun := true
	for _, it := range issues {
		if it.Level == "block" {
			canRun = false
		}
	}
	okJSON(w, map[string]any{
		"token": token, "manifest": man, "issues": issues, "can_run": canRun,
	}, "")
}

// readManifest 清单读不出来就不许往下走：没有清单，包里到底有什么全靠猜。
func readManifest(xdir string) (*backupManifest, error) {
	p := filepath.Join(xdir, "manifest.json")
	raw, err := os.ReadFile(p) // #nosec G304 -- 读取的是刚由本程序写出的备份包
	if err != nil {
		return nil, fmt.Errorf("包里没有 manifest.json。这可能是旧版本做的包，或者不是备份包")
	}
	var man backupManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return nil, fmt.Errorf("manifest.json 读不出来，包可能坏了")
	}
	if man.Kind != "full" && man.Kind != "selective" {
		return nil, fmt.Errorf("清单格式不认识（kind=%s）", man.Kind)
	}
	return &man, nil
}

// precheckImport 预检：能不能导、导了要注意什么。只读，不动任何东西。
func precheckImport(man *backupManifest, xdir string) []importIssue {
	out := []importIssue{}

	// 站点：重名、域名撞车
	for _, s := range man.Sites {
		for _, ex := range db.Sites {
			if ex.Name == s.Name {
				out = append(out, importIssue{"block",
					fmt.Sprintf("网站名「%s」这台机器上已经有了，先改名或删掉再导", s.Name)})
			} else if s.Domain != "" && sameDomain(ex.Domain, s.Domain) {
				out = append(out, importIssue{"block",
					fmt.Sprintf("域名 %s 已经被本机的「%s」占用，两个站用同一个域名会互相抢请求", s.Domain, ex.Name)})
			}
		}
		if _, err := os.Stat(filepath.Join(xdir, "files", s.Name)); err != nil {
			out = append(out, importIssue{"block",
				fmt.Sprintf("包里没有「%s」的网站文件，导过去是个空站", s.Name)})
		}
		// PHP 版本：包里记了哪个版本，就要求新机有那个版本。
		// 只判断「有没有任意一个 PHP-FPM」是不够的——老站跑 7.4、新机只有 8.3，
		// socket 明明在，导过去照样白屏。
		if s.PHP == 1 {
			have := []string{}
			for _, v := range scanPHPVersions() {
				if v.Socket != "" {
					have = append(have, v.Version)
				}
			}
			if s.PHPVersion == "" {
				out = append(out, importIssue{"warn",
					fmt.Sprintf("「%s」的备份包里没记 PHP 版本（旧格式）。导入时会用本机版本，程序对不上可能白屏", s.Name)})
			} else if phpSocketFor(s.PHPVersion) == "" {
				out = append(out, importIssue{"warn",
					fmt.Sprintf("「%s」原来跑 PHP %s，这台机器没有这个版本的 FPM（本机只有：%s）。这一个站会导入失败，其他项照常",
						s.Name, s.PHPVersion, strings.Join(have, "、"))})
			}
		}
	}

	// 库：同名库已存在
	for _, d := range man.Databases {
		if findDatabaseByName(d.Name) != nil {
			out = append(out, importIssue{"block",
				fmt.Sprintf("数据库「%s」这台机器上已经有了，先改名再导", d.Name)})
		}
		if _, err := os.Stat(filepath.Join(xdir, "sql", d.Name+".sql")); err != nil {
			out = append(out, importIssue{"warn",
				fmt.Sprintf("清单里有库「%s」但包里没有它的数据文件，只能建个空库", d.Name)})
		}
	}

	// 计划任务：表达式不合法就跳过（照抄一条坏表达式会把系统 cron 搞坏）
	for _, j := range man.Crons {
		if !cronTimingValid(j.Timing) {
			out = append(out, importIssue{"warn",
				fmt.Sprintf("任务「%s」的时间格式不对（%s），会被跳过", j.Name, j.Timing)})
		}
	}

	// 磁盘：解出来的东西大概占多少，留三倍余量
	if size := dirSize(xdir); size > 0 {
		if free := freeBytes(); free > 0 && free < size*3 {
			out = append(out, importIssue{"block",
				fmt.Sprintf("磁盘不够：包解开约 %s，这台机器只剩 %s", humanSize(size), humanSize(free))})
		}
	}

	// 证书
	if len(man.Certs) > 0 {
		out = append(out, importIssue{"warn",
			fmt.Sprintf("包里带了 %d 张证书。证书和域名绑死，换了机器建议去「网站加密锁」重新申请，这里不会自动装", len(man.Certs))})
	}

	// 应用：名字、域名、端口、文件带没带
	out = append(out, appPrecheck(man, false)...)

	// 台账
	if man.Kind == "full" {
		out = append(out, importIssue{"warn",
			"这是全量包，含面板台账。导入不会覆盖本机现在的台账，只按清单补建网站和库"})
	}
	return out
}

// apiBackupImportRun 真导。只导清单里的站点和库，逐项报结果。
func apiBackupImportRun(w http.ResponseWriter, r *http.Request) {
	// 导入会往网站目录里放文件，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()
	m := jsonBody(r)
	token := strVal(m, "token")
	if token == "" {
		failJSON(w, "缺少导入令牌，重新上传一次", 1)
		return
	}
	dir := importDir(token)
	xdir := filepath.Join(dir, "x")
	man, err := readManifest(xdir)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 执行前再预检一次：上传到点确认之间，可能有人刚建了同名站
	for _, it := range precheckImport(man, xdir) {
		if it.Level == "block" {
			failJSON(w, it.Text, 1)
			return
		}
	}

	steps := runImportSteps(r, xdir, man)
	_ = os.RemoveAll(dir)
	good, bad := 0, 0
	for _, s := range steps {
		if s.OK {
			good++
		} else {
			bad++
		}
	}
	db.logOp(sessionOf(r).Username, "导入备份包", fmt.Sprintf("成功 %d 项，失败 %d 项", good, bad))
	msg := fmt.Sprintf("导入完成：成功 %d 项", good)
	if bad > 0 {
		msg = fmt.Sprintf("导入完成：成功 %d 项，失败 %d 项，看下面每一条的原因", good, bad)
	}
	okJSON(w, map[string]any{"steps": steps}, msg)
}

// runImportSteps 按清单一项一项建。导入和"恢复自选备份"共用这一套：
// 自选包里没有台账，只能照清单补，不能假装恢复成功。
func runImportSteps(r *http.Request, xdir string, man *backupManifest) []importStep {
	steps := []importStep{}
	// 站点名 -> 新建出来的 Site，供库归属用
	newSites := map[string]Site{}

	for _, s := range man.Sites {
		st, msg := importOneSite(r, s, xdir)
		steps = append(steps, importStep{"site", s.Name, st != nil, msg})
		if st != nil {
			newSites[s.Name] = *st
		}
	}

	for _, d := range man.Databases {
		ok, msg := importOneDB(d, xdir, newSites)
		steps = append(steps, importStep{"db", d.Name, ok, msg})
	}

	for _, j := range man.Crons {
		ok, msg := importOneCron(j)
		steps = append(steps, importStep{"cron", j.Name, ok, msg})
	}

	// 应用放最后：它不依赖站点和库，但反代配置发布时会跑一次 nginx -t，
	// 等前面都落定了再验，一次就能验全。
	for _, a := range man.Apps {
		st, msg := importOneApp(a, xdir)
		steps = append(steps, importStep{"app", a.Name, st != nil, msg})
	}
	return steps
}

// importSitePort 定这个从包里恢复出来的站用哪个端口，顺手给一句白话说明。
//
// 包里没域名就按"用 IP 打开"装。IP 直达位（80）已经让别的站占了时只能单独给个端口，
// 不然两份 default_server 打架、后发的这份被 nginx 忽略。以前这里闷着头换端口不说，
// 用户按"用 IP 打开"的习惯试，打不开就以为恢复失败——其实站好好的，只是不在 80 上。
//
// 拆成纯函数是为了单测：造一个真包、真发 nginx 配置、真改属主，代价大得多。
func importSitePort(name, domain string, want int) (int, string) {
	if want < 1 || want > 65535 {
		want = 80
	}
	if domain == "" && want == 80 && !shouldBeDefault80(name) {
		p := pickFreeSitePort()
		return p, "这台机器的 80 端口已经给另一个没域名的网站用了，这个站改到 IP:" + itoa(p) +
			" 打开（云服务器的安全组要放行 " + itoa(p) + " 端口）"
	}
	return want, ""
}

// importOneSite 建目录 → 写配置 → 发布 → 文件覆盖 → 台账。
// 顺序不能乱：配置必须先能用（nginx -t 过），再往里灌文件。
func importOneSite(r *http.Request, s manifestSite, xdir string) (*Site, string) {
	name := s.Name
	if !safeToken(name) {
		return nil, "站点名不合法，跳过"
	}
	root := filepath.Join(NginxWebRoot, name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, "建目录失败：" + err.Error()
	}

	// 包里没域名：就按"用 IP 打开"来装。编个 name.example.com 的话，
	// 导入完用 IP 一开还是提示"要用自己的域名访问"，人家以为备份白导了。
	port, portNote := importSitePort(name, s.Domain, s.Port)
	domain := s.Domain
	willDefault := domain == "" && port == 80
	if willDefault {
		if err := yieldDefaultServer(); err != nil {
			return nil, "准备站点默认位失败：" + err.Error()
		}
	}
	phpVer := s.PHPVersion
	if s.PHP == 1 && phpVer == "" {
		phpVer = firstRunningPHPVersion()
	}
	// 框架站的根在子目录里，清单里存的是相对段，拼到这次新建的目录上。
	docRoot := ""
	if sub := strings.TrimSpace(s.DocSub); sub != "" && docSubSafe(sub) {
		docRoot = filepath.Join(root, sub)
	} else if sub != "" {
		return nil, "包里的网站根目录写得不对（" + sub + "），不敢照它配，这个站跳过"
	}
	nginxRoot := root
	if docRoot != "" {
		nginxRoot = docRoot
	}
	conf, cerr := renderNginxConf(name, domain, nginxRoot, port, s.PHP, phpVer, s.ForceHTTPS == 1,
		nginxOpts{PreferWWW: s.PreferWWW, Adv: s.Adv})
	if cerr != nil {
		return nil, cerr.Error()
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), name+".conf")
	if err := os.WriteFile(localConf, []byte(conf), 0o644); err != nil {
		if willDefault {
			_, _ = ensureDefaultServer()
		}
		return nil, "写站点配置失败"
	}
	if err := publishNginxFn(name, localConf); err != nil {
		if willDefault {
			_, _ = ensureDefaultServer()
		}
		return nil, err.Error()
	}

	// 文件覆盖进去（保留包里的目录结构）
	src := filepath.Join(xdir, "files", name)
	if err := copyTree(src, root); err != nil {
		return nil, "网站配置好了，但文件没拷完：" + err.Error()
	}
	// 拷过来的文件属主是跑面板的那个账号（root）。不改的话站能打开，
	// 但后台传图、插件写缓存、缓存目录全没权限——用户过两天才发现"图传不上去"。
	chownNote := ""
	if err := chownSiteTree(name, root); err != nil {
		chownNote = "，但文件属主没改过来（" + err.Error() + "），后台传图、写缓存可能会失败"
	}

	owner := 0
	if u := currentUser(r); u != nil {
		owner = u.ID
	}
	id := db.next("sites")
	site := Site{
		ID: id, Name: name, Domain: domain, RootPath: root, DocRoot: docRoot,
		Port: port, PHPEnabled: s.PHP, PHPVersion: phpVer, Status: 1, Remark: s.Remark,
		ForceHTTPS: s.ForceHTTPS, PreferWWW: s.PreferWWW, Adv: s.Adv,
		OwnerID: owner, CreatedAt: now(),
	}
	db.Sites = append(db.Sites, site)
	db.save()
	// 不在这儿对 WordPress 地址：这一步只建站，库要等下面 importOneDB 才导回来，
	// 现在去读 siteurl 必然读到"表不存在"。地址同步统一放在 runRestoreSteps 末尾，
	// 等站和库都落定了再对一遍。
	msg := "网站已建好，文件已就位" + chownNote
	if portNote != "" {
		msg += "。" + portNote
	}
	return &site, msg
}

// importOneDB 建库建用户 → 灌数据 → 台账。账号密码沿用清单里的，
// 这样站点配置文件里写的库密码不用改。
func importOneDB(d manifestDB, xdir string, newSites map[string]Site) (bool, string) {
	pw := d.Password
	if strings.TrimSpace(pw) == "" {
		pw = randomPassword(24)
	}
	rec, err := createDatabaseManual(createDatabaseInput{
		Name: d.Name, Account: d.Account, Password: pw, SiteName: d.SiteName,
	})
	if err != nil {
		return false, err.Error()
	}
	sqlFile := filepath.Join(xdir, "sql", d.Name+".sql")
	if _, err := os.Stat(sqlFile); err == nil {
		if err := importDatabase(*rec, sqlFile); err != nil {
			return false, "库建好了，数据没灌进去：" + err.Error()
		}
		return true, "库和数据都导进来了"
	}
	return true, "库建好了（包里没有数据文件，是个空库）"
}

// importOneCron 重建计划任务：台账 + 系统 crontab。
func importOneCron(j manifestCron) (bool, string) {
	if !cronTimingValid(j.Timing) {
		return false, "时间格式不对，跳过"
	}
	if !cronCommandValid(j.Command) {
		return false, "命令不合法（含换行或过长），跳过"
	}
	id := db.next("crons")
	job := CronJob{
		ID: id, Name: j.Name, Type: "shell", Timing: j.Timing,
		Command: j.Command, Status: j.Status, CreatedAt: now(),
	}
	if job.Status != 1 {
		job.Status = 0
	}
	db.Crons = append(db.Crons, job)
	if err := applyCron(job); err != nil {
		return false, "记下来了，但没写进系统定时任务：" + err.Error()
	}
	db.save()
	if job.Status == 1 {
		return true, "计划任务已重建并生效"
	}
	return true, "计划任务已重建（原状态是停用）"
}

// freeBytes 目标盘剩余空间。取站点根目录所在分区，因为文件是往那儿解。
func freeBytes() int64 { return freeBytesOf(NginxWebRoot) }

// freeBytesAt 抽成变量，测试才能伪造"磁盘只剩一点点"的现场。
var freeBytesAt = freeBytesOf

// freeBytesOf 指定目录所在分区还剩多少。查不出来返回 0，调用方据此跳过预判。
func freeBytesOf(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// docSubSafe 清单里的相对段能不能用：不许绝对路径、不许 .. 跳出去。
// 清单是外来文件，跟备份包里的其他东西一样不能直接信。
func docSubSafe(sub string) bool {
	if sub == "" || filepath.IsAbs(sub) || strings.HasPrefix(sub, "/") {
		return false
	}
	clean := filepath.Clean(sub)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return false
	}
	return !strings.Contains(clean, ".."+string(filepath.Separator))
}
