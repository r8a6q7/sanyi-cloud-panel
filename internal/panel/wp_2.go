package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ===== 原 wp_deploy.go =====
// apiWordPressDeploy 给已有站点一键装 WordPress：建库 -> 开 PHP -> 部署，全程自动。
// wpJob 一次装 WordPress 的进度。
// 放内存：进程重启任务就没了，页面显示"没在装"，用户重来一次即可
// （已经装好的站会被"已装过"拦住，不会重复覆盖）。
var (
	wpJobMu sync.Mutex
	wpJobs  = map[int]*wpJob{}
)

type wpJob struct {
	Running bool
	Done    bool
	Err     string
}

func wpJobGet(id int) wpJob {
	wpJobMu.Lock()
	defer wpJobMu.Unlock()
	if j, ok := wpJobs[id]; ok {
		return *j
	}
	return wpJob{}
}

func wpJobSet(id int, f func(*wpJob)) {
	wpJobMu.Lock()
	defer wpJobMu.Unlock()
	j, ok := wpJobs[id]
	if !ok {
		j = &wpJob{}
		wpJobs[id] = j
	}
	f(j)
}

// apiWordPressDeploy 只负责"开工"，真正干活放后台。
// 为什么不能同步等：装一次要下 wp-cli、补 PHP 包、下 WordPress 中文版、跑安装，
// 一两分钟的机器上常常 5 分钟往上。同步等的话页面早超时了——活干完了，
// 用户却看到"失败"，连后台密码都拿不到（密码只在那次响应里给一次）。
func apiWordPressDeploy(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// WP 部署会往站点目录里灌几千个文件，跟 AI 整站替换撞上就是一团乱
	if aiRejectIfBusy(w, id) {
		return
	}
	var name, domain, root string
	installed := false
	found := false
	// 注意：storeGuard 已经按请求方法给这一整个请求加了全局锁（POST 写锁），
	// handler 里绝不能再拿 storeMu——同一把不可重入的锁再拿一次就是当场自锁，
	// 全站跟着卡死（只有重启能救）。这里直接读台账即可。
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			name, domain = db.Sites[i].Name, db.Sites[i].Domain
			root = siteDocRoot(db.Sites[i])
			found = true
		}
	}
	for _, d := range db.Dbs {
		if d.SiteName == name {
			installed = true
		}
	}
	if !found {
		failJSON(w, "站点不存在，先建一个网站", 1)
		return
	}
	// 光"台账里有这个站名的库"不算装过：装到一半面板被重启、被更新、机器被
	// 重启，库已经建好、文件还没下来，这种情况照样拦住就变成死局——用户点一次
	// 说"已经装过"，站里却是空的，还没地方能恢复。库里真装着 WordPress 的
	// 标志是站点根下有 wp-config.php，以它为准。
	if installed && siteHasWPConfig(root) {
		failJSON(w, "这个站已经装过 WordPress 了，别重复装", 1)
		return
	}
	// 这个站里已经有别人的首页了：装 WordPress 会把首页顶掉，
	// 用户看到的就是"装完之后我原来的网站没了"。当场拦住，别事后解释。
	if fn := siteOwnHomepage(root); fn != "" {
		failJSON(w, "这个站的根目录里已经有一份自己的首页（"+fn+"）。WordPress 装进同一个目录会把它顶掉，原来的网页就打不开了。"+
			"想留着原来那份网页，就新建一个站专门装 WordPress；确实不要它了，先去「网站文件」把它删掉再来", 1)
		return
	}
	if j := wpJobGet(id); j.Running {
		failJSON(w, "正在装，别急。装完页面会自己弹出来告诉你账号密码", 1)
		return
	}
	// 用哪个库：0 = 本机自动建一个；>0 = 用登记过的外部库，库和账号都在那台机器上
	extDBID := 0
	if m := jsonBody(r); m != nil {
		extDBID = intFromAny(m["db_id"], 0)
	}
	if extDBID > 0 {
		var ext *Database
		for i := range db.Dbs {
			if db.Dbs[i].ID == extDBID && db.Dbs[i].External {
				ext = &db.Dbs[i]
				break
			}
		}
		if ext == nil {
			failJSON(w, "选的那个外部数据库不在台账里了，刷新页面重新选", 1)
			return
		}
		// 一个库只能伺候一个站：两个 WordPress 挤同一个库，表名一样，
		// 后装的会把先装的整站数据冲掉，这种"装完了"比没装更可怕。
		for _, other := range db.Sites {
			if other.Name == ext.SiteName && other.Name != name {
				failJSON(w, "这个外部库已经在给网站「"+other.Name+"」用了。一个库只能装一个网站，换个库或者新建一个", 1)
				return
			}
		}
	}
	wpJobSet(id, func(j *wpJob) { *j = wpJob{Running: true} })
	user := sessionOf(r).Username
	// 哪怕部署中途 panic，也保证 wpJob 复位、不卡死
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
		err = doWPDeploy(id, name, domain, user, extDBID)
	})
	okJSON(w, map[string]any{"started": true},
		"开始装了，别关面板。装完会自己弹出来告诉你后台账号密码")
}

