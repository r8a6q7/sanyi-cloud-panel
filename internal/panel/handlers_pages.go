// 页面处理器
package panel

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	failMu   sync.Mutex
	failures = map[string]struct {
		count int
		ts    int64
	}{}
)

// failKey 用 IP + 账号做键：避免攻击者换 IP 刷同一账号，也避免
// 别人故意输错密码把管理员账号锁死（拒绝服务）。
func failKey(ip, username string) string { return ip + "|" + username }

// pruneFailures 清掉过期记录并限制总量，防止未登录请求把 map 撑爆。
func pruneFailures(nowTs int64) {
	if len(failures) < 3000 {
		return
	}
	for k, v := range failures {
		if nowTs-v.ts > int64(LoginLockSeconds)*2 {
			delete(failures, k)
		}
	}
	if len(failures) > 10000 {
		failures = map[string]struct {
			count int
			ts    int64
		}{}
	}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	// 只有请求确实来自本机（或内网反代）时才采信 X-Forwarded-For。
	// 否则任何人都能随手伪造 XFF 换着 IP 刷密码，登录失败锁定就形同虚设。
	if isTrustedProxy(host) {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			parts := strings.Split(fwd, ",")
			// 反代会把真实客户端 IP 追加在末尾，取最后一个才可信
			if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
				return ip
			}
		}
	}
	return host
}

func isTrustedProxy(host string) bool {
	ip := net.ParseIP(host)
	// 只信任本机回环：我们推荐的 Nginx 反代就装在同一台机器上（127.0.0.1）。
	// 若信任内网地址，同网段的任何人都能伪造 XFF 绕过登录锁定。
	return ip != nil && ip.IsLoopback()
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		// 未知路径命中兜底：未登录先登录，已登录显示 404
		if readSession(r) == nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		handle404(w, r)
		return
	}
	if readSession(r) != nil {
		http.Redirect(w, r, "/dashboard", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/login", http.StatusFound)
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	if readSession(r) != nil {
		http.Redirect(w, r, "/dashboard", http.StatusFound)
		return
	}
	renderPage(w, "login", PageData{})
}

// 登录为什么要自己拿锁、不等 storeGuard 那把全局写锁：
//
// 验密码是 bcrypt，一次几十到几百毫秒，而 storeGuard 给 POST 请求整段持有
// 全局写锁。也就是说**只要有一个人在登录，全站所有页面都得排队等它算完**。
// 实测 6 个人同时登录，打开任何一个页面从 1ms 变成 230ms 左右；
// 登录页还是最容易被人反复点的页面（密码输错、刷脚本试探密码）。
//
// 所以 POST /login 在 storeGuard 里整段豁免，改成三段：
//
//	① 读锁里只抄四个字段（几十微秒）；② 锁外验密码、锁外算新哈希；
//	③ 写锁里重新找一遍这个账号，密码没被人改过才发会话。
//
// 第 ③ 步必须重新核对：中间这段时间账号可能被删了、密码可能被改过，
// 拿旧密码验过的结果不能直接用来发会话。
func handleLoginPost(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	ip := clientIP(r)

	// 用户名限长：不限的话，攻击者每次换一个超长用户名，就能把
	// 失败计数表（failures map）灌成内存炸弹，也绕过按账号的锁定。
	if len(username) > 64 {
		renderLoginError(w, "", "用户名太长了（最多 64 个字符）")
		return
	}

	failMu.Lock()
	nowTs := time.Now().Unix()
	pruneFailures(nowTs)
	key := failKey(ip, username)
	f := failures[key]
	if nowTs-f.ts < int64(LoginLockSeconds) && f.count >= LoginFailLimit {
		remain := int(LoginLockSeconds) - int(nowTs-f.ts)
		failMu.Unlock()
		db.logLogin(username, ip, "blocked", "账号被锁定")
		renderLoginError(w, username, "登录失败次数过多，账号已临时锁定 "+itoa(remain)+" 秒")
		return
	}
	failMu.Unlock()

	// ① 读锁：只抄字段，不在这里做任何耗时的事
	storeMu.RLock()
	var uid int
	var pwd string
	var status int
	var legacy bool
	if u := db.findUser(username); u != nil {
		uid, pwd, status = u.ID, u.Password, u.Status
		legacy = isLegacyHash(pwd)
	}
	storeMu.RUnlock()

	// ② 锁外：慢活都在这儿。这时面板上别人刷页面完全不受影响。
	passOK := uid != 0 && status == 1 && checkPassword(pwd, password)
	var newHash string
	if passOK {
		// 老账号第一次用新版本登录：趁密码还在手上，静默升级成 bcrypt。
		// 算哈希也要在锁外，它跟验密码一样贵。
		if legacy {
			newHash = hashPassword(password)
		}
	}

	if passOK {
		// ③ 写锁：核对期间没人动过这个账号，才落账号状态、记日志、发会话
		storeMu.Lock()
		cur := db.userByID(uid)
		if cur == nil || cur.Password != pwd {
			storeMu.Unlock()
			renderLoginError(w, username, "这个账号刚刚被改过，请再登一次")
			return
		}
		if newHash != "" {
			cur.Password = newHash
			db.save()
		}
		landing := "/dashboard"
		if cur.Role == RoleClient {
			landing = "/client/sites"
		}
		// 第一回登录的人先把开工前那四句话看完。
		if strings.TrimSpace(cur.AgreedAt) == "" {
			landing = "/agree"
		}
		db.logLogin(username, ip, "success", "登录成功")
		issueSession(w, r, cur.ID, cur.Username, cur.Role)
		storeMu.Unlock()

		failMu.Lock()
		delete(failures, key)
		failMu.Unlock()
		http.Redirect(w, r, landing, http.StatusFound)
		return
	}

	failMu.Lock()
	curFail := failures[key]
	curFail.count++
	curFail.ts = time.Now().Unix()
	failures[key] = curFail
	failMu.Unlock()
	db.logLogin(username, ip, "failed", "用户名或密码错误")
	renderLoginError(w, username, "用户名或密码错误（第 "+itoa(curFail.count)+" 次失败）")
}

// renderLoginError 会渲染整页（读设置里的面板名、公司名等），
// 而登录这条路已经不在 storeGuard 的锁里了，所以渲染必须自己拿读锁。
// 只在登录处理函数里调用，不会有"已经在锁里又拿一遍"的死锁风险。
func renderLoginError(w http.ResponseWriter, username, msg string) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	renderPage(w, "login", PageData{
		Settings: map[string]any{"error": msg, "username": username},
	})
}

