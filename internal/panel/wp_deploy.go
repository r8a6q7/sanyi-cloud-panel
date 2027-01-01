package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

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