// doWPDeploy 真正的安装流程，跑在后台协程里。
func doWPDeploy(id int, name, domain, user string, extDBID int) error {
	// 1) 拿库：本机就建一个，外部就连一下用现成的
	var rec *Database
	var err error
	if extDBID > 0 {
		var ext *Database
		storeMu.RLock()
		for i := range db.Dbs {
			if db.Dbs[i].ID == extDBID && db.Dbs[i].External {
				cp := db.Dbs[i]
				ext = &cp
				break
			}
		}
		storeMu.RUnlock()
		if ext == nil {
			return fmt.Errorf("选的外部数据库不见了，刷新页面重新选")
		}
		// 连一下再动手：装到一半才发现连不上，留下的是"半个站"，用户得自己收拾
		if err := pingExternalDB(*ext); err != nil {
			db.logOp(user, "装WordPress失败", name)
			return fmt.Errorf("外部数据库连不上：%s", err)
		}
		rec = ext
	} else {
		storeMu.RLock()
		prev := dbBySiteName(name)
		storeMu.RUnlock()
		if prev != nil {
			// 上次装到一半停了：库已经建好、文件没下来。接着用这个库，不再新建
			// 一条台账记录——不然同一个站会有两条库记录，删站时带走一条、留一条僵尸。
			rec = prev
		} else {
			rec, err = provisionDatabase(name)
			if err != nil {
				db.logOp(user, "装WordPress失败", name)
				return err
			}
		}
	}
	// 2) 打开 PHP 并重写 nginx 配置
	// 探测 PHP 版本要跑外部命令（最多几秒），先在锁外算好——持着全局写锁跑命令，
	// 这几秒里面板所有页面都得陪着转圈。
	needDetect := false
	storeMu.RLock()
	for i := range db.Sites {
		if db.Sites[i].ID == id && strings.TrimSpace(db.Sites[i].PHPVersion) == "" {
			needDetect = true
			break
		}
	}
	storeMu.RUnlock()
	detected := ""
	if needDetect {
		detected = firstRunningPHPVersion()
	}

	phpVer := ""
	storeMu.Lock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			db.Sites[i].PHPEnabled = 1
			if strings.TrimSpace(db.Sites[i].PHPVersion) == "" {
				db.Sites[i].PHPVersion = detected
			}
			phpVer = db.Sites[i].PHPVersion
			break
		}
	}
	db.save()
	storeMu.Unlock()
	if phpVer == "" {
		return fmt.Errorf("本机没有在跑的 PHP-FPM。先去「常用软件」装 PHP，或者启动 php-fpm 再来")
	}
	docRoot, port := "", 0
	wpPort := 80
	wpSock := ""
	storeMu.RLock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			docRoot, port = siteDocRoot(db.Sites[i]), db.Sites[i].Port
			wpPort = sitePortOf(db.Sites[i])
			// 这个站可能建的时候勾了独立运行环境，那就还得用它自己的 socket，
			// 不能因为装个 WordPress 就把它悄悄退回共享池
			wpSock = sitePHPSock(db.Sites[i])
			break
		}
	}
	storeMu.RUnlock()
	conf, cerr := renderNginxConf(name, domain, docRoot, port, 1, phpVer, forceHTTPSForSite(name), nginxOpts{PreferWWW: preferWWWForSite(name), Sock: wpSock})
	if cerr != nil {
		return cerr
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), name+".conf")
	_ = os.WriteFile(localConf, []byte(conf), 0o644)
	if err := publishNginx(name, localConf); err != nil {
		return err
	}
	// 3) 生成后台账号
	//    WordPress 要把自己的地址记进库里（--url），这个地址必须跟用户真正访问的一模一样。
	//    没域名时用 IP；端口不是 80 就必须带上——不带的话 WP 会把访客跳到 80 上，
	//    而 80 上很可能是别的站，用户看到别人的网站，只会以为"装错了"。
	//    邮箱用不带端口的主机名，`admin@1.2.3.4:8081` 不是合法邮箱。
	//    协议也得跟着站点走：这个站已经开了「只让 https」或者签上了证书，
	//    库里就得记 https 地址，记成 http 的话装完一打开就被甩回 http，后台连不上。
	siteAddr, mailHost := wpSiteAddr(domain, wpPort)
	siteURL := wpInstallTargetURL(id, siteAddr)
	wpAdmin := "sanyi"
	wpPass := randomPassword(18)
	opts := WordPressOptions{
		SiteName: name, SiteRoot: docRoot, SiteDomain: siteAddr, SiteURL: siteURL, DB: rec,
		Title:      name + " 的博客",
		AdminUser:  wpAdmin,
		AdminPass:  wpPass,
		AdminEmail: "admin@" + mailHost,
	}
	// 外部库要连 host:port；本机库留空，按原来的 127.0.0.1 走
	if rec.External {
		opts.DBHost = dbAddrOf(*rec)
	}
	if err := deployWordPress(opts); err != nil {
		db.logOp(user, "装WordPress失败", name)
		return err
	}
	// 4) 账号密码写进台账：请求可能早断了，密码只在响应里给一次太脆。
	//    列表接口不带这两个字段，要看密码得单独请求这个站。
	storeMu.Lock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			db.Sites[i].WPAdmin = wpAdmin
			db.Sites[i].WPPass = wpPass
			break
		}
	}
	db.save()
	storeMu.Unlock()
	// 外部库要标上归属：一个库只伺候一个站，列表里也得看得出它给谁用
	if rec.External {
		storeMu.Lock()
		for i := range db.Dbs {
			if db.Dbs[i].ID == rec.ID {
				db.Dbs[i].SiteName = name
				break
			}
		}
		db.save()
		storeMu.Unlock()
	}
	db.logOp(user, "装WordPress", name)
	return nil
}