func handleLogout(w http.ResponseWriter, r *http.Request) {
	// 只清浏览器 Cookie 不算真登出：那份 Cookie 在别的设备、浏览器历史、
	// 抓包里还留着，12 小时内照样能满权限进来。所以这里必须把服务端令牌换掉。
	// 代价是这个账号在其它设备上的登录会一起失效——安全和方便之间选安全。
	if s := readSession(r); s != nil {
		if u := db.userByID(s.UID); u != nil {
			u.SessToken = randomToken()
			db.save()
		}
	}
	clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusFound)
}

func pageBase(r *http.Request, active string) PageData {
	s := sessionOf(r)
	username := "admin"
	avatar := "A"
	if s != nil {
		username = s.Username
		if username != "" {
			avatar = strings.ToUpper(username[:1])
		}
	}
	isAdmin := false
	roleName := "站点管理员"
	if u := currentUser(r); u != nil && u.Role == RoleAdmin {
		isAdmin = true
		roleName = "管理员"
	}
	isClient := false
	if u := currentUser(r); u != nil && u.Role == RoleClient {
		isClient = true
	}
	return PageData{Active: active, CurrentUsername: username, Avatar: avatar,
		IsAdmin: isAdmin, IsClient: isClient, RoleName: roleName,
		DefaultPassInUse: db.getSetting("default_password_in_use") != "0",
		SiteCount:        len(visibleSites(r)),
		CertCount:        len(visibleCerts(r)),
	}
}

func handleDashboard(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "dashboard")
	pd.Todos, pd.TodoHidden = buildTodos(r)
	renderPage(w, "dashboard", pd)
}

func handleCustomers(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "customers", pageBase(r, "customers"))
}

func handleClientSites(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "client_sites", pageBase(r, "client_sites"))
}

func handleClientRenewals(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "client_renewals", pageBase(r, "client_renewals"))
}