// apiWordPressStatus 查装的进度，装完顺手把后台账号密码给出来。
func apiWordPressStatus(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	j := wpJobGet(id)
	var admin, pass string
	found := false
	// GET 走到这里时 storeGuard 已经持有全局读锁，这里再拿一次会出现
	// "持着读锁等读锁"（有写请求排队时直接卡死），所以直接读。
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			found = true
			admin, pass = db.Sites[i].WPAdmin, db.Sites[i].WPPass
			break
		}
	}
	if !found {
		failJSON(w, "站点不存在", 1)
		return
	}
	out := map[string]any{
		"running":   j.Running,
		"done":      j.Done,
		"error":     j.Err,
		"login_url": "/wp-admin",
	}
	if admin != "" {
		out["installed"] = true
		out["wp_admin"] = admin
		out["wp_password"] = pass
	}
	okJSON(w, out, "")
}

// siteOwnHomepage 判断站点根里有没有"用户自己的首页"，返回命中的文件名。
//
// 建站时面板会写一份占位 index.html（内容里明写"站点 X 已就绪"+"三亿控云"），
// 那份不算——它本来就是空的，装 WordPress 顶掉它天经地义。
// 除它之外的 index.html / index.htm / index.php 都算用户的网页：
// WordPress 铺进同一个目录，首页立刻换成 WordPress 的，原来的站再也打不开。
func siteOwnHomepage(root string) string {
	for _, n := range []string{"index.html", "index.htm", "index.php"} {
		p := filepath.Join(root, n)
		fi, err := os.Stat(p) // #nosec G703 -- 文件名写死（index.html/htm/php），root 是站点目录
		if err != nil || fi.IsDir() {
			continue
		}
		// 只读开头几 KB 判断，别把几十兆的首页整个读进内存
		head := ""
		if f, e := os.Open(p); e == nil { // #nosec G304,G703 -- 站点根目录下的固定文件名 index.html/htm/php
			b := make([]byte, 4096)
			k, _ := f.Read(b)
			f.Close()
			head = string(b[:k])
		}
		if n != "index.php" && strings.Contains(head, "三亿控云") && strings.Contains(head, "已就绪") {
			continue
		}
		return n
	}
	return ""
}

// wpSiteAddr 算 WordPress 库里该记成什么地址，返回「访问地址」和「邮箱用的主机名」。
//
// 带不带端口这件事很要命：WordPress 把 siteurl 记进库，之后每次打开都拿它跟当前访问地址比，
// 不一致就 301 跳过去。所以 8081 端口的站如果记成 http://IP，访客一律被甩到 80——
// 而那上面是别人的站，用户只会得出一个结论："WordPress 装错了"。
func wpSiteAddr(domain string, port int) (addr, mailHost string) {
	host := strings.TrimSpace(domain)
	if host == "" {
		if ip := publicIP(); ip != "" {
			host = ip
		} else {
			host = "127.0.0.1"
		}
	}
	// 用户自己在域名里写了端口的，照原样用，不再叠一层
	if strings.Contains(host, ":") {
		return host, host
	}
	if port > 0 && port != 80 && port != 443 {
		return host + ":" + itoa(port), host
	}
	return host, host
}

func defaultIndex(name, domain string) string {
	return "<!DOCTYPE html>\n<html lang=\"zh-CN\"><head><meta charset=\"UTF-8\">" +
		"<title>" + name + "</title><style>body{font-family:sans-serif;background:#f5f7fa;" +
		"display:flex;align-items:center;justify-content:center;height:100vh;margin:0;color:#333}" +
		".card{background:#fff;border-radius:12px;box-shadow:0 8px 30px rgba(0,0,0,.08);" +
		"padding:48px;text-align:center}h1{color:#16a085}</style></head><body>" +
		"<div class=\"card\"><h1>站点 " + name + " 已就绪</h1>" +
		"<p>该站点由 <b>三亿控云</b> 创建。</p></div></body></html>\n"
}

// siteHasWPConfig 这个站的根目录下有没有 WordPress 的配置文件。
// 判断"装没装过 WordPress"只认这个：台账里的库记录建得比文件早，装到一半
// 被打断时库在、文件不在，拿库记录当依据就会把用户锁在"已经装过"里。
func siteHasWPConfig(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(root, "wp-config.php"))
	return err == nil && !fi.IsDir()
}

// ===== 原 wp_site_addr_sync.go =====
var (
	// wpDbNameRe 匹配 define('DB_NAME', 'xxx')，单双引号都认。
	wpDbNameRe = regexp.MustCompile(`define\(\s*['"]DB_NAME['"]\s*,\s*['"]([^'"]*)['"]\s*\)`)
	// wpPrefixRe 匹配 $table_prefix = 'wp_';
	wpPrefixRe = regexp.MustCompile(`\$table_prefix\s*=\s*['"]([^'"]*)['"]\s*;`)
	// sqlIdentRe 库名、表前缀只允许这一套字符。它们会被拼进反引号标识符里，
	// 不校验就等于把 SQL 拼接权交给一个可能被改过的 wp-config.php。
	sqlIdentRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
)

// wpSiteConf 从 wp-config.php 里读出来的、跟站点地址有关的那几样。
type wpSiteConf struct {
	DBName string // 库名
	DBHost string // 库地址（localhost / 127.0.0.1 / 外部 IP）
	Prefix string // 表前缀，默认 wp_
	Path   string // 实际读到的那份 wp-config.php
}

// readWPSiteConf 找这个站的 wp-config.php 并读出库名、库地址、表前缀。
// 找不到就返回 false——不是每个站都是 WordPress，这不是错误。
func readWPSiteConf(s Site) (wpSiteConf, bool) {
	root := strings.TrimSpace(s.RootPath)
	if root == "" {
		return wpSiteConf{}, false
	}
	cands := []string{
		filepath.Join(siteDocRoot(s), "wp-config.php"),
		filepath.Join(root, "wp-config.php"),
		filepath.Join(root, "public", "wp-config.php"),
	}
	seen := map[string]bool{}
	for _, p := range cands {
		if seen[p] {
			continue
		}
		seen[p] = true
		raw, err := os.ReadFile(p) // #nosec G304 -- 路径由台账里的站点根目录拼出，文件名固定
		if err != nil {
			continue
		}
		txt := string(raw)
		m := wpDbNameRe.FindStringSubmatch(txt)
		if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
			continue
		}
		conf := wpSiteConf{DBName: strings.TrimSpace(m[1]), Prefix: "wp_", Path: p}
		if h := wpHostRe.FindStringSubmatch(txt); len(h) >= 2 {
			conf.DBHost = strings.TrimSpace(h[1])
		}
		if pm := wpPrefixRe.FindStringSubmatch(txt); len(pm) >= 2 && strings.TrimSpace(pm[1]) != "" {
			conf.Prefix = strings.TrimSpace(pm[1])
		}
		return conf, true
	}
	return wpSiteConf{}, false
}