// 已迁入真实模板的页面
func handleSites(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "sites")
	// 拷一份再改：管理员那条路 visibleSites 直接把 db.Sites 递出来，
	// 下面会往字段上写（Isolated 就是台账里的字段），不拷就是"打开一次网站页、
	// 台账被顺手改一遍"。页面只该看，不该写台账。
	pd.Sites = append([]Site(nil), visibleSites(r)...)
	// 每个站都算一个能直接点开的地址：没域名的用 IP + 端口，小白不用自己拼
	for i := range pd.Sites {
		pd.Sites[i].AccessURL = accessURLFor(r, pd.Sites[i].Domain, pd.Sites[i].Port)
		// 中文域名在台账里存的是 xn--，页面上要给回中文
		pd.Sites[i].DomainCN = domainDisplay(pd.Sites[i].Domain)
		// 台账说独立、池其实不在（搬过机器、恢复过备份、池被手工删过）：
		// 这个站现在跑的是共享池，页面上再写"独立运行"就是在撒谎。
		if pd.Sites[i].Isolated == 1 && !siteIsolatedLive(pd.Sites[i]) {
			pd.Sites[i].Isolated = 0
		}
		// 列表上直接说清"这一站有没有小锁、锁到哪天"，不用点进证书页一处处对
		pd.Sites[i].CertState, pd.Sites[i].CertText = siteCertState(&pd.Sites[i])
		pd.Sites[i].AdvText = siteAdvSummary(pd.Sites[i].Adv)
		// 台账有、目录没了：页面上要看得见，不然用户点「网站文件」只会撞报错
		pd.Sites[i].DirMissing = siteDirMissing(pd.Sites[i])
	}
	// 数据库台账里有库账号和密码，站点管理员不需要，一点都别往下发
	if pd.IsAdmin {
		// 模板只用名字/账号/地址，不用密码；抹掉再给，免得以后谁加一行就漏
		pd.Databases = redactDatabases(db.Dbs)
	}
	renderPage(w, "sites", pd)
}

func handleDatabases(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "databases")
	pd.Databases = redactDatabases(db.Dbs)
	// MariaDB 可用就拉真实状态，没装/没起就给空 map，页面照常显示
	pd.RealDbs = map[string]bool{}
	pd.DbSizes = map[string]string{}
	if mariadbReady() {
		if names, err := realDatabaseNames(); err == nil {
			pd.RealDbs = names
		}
		for _, d := range db.Dbs {
			if d.External {
				continue
			}
			if s := realDatabaseSize(d.Name); s != "" {
				pd.DbSizes[d.Name] = s
			}
		}
	}
	renderPage(w, "databases", pd)
}

// 文件管理：前端渲染，后端只出壳页
func handleFiles(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "files", pageBase(r, "files"))
}

// 回收站：前端渲染，后端只出壳页
func handleTrash(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "trash", pageBase(r, "trash"))
}

// 备份与诊断：前端渲染，后端只出壳页
func handleBackup(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "backup", pageBase(r, "backup"))
}

func handleMigrate(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "migrate", pageBase(r, "migrate"))
}

func handleCron(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "cron")
	pd.Jobs = db.Crons
	renderPage(w, "cron", pd)
}

func handleFirewall(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "firewall")
	// 复制一份再改：切片直接赋值是共享底层数组，改了会把库里的数据也带歪
	pd.Rules = append([]FirewallRule(nil), db.Rules...)
	curBoot := bootID()
	for i := range pd.Rules {
		pd.Rules[i].Stale = fwStale(pd.Rules[i], curBoot)
	}
	allow := 0
	for _, rl := range db.Rules {
		if rl.Action == "allow" {
			allow++
		}
	}
	pd.AllowCount = allow
	be := detectFirewall()
	pd.FwAvailable = be.Active
	pd.FwKind = be.Kind
	pd.FwNote = be.Note
	pd.FwMsg = map[string]string{
		fwKindFirewalld: "firewalld 正在运行",
		fwKindUFW:       "ufw 正在运行",
		fwKindIptables:  "直接写 iptables",
	}[be.Kind]
	if pd.FwMsg == "" {
		pd.FwMsg = "没有可用后端"
	}
	applied, stale := 0, 0
	for _, rl := range pd.Rules {
		if rl.Applied != 1 {
			continue
		}
		if rl.Stale {
			stale++
			continue
		}
		applied++
	}
	pd.FwApplied = applied
	pd.FwStale = stale
	pd.FwPanelPort = Port
	// 开机补回那一格：只有直写 iptables 的机器用得上；systemd 不在（容器里）就照实说
	ps := fwPersistState()
	pd.FwPersistOn = ps["enabled"] == true
	pd.FwPersistCan = ps["can"] == true
	pd.FwPersistNote = strVal(ps, "note")
	renderPage(w, "firewall", pd)
}