// wpPrimaryHost 这个站对外的"主地址"主机名，带归一方向。
// 归一开着时，WordPress 必须记主地址那一版：记成另一个，访客每打开一页
// 都会先被 WordPress 301 到主地址，多一跳、还容易跟 nginx 的 301 打架。
func wpPrimaryHost(s Site) string {
	host := strings.ToLower(strings.TrimSpace(s.Domain))
	if host == "" {
		// 这里走带缓存的版本：本函数常被在「持着全局写锁」的路径里调用
		// （站点保存、一条龙收尾），要是现场去连外网查 IP，最多会把整个面板
		// 卡住十几秒。cachedPublicIP 十分钟才查一次，且用的不是 storeMu。
		if ip := cachedPublicIP(); ip != "" {
			return ip
		}
		return "127.0.0.1"
	}
	switch s.PreferWWW {
	case 1: // www 当主
		if !strings.HasPrefix(host, "www.") {
			host = "www." + host
		}
	case 2: // 裸域当主
		host = strings.TrimPrefix(host, "www.")
	}
	return host
}

// wpTargetURL 算这个站现在该在 WordPress 库里记成什么地址。
// hasCert 由调用方在锁内算好传进来（本函数保持纯计算，方便测）。
func wpTargetURL(s Site, hasCert bool) string {
	host := wpPrimaryHost(s)
	scheme := "http"
	if s.ForceHTTPS == 1 || hasCert {
		scheme = "https"
	}
	p := sitePortOf(s)
	if p != 80 && p != 443 {
		return scheme + "://" + host + ":" + itoa(p)
	}
	return scheme + "://" + host
}

// wpInstallTargetURL 给「装 WordPress」算该写进库里的地址，口径跟 wpTargetURL 一样：
// 开了「只让 https」或者这个站已经签上证书，就记 https。
// 跟 wpTargetURL 的区别只有两点：自己取锁（装 WordPress 那条链路此刻不持锁），
// 以及按站点 ID 现取快照。addr 是调用方算好的「主机[:端口]」，这里只补协议头。
func wpInstallTargetURL(id int, addr string) string {
	scheme := "http"
	storeMu.Lock()
	if db != nil {
		for i := range db.Sites {
			if db.Sites[i].ID == id {
				if db.Sites[i].ForceHTTPS == 1 || siteHasCert(db.Sites[i]) {
					scheme = "https"
				}
				break
			}
		}
	}
	storeMu.Unlock()
	return scheme + "://" + addr
}

// wpOptionValue 读 wp_options 里某一项。option 只来自本文件里的常量。
func wpOptionValue(dbName, prefix, option string) (string, error) {
	q := "SELECT option_value FROM `" + dbName + "`.`" + prefix + "options`" +
		" WHERE option_name='" + option + "' LIMIT 1"
	rows, err := dbQueryCLI(q, 15*time.Second)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "", nil
	}
	return strings.TrimSpace(rows[0][0]), nil
}

// wpSetSiteAddr 把 siteurl 和 home 一起改成 want。
// 两条必须同一句里改：分两句改，中间出错就变成"一个地址、两个值"，
// WordPress 会陷入自己跟自己的重定向。
func wpSetSiteAddr(dbName, prefix, want string) error {
	esc := strings.ReplaceAll(want, "'", "''")
	q := "UPDATE `" + dbName + "`.`" + prefix + "options`" +
		" SET option_value='" + esc + "' WHERE option_name IN ('siteurl','home')"
	rows, err := dbQueryCLI(q, 20*time.Second)
	_ = rows
	if err != nil {
		return err
	}
	return nil
}