func handleSSL(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "ssl")
	// 同上：这里下面会把 Domains 换成中文显示值，不拷就会写进台账，
	// 之后签发配置、按证书改台账都拿中文域名去对，全都对不上。
	pd.Certs = append([]SSLCert(nil), visibleCerts(r)...)
	// 中文域名的证书在台账里是 xn-- 形态，列表上给回中文
	for i := range pd.Certs {
		pd.Certs[i].DomainCN = domainDisplay(pd.Certs[i].Domain)
		// 一张证书带好几个名字时，次要名字多半是 www. 开头（ASCII），
		// 也翻成中文再给页面看；改的是页面副本，不影响台账里的原值。
		if len(pd.Certs[i].Domains) > 0 {
			shown := make([]string, len(pd.Certs[i].Domains))
			for j, d := range pd.Certs[i].Domains {
				shown[j] = domainDisplay(d)
			}
			pd.Certs[i].Domains = shown
		}
		// 台账上写的名字，跟证书文件里真正覆盖的名字，可能不是一回事
		// （老记录：申请名单带 www、证书只签下主域名）。页面按证书文件说，
		// 别替一张签不下 www 的证书打包票；台账那份差值放在提示里点名。
		// 台账还记着这张证、证书文件却没了：照"有效"显示就是在骗人，
		// 这个站现在打不开 HTTPS（nginx 找不到证书文件，配置验不过）。
		pd.Certs[i].FileGone = !certFilesOnDisk(pd.Certs[i])
		if note, actual := certCoverMismatch(pd.Certs[i]); note != "" {
			pd.Certs[i].CoverNote = note
			if len(actual) > 0 {
				shown := make([]string, len(actual))
				for j, d := range actual {
					shown[j] = domainDisplay(d)
				}
				pd.Certs[i].Domains = shown
			}
		}
	}
	valid, expired, gone := 0, 0, 0
	for _, c := range pd.Certs {
		if c.FileGone {
			// 文件不在的单算一类：状态字段可能还写着 valid，
			// 但它现在一张都用不上，混进"有效"里就是虚报。
			gone++
			continue
		}
		switch c.Status {
		case "valid":
			valid++
		case "expired":
			expired++
		}
	}
	pd.ValidCount = valid
	pd.ExpiredCount = expired
	pd.GoneCount = gone
	renderPage(w, "ssl", pd)
}

func handleDocker(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "docker")
	pd.DockerInstalled = dockerInstalled()
	pd.DockerOK, pd.DockerMsg = dockerDaemonOK()
	pd.Containers = []map[string]any{}
	pd.Images = []map[string]any{}
	pd.RunningCount = 0
	if pd.DockerOK {
		pd.Containers = dockerListContainers()
		pd.Images = dockerListImages()
		for _, c := range pd.Containers {
			if c["running"] == true {
				pd.RunningCount++
			}
		}
	}
	renderPage(w, "docker", pd)
}

func handleApps(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "apps")
	pd.Components = marketComponents()
	renderPage(w, "apps", pd)
}

// handlePHP 只负责把壳和菜单高亮给出去；页面上的数字全由 /api/php/settings 现场读，
// 免得页面显示的和服务器的对不上（这个页面最怕"看着是 64M、其实是 2M"）。
func handlePHP(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "php")
	renderPage(w, "php", pd)
}

func handleSettings(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "settings")
	// 设置页分四块：账号和安全、出事通知我、更新和维护、给 AI 和程序开门。
	// 认不出的一律回第一块，别让人对着空白页发愣。
	switch r.URL.Query().Get("tab") {
	case "notice", "update", "api":
		pd.SettingsTab = r.URL.Query().Get("tab")
	default:
		pd.SettingsTab = "sec"
	}
	if !pd.IsAdmin {
		pd.SettingsTab = "sec"
	}
	pd.PanelName = db.getSetting("panel_name")
	if pd.PanelName == "" {
		pd.PanelName = PanelName
	}
	renderPage(w, "settings", pd)
}

func handle404(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(404)
	renderPage(w, "404", PageData{})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