// syncWordPressSiteAddr 把站点当前该有的地址写进 WordPress 的 siteurl / home。
//
// 返回 (改了没有, 给用户的话)。第二项为空表示"没什么要说的"——
// 站不是 WordPress、地址本来就对、站停着，都属于这种情况。
// 第二项非空而第一项为 false，表示"该改但没改成"，调用方要把这句话显示给用户。
func syncWordPressSiteAddr(s Site, hasCert bool) (bool, string) {
	if s.Status != 1 {
		return false, ""
	}
	conf, ok := readWPSiteConf(s)
	if !ok {
		return false, ""
	}
	if !isLocalDBHost(conf.DBHost) {
		// 人家的库一根手指都不碰。这句提示要给出确切的目标地址，
		// 用户照着填就行，别只说"去改一下"。
		return false, "WordPress 的库在别的机器上（" + conf.DBHost + "），面板不碰人家的库。" +
			"去 WordPress 后台「设置 → 常规」，把「WordPress 地址」和「站点地址」都改成 " + wpTargetURL(s, hasCert)
	}
	if !sqlIdentRe.MatchString(conf.DBName) || !sqlIdentRe.MatchString(conf.Prefix) {
		return false, "WordPress 配置里的库名或表前缀读着不对，面板没敢动它。去后台「设置 → 常规」核对一下"
	}
	want := wpTargetURL(s, hasCert)
	cur, err := wpOptionValue(conf.DBName, conf.Prefix, "siteurl")
	if err != nil {
		return false, "没读到 WordPress 里记的地址（" + err.Error() + "）。去后台「设置 → 常规」核对一下"
	}
	cur = strings.TrimRight(strings.TrimSpace(cur), "/")
	if strings.TrimRight(want, "/") == cur {
		// 地址本来就对，连 home 都不用查：两条永远是同步改的
		return false, ""
	}
	if err := wpSetSiteAddr(conf.DBName, conf.Prefix, want); err != nil {
		return false, "WordPress 里记的地址没改成（" + err.Error() + "）。去后台「设置 → 常规」手动改成 " + want
	}
	old := cur
	if old == "" {
		old = "（空）"
	}
	return true, "WordPress 里记的站点地址已经从 " + old + " 改成 " + want + "，打开网站不会再跳回旧地址"
}

// siteHasCert 锁内判断这个站对外主地址有没有能用的证书。
// 调用方必须已经持有 storeMu。
func siteHasCert(s Site) bool {
	host := wpPrimaryHost(s)
	// 归一开着时主地址是 www，但证书通常签的是裸域那张（覆盖两个名字），
	// 两边都查一遍，任一能覆盖就算有。
	if cp, kp := siteCertFor(host); cp != "" && kp != "" {
		return true
	}
	if d := strings.TrimSpace(s.Domain); d != "" && d != host {
		if cp, kp := siteCertFor(d); cp != "" && kp != "" {
			return true
		}
	}
	return false
}

// syncWordPressForSiteLocked 调用方已经持有 storeMu 时用这个（比如 PUT 站点：
// storeGuard 已经按请求方法给整段加了全局写锁）。
//
// 为什么必须分成两份：storeMu 是不可重入的普通互斥锁，handler 里再调
// syncWordPressForSite 就等于同一把锁重入——当场自锁，这个请求一直不返回，
// 全站所有请求跟着排队，只能重启面板才能救。踩过。
func syncWordPressForSiteLocked(s Site) (bool, string) {
	return syncWordPressSiteAddr(s, siteHasCert(s))
}

// syncWordPressForSite 给一个站点做同步（自己取锁，不要求调用方持锁）。
func syncWordPressForSite(s Site) (bool, string) {
	storeMu.Lock()
	hasCert := siteHasCert(s)
	storeMu.Unlock()
	return syncWordPressSiteAddr(s, hasCert)
}

// syncWordPressForDomain 证书装好之后，把这个域名下面所有站点的 WordPress 地址对一遍。
// 返回给用户看的一句话（都成功就是空串，失败了带原因）。
func syncWordPressForDomain(domain string) string {
	if db == nil {
		return ""
	}
	storeMu.Lock()
	var snaps []Site
	d := strings.ToLower(strings.TrimSpace(domain))
	for i := range db.Sites {
		s := db.Sites[i]
		host := strings.ToLower(strings.TrimSpace(s.Domain))
		if host == "" {
			continue
		}
		// 站点绑的名字跟证书覆盖的名字对得上，才归它管
		if host == d || host == "www."+d || "www."+host == d {
			snaps = append(snaps, s)
		}
	}
	storeMu.Unlock()
	var notes []string
	for _, s := range snaps {
		// 成功的不打扰用户（他可以自己去后台看，地址对就行）；
		// 只有"该改没改成"才需要说话，那句话里带着手改的具体地址。
		if changed, note := syncWordPressForSite(s); !changed && note != "" {
			notes = append(notes, "网站「"+s.Name+"」："+note)
		}
	}
	return strings.Join(notes, "；")
}

// wpAddrSyncNote 站点保存时的统一入口：只在"地址相关字段变了"时调用。
// 调用前提：handler 已经持有全局写锁（storeGuard 给 PUT 加的），所以这里
// 只能走 syncWordPressForSiteLocked，绝不能再走自己取锁的版本。
func wpAddrSyncNote(s Site, addrChanged bool) string {
	if !addrChanged {
		return ""
	}
	_, note := syncWordPressForSiteLocked(s)
	return note
}
