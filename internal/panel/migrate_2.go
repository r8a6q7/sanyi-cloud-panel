package panel

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ===== 原 migrate_scan.go =====
// adoptItem 扫描出来的一条"可以接管"的东西。站点和库共用这个结构，
// 前端渲染一张表就够了。
type adoptItem struct {
	Kind     string `json:"kind"` // site / db
	Name     string `json:"name"`
	Domain   string `json:"domain"`
	Root     string `json:"root"`
	Port     int    `json:"port"`
	Size     int64  `json:"size"`
	SizeText string `json:"size_text"`
	PHP      bool   `json:"php"`
	PHPVer   string `json:"php_ver"`
	PHPNote  string `json:"php_note"` // PHP 版本对不上时的说明
	WP       bool   `json:"wp"`
	DBName   string `json:"db_name"`
	DBUser   string `json:"db_user"`
	DBPass   string `json:"db_pass"`
	ConfFrom string `json:"conf_from"` // 配置是从哪个文件读来的，排查用
	HasConf  bool   `json:"has_conf"`
	Rewrite  bool   `json:"rewrite"` // 有没有原伪静态规则
	// Can 为 false 时不能接管，Reason 说清楚为什么。能接管时 Reason 也可能是提醒。
	Can    bool   `json:"can"`
	Reason string `json:"reason"`
}

// scanAdoptSites 扫 /www/wwwroot 里还没登记进台账的目录。
//
// 只读，一个文件都不改。扫得快一点也有讲究：网站目录动辄几万个文件，
// 算大小要遍历，所以大小算失败就当 0 显示个"约"，不能让一个算不准的目录卡住整页。
func scanAdoptSites(known map[string]bool) []adoptItem {
	items := []adoptItem{}
	panelAlive := btProcessRunning()
	ents, err := os.ReadDir(NginxWebRoot)
	if err != nil {
		return items
	}

	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		name := e.Name()
		// 台账里有的不列；名字不合法的直接跳过（拼路径会出事）
		if known[name] || !safeToken(name) {
			continue
		}
		root := filepath.Join(NginxWebRoot, name)
		it := adoptItem{Kind: "site", Name: name, Root: root, Port: 80, Can: true}
		var docRoot string

		it.Domain, it.PHPVer, docRoot, it.HasConf, it.ConfFrom = readBtVhost(name)
		if it.Domain == "" {
			// 没有配置就按目录名当域名。旧面板的目录名本来就是域名。
			if looksLikeDomain(name) {
				it.Domain = name
			} else {
				it.Domain = name
				it.Can = false
				it.Reason = "目录名「" + name + "」不像域名，也没找到它的 nginx 配置。先确认这个站的域名是什么再接管"
			}
		}

		// 是不是 WordPress：看 wp-config.php。是的话顺手把库信息读出来，
		// 后面接管数据库就靠它——用户根本不知道自己的库密码，也不该让他去翻。
		cfg := filepath.Join(root, "wp-config.php")
		if raw, rerr := os.ReadFile(cfg); rerr == nil { // #nosec G304 -- 路径由 /www/wwwroot + 已校验目录名拼成
			it.WP = true
			it.DBName, it.DBUser, it.DBPass = parseWpConfig(raw)
		}

		it.PHP, it.PHPVer, it.PHPNote = resolvePHP(name, root)

		// 框架站（Laravel/ThinkPHP）的根在 public 这类子目录里，页面要照着说，
		// 不然用户看不出"为什么接管后跟原来一样"。
		if docRoot != "" && doctRootInside(root, docRoot) {
			it.Root = filepath.Clean(docRoot)
			if it.Root != filepath.Join(NginxWebRoot, name) {
				it.Reason = "网站根目录是 " + strings.TrimPrefix(it.Root, NginxWebRoot+"/") + "，会照原样接管"
			}
		}

		it.Rewrite = hasBtRewrite(name)
		if it.Can && it.PHP && it.PHPVer == "" {
			it.Can = false
			it.Reason = it.PHPNote
		}
		if it.Can && panelAlive {
			it.Can = false
			it.Reason = "旧面板还在跑，先执行 /etc/init.d/bt stop 把它停掉，再接管"
		}

		it.Size = dirSize(root)
		it.SizeText = humanSize(it.Size)
		items = append(items, it)
	}

	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items
}

// readBtVhost 从几个可能的位置把站点的域名和 PHP 版本读出来。
// 顺序：旧面板的 vhost → 面板自己的 conf。都读不到就返回空，由调用方兜底。
func readBtVhost(name string) (domain, phpVer, docRoot string, has bool, from string) {
	cands := []string{
		filepath.Join(btVhostDir, name+".conf"),
		filepath.Join(systemNginxConfDir, systemNginxPrefix+name+".conf"),
		filepath.Join(systemNginxConfDir, name+".conf"),
	}
	for _, p := range cands {
		raw, err := os.ReadFile(p) // #nosec G304 -- 候选路径都是固定目录 + 已校验站点名
		if err != nil {
			continue
		}
		if m := btServerNameRe.FindSubmatch(raw); m != nil {
			// server_name 可能是 "a.com www.a.com"，取第一个不带 www 的当主域名。
			// `_`、localhost、带 * 的通配符都不是真域名：前两个是占位写法，
			// 通配符写进我们生成的配置里会变成非法 server_name。
			names := strings.Fields(trimQuotes(string(m[1])))
			for _, f := range names {
				if btNameUnusable(f) || strings.HasPrefix(f, "www.") {
					continue
				}
				domain = f
				break
			}
			if domain == "" {
				for _, f := range names {
					if btNameUnusable(f) {
						continue
					}
					domain = f
					break
				}
			}
		}
		phpVer = btPHPVersionOf(raw)
		if m := btRootRe.FindSubmatch(raw); m != nil {
			docRoot = trimQuotes(strings.TrimSpace(string(m[1])))
		}
		return domain, phpVer, docRoot, true, p
	}
	return "", "", "", false, ""
}

// dropJustCreatedDB 擦掉一个"刚建、但数据没灌进去"的库。
//
// 只在这个函数刚建出来的库上调用：库名和账号取自台账里那一条记录，
// 不是用户输入的字符串，不会误伤别人的库。
func dropJustCreatedDB(rec Database) {
	stmts := []string{
		fmt.Sprintf("DROP DATABASE IF EXISTS `%s`;", rec.Name),
		fmt.Sprintf("DROP USER IF EXISTS '%s'@'localhost';", rec.Account),
		"FLUSH PRIVILEGES;",
	}
	for _, q := range stmts {
		_, code, err := runRootStdinText("mariadb", nil, q, acmeOtherTimeout)
		if err != nil || code != 0 {
			log.Printf("[搬迁] 撤回空库 %s 时没成功，需要手工清一下", rec.Name)
		}
	}
	for i := range db.Dbs {
		if db.Dbs[i].ID == rec.ID {
			db.Dbs = append(db.Dbs[:i], db.Dbs[i+1:]...)
			break
		}
	}
	db.save()
}

// doctRootInside 这个 root 是否落在站点目录里面（含站点目录本身）。
//
// 不能直接采信配置里写的路径：配置可能是被人改过、或者从别的机器拷过来的，
// 里面写着 root /etc 也照抄，就等于把系统目录挂到公网上了。
func doctRootInside(siteDir, docRoot string) bool {
	sd, err1 := filepath.Abs(siteDir)
	dr, err2 := filepath.Abs(docRoot)
	if err1 != nil || err2 != nil {
		return false
	}
	sd, dr = filepath.Clean(sd), filepath.Clean(dr)
	return dr == sd || strings.HasPrefix(dr, sd+string(filepath.Separator))
}

// pickImportDocRoot 导入的包该把哪个目录当网站根。
//
// 旧面板导出的站直接就是站点目录；但 Laravel / ThinkPHP 导出的是整个工程，
// 真正的入口在 public/index.php。按旧面板的习惯猜一下：根上有 index.php 就用根，
// 只有 public/ 里有入口就用 public。猜错也只是首页 404，文件一个没动。
func pickImportDocRoot(root string) string {
	if fileExists(filepath.Join(root, "index.php")) || fileExists(filepath.Join(root, "index.html")) {
		return root
	}
	pub := filepath.Join(root, "public")
	if fileExists(filepath.Join(pub, "index.php")) {
		return pub
	}
	return root
}

// scanAdoptDBs 扫真实存在、台账里没有的库。
//
// siteItems 是刚扫出来的站点，用来反查"这个库是哪个站在用、账号密码是什么"。
// 没有站点认领的库也列出来，但标明不知道密码——这种库多半是用户早就忘了的，
// 接管前要让他自己确认。
func scanAdoptDBs(known map[string]bool) ([]adoptItem, error) {
	real, err := realDatabaseNames()
	if err != nil {
		return nil, err
	}
	creds := collectDBPasswords()

	items := []adoptItem{}
	for n := range real {
		if known[n] || systemDBNames[n] || !validDbIdent(n) {
			continue
		}
		it := adoptItem{Kind: "db", Name: n, Can: true}
		if s, ok := creds[n]; ok {
			it.DBUser = s.DBUser
			it.DBPass = s.DBPass
			it.Root = s.Name // 借用这个字段告诉前端：这个库属于哪个站
			it.PHP = true    // 有站认领
		} else {
			it.Reason = "没找到用它的站，不知道账号密码。可以先接管，之后自己去站点配置文件里找密码填上"
		}
		if mb := realDatabaseSize(n); mb != "" {
			it.SizeText = mb + " MB"
			if f, perr := strconv.ParseFloat(mb, 64); perr == nil {
				it.Size = int64(f * 1024 * 1024)
			}
		}
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

// collectDBPasswords 把所有网站目录的 wp-config 读一遍，建"库名 → 账号密码"索引。
//
// 这里刻意不排除已经登记过的站：先接管站、再接管它的库是最正常的顺序，
// 要是只扫没登记的，站一接管，它的库就永远认不出密码了。
func collectDBPasswords() map[string]adoptItem {
	out := map[string]adoptItem{}
	ents, err := os.ReadDir(NginxWebRoot)
	if err != nil {
		return out
	}
	for _, e := range ents {
		if !e.IsDir() || !safeToken(e.Name()) {
			continue
		}
		root := filepath.Join(NginxWebRoot, e.Name())
		raw, err := os.ReadFile(filepath.Join(root, "wp-config.php")) // #nosec G304
		if err != nil {
			continue
		}
		n, u, p := parseWpConfig(raw)
		if n == "" || !validDbIdent(n) {
			continue
		}
		out[n] = adoptItem{Name: e.Name(), DBName: n, DBUser: u, DBPass: p, WP: true, Root: root}
	}
	return out
}

// knownSites 台账里现有站名的快照。
//
// 扫描是在锁外面跑的（要遍历几万个文件），所以不能直接读 db.Sites——
// 那会跟建站请求抢内存。这里只在读锁里拷一份名字出来，微秒级就放锁。
func knownSites() map[string]bool {
	storeMu.RLock()
	defer storeMu.RUnlock()
	m := map[string]bool{}
	for _, s := range db.Sites {
		m[s.Name] = true
		if s.RootPath != "" {
			m[filepath.Base(s.RootPath)] = true
		}
	}
	return m
}

func knownDBNames() map[string]bool {
	storeMu.RLock()
	defer storeMu.RUnlock()
	m := map[string]bool{}
	for _, d := range db.Dbs {
		// 外部库同名不算"本机已纳管"：那台机器上的库，跟眼前这台机器没关系
		if d.External {
			continue
		}
		m[d.Name] = true
	}
	return m
}

// apiMigrateScan 页面打开时调一次：现场什么样、能接管什么。
func apiMigrateScan(w http.ResponseWriter, r *http.Request) {
	env := probeBtEnv()
	// 先把名字拷出来，再慢慢扫。锁只在这两个函数里拿一下。
	sites := scanAdoptSites(knownSites())
	dbs, dbErr := scanAdoptDBs(knownDBNames())
	if dbErr != nil {
		env.Warn = "数据库列表没读出来（" + dbErr.Error() + "）。网站接管不受影响；" +
			"库要接管的话，确认面板有 root 权限、MariaDB 正常运行"
	}
	okJSON(w, map[string]any{
		"env":   env,
		"sites": sites,
		"dbs":   dbs,
	}, "")
}

// ===== 原 migrate_probe.go =====
const (
	// 旧面板的几个固定落点。写死而不做成可配置，是为了不给"读到别的目录"留口子。
	btPanelDir   = "/www/server/panel"
	btNginxBin   = "/www/server/nginx/sbin/nginx"
	btVhostDir   = "/www/server/panel/vhost/nginx"
	btRewriteDir = "/www/server/panel/vhost/rewrite"
	btBackupSite = "/www/backup/site"
	btBackupDB   = "/www/backup/database"

	// 一个站的伪静态规则超过这个长度就别内联了：nginx 的 location 块
	// 不会有这么长，多半是别的东西，硬塞进去只会让配置校验不过。
	maxRewriteBytes = 8192
)

// btEnv 这台机器上旧面板留下的痕迹。先看清楚现场再动手。
type btEnv struct {
	PanelAlive    bool   `json:"panel_alive"`    // 旧面板的进程还在跑（最危险）
	PanelLeftover bool   `json:"panel_leftover"` // 目录还在但进程没了，只是残留
	NginxAlive    bool   `json:"nginx_alive"`    // 旧面板自带的 nginx 还在（这个最要命）
	NginxOK       bool   `json:"nginx_ok"`       // 系统 nginx 可用，面板能发配置
	WebRoot       string `json:"web_root"`
	WebExists     bool   `json:"web_exists"`
	WebCount      int    `json:"web_count"`
	VhostCount    int    `json:"vhost_count"`
	Backups       int    `json:"backups"` // 旧面板备份目录里有多少个包
	Note          string `json:"note"`
	// Warn 是"某一项没读出来"的说明（比如数据库列表要 root 权限）。
	// 不写进 Note，是因为 Note 讲的是整体结论，混进去会让结论变糊。
	Warn string `json:"warn"`
}

var (
	// server_name a.com b.com www.a.com;
	btServerNameRe = regexp.MustCompile(`(?m)^\s*server_name\s+([^;]+);`)
	// 旧面板引 PHP 的两种写法：include enable-php-74.conf / fastcgi_pass unix:/tmp/php-cgi-74.sock
	btPHPEnableRe = regexp.MustCompile(`enable-php-(\d)(\d+)\.conf`)
	btPHPSockRe   = regexp.MustCompile(`php-cgi-(\d)(\d+)\.sock`)
	btPHPPathRe   = regexp.MustCompile(`/www/server/php/(\d)(\d+)/`)
	// wp-config.php 里的库配置。只认 define('DB_NAME', 'xxx') 这一种写法，
	// 变量当参数的情况（$table_prefix 那种）本来也不涉及库名。
	wpDBRe = regexp.MustCompile(`define\(\s*['"]DB_(NAME|USER|PASSWORD)['"]\s*,\s*['"]([^'"]*)['"]\s*\)`)
)

// probeBtEnv 先看清楚这台机器上有什么，再决定能不能接手。
func probeBtEnv() btEnv {
	e := btEnv{WebRoot: NginxWebRoot}
	// 只看目录在不在没用：旧面板卸了目录还留着，会让人以为永远接管不了。
	// 真正危险的是它还在跑——那才抢端口、抢 nginx 配置。
	if st, err := os.Stat(btPanelDir); err == nil && st.IsDir() {
		e.PanelLeftover = true
		e.PanelAlive = btProcessRunning()
	}
	if _, err := os.Stat(btNginxBin); err == nil {
		e.NginxAlive = true
	}
	e.NginxOK = nginxUsable()

	if ents, err := os.ReadDir(NginxWebRoot); err == nil {
		e.WebExists = true
		for _, it := range ents {
			if it.IsDir() && !strings.HasPrefix(it.Name(), ".") {
				e.WebCount++
			}
		}
	}
	if ents, err := os.ReadDir(btVhostDir); err == nil {
		for _, it := range ents {
			if strings.HasSuffix(it.Name(), ".conf") {
				e.VhostCount++
			}
		}
	}
	e.Backups = countBackupFiles(btBackupSite) + countBackupFiles(btBackupDB)

	switch {
	case e.PanelAlive:
		e.Note = "旧面板现在还在跑，它会跟三亿控云抢 80 端口和 nginx 配置。" +
			"先把它停掉：执行 /etc/init.d/bt stop，再刷新这页。这一步不做，接管了也是两边打架。"
	case e.NginxAlive:
		e.Note = "这台机器上还有旧面板自带的 nginx（/www/server/nginx）。两边同时跑会抢 80 端口，" +
			"接管前先停掉旧面板：执行 /etc/init.d/bt stop，再把旧面板的 nginx 停掉。"
	case !e.NginxOK && e.WebExists && e.WebCount > 0:
		e.Note = "网站文件在，但这台机器的 nginx 还没装好。先把 nginx 装起来，再回来接管。"
	case e.WebExists && e.WebCount > 0:
		e.Note = "看到 " + itoa(e.WebCount) + " 个网站目录，可以接管。接管只登记，不覆盖任何文件。"
	case e.Backups > 0:
		e.Note = "这台机器没有现成的网站目录，但旧面板备份目录里有 " + itoa(e.Backups) + " 个包，可以上传导入。"
	default:
		e.Note = "这台机器上没找到旧面板留下的网站或备份。如果你是从另一台机器搬，去下面的「传备份包」上传。"
	}
	return e
}

// btProcessRunning 旧面板的两个常驻进程在不在。
// 用 pgrep 而不是读端口：旧面板可以改端口，但进程名改不了。
func btProcessRunning() bool {
	out, code, err := runArgs("pgrep", []string{"-f", "BT-Panel|BT-Task"}, 3*time.Second)
	return err == nil && code == 0 && strings.TrimSpace(out) != ""
}

func countBackupFiles(dir string) int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, it := range ents {
		if it.IsDir() {
			continue
		}
		n++
	}
	return n
}

// nginxUsable 系统 nginx 能不能用。不能发配置的话，"接管"就是句空话。
func nginxUsable() bool {
	if !hasBin("nginx") {
		return false
	}
	_, code, err := runRoot("nginx", []string{"-v"}, nginxOpTimeout)
	return err == nil && code == 0
}

// btRootRe 抓 nginx 配置里的 root 指令。取第一个（server 级那个）就够。
var btRootRe = regexp.MustCompile(`(?m)^\s*root\s+([^;]+);`)

// btNameUnusable 这个 server_name 值能不能当域名用。
func btNameUnusable(f string) bool {
	f = strings.TrimSpace(f)
	if f == "" || f == "_" || f == "localhost" {
		return true
	}
	// 通配符、正则形式的 server_name 都不能直接搬
	return strings.ContainsAny(f, "*~^$\\/")
}

// btPHPVersionOf 从 nginx 配置里认 PHP 版本。三种写法都要认，
// 因为旧面板不同年份生成的配置不一样。
func btPHPVersionOf(raw []byte) string {
	for _, re := range []*regexp.Regexp{btPHPEnableRe, btPHPSockRe, btPHPPathRe} {
		if m := re.FindSubmatch(raw); m != nil {
			return string(m[1]) + "." + string(m[2])
		}
	}
	return ""
}

// resolvePHP 决定这个站接管后用哪个 PHP 版本。
//
// 扫描和接管都只走这一个函数——之前两边各写了一遍，结果页面上说"会用 8.3"、
// 真接管时又按原来的 8.2 去要 socket，直接失败。同一件事只能有一处实现。
func resolvePHP(name, root string) (usePHP bool, ver, note string) {
	_, rawVer, _, hasConf, _ := readBtVhost(name)
	usePHP = rawVer != ""
	// 有配置就听配置的：原来故意不跑 PHP 的站（纯静态、或者出于安全隔离），
	// 不能因为我们看见一个 index.php 就给它接上 PHP，那等于把攻击面凭空放大。
	// 只有找不到任何配置（旧配置已经删了）时，才退回去看目录。
	if !usePHP && !hasConf {
		usePHP = fileHasPHP(root)
	}
	if !usePHP {
		return false, "", ""
	}
	if rawVer == "" {
		v := firstRunningPHPVersion()
		if v == "" {
			return true, "", "这个站要用 PHP，但这台机器一个 PHP-FPM 都没跑"
		}
		return true, v, "原配置里没写 PHP 版本，接管后用本机默认的 " + v
	}
	if phpSocketFor(rawVer) == "" {
		v := firstRunningPHPVersion()
		if v == "" {
			return true, "", "原来跑 PHP " + rawVer + "，这台机器一个 PHP-FPM 都没跑，接管了会白屏"
		}
		return true, v, "原来跑 PHP " + rawVer + "，这台机器没有这个版本，接管后先用 " + v
	}
	return true, rawVer, ""
}

// hasBtRewrite 旧面板给这个站配过伪静态没有。配过的话接管时要把规则带过来，
// 否则 WordPress 首页能开、内页全 404——用户会以为搬迁把站搞坏了。
func hasBtRewrite(name string) bool {
	_, err := os.Stat(filepath.Join(btRewriteDir, name+".conf"))
	return err == nil
}

// btRewriteBlock 把旧面板的伪静态规则读出来。读不到返回空。
//
// 旧面板这个文件里就是一个完整的 location 块（WordPress 是 location / {...}），
// 所以拿回来是替换掉我们默认那个 location /，不是并排加——并排加就是
// "duplicate location"，nginx 直接不认。
func btRewriteBlock(name string) string {
	// 站名是从旧面板那边读来的，不是我们自己的台账：拼路径前先按面板的
	// 站名规则过一遍，带 ../ 的名字直接当"没有伪静态"处理。
	if !safeToken(name) {
		return ""
	}
	p := filepath.Join(btRewriteDir, name+".conf")
	if st, err := os.Stat(p); err != nil || st.Size() > maxRewriteBytes { // #nosec G703 -- 路径是旧面板伪静态目录 + 已过 safeToken 的站名
		return ""
	}
	raw, err := os.ReadFile(p) // #nosec G304,G703 -- 路径是旧面板伪静态目录 + 已过 safeToken 的站名
	if err != nil {
		return ""
	}
	if !rewriteUsable(string(raw)) {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// rewriteUsable 判断一段规则能不能原样内联进我们的 server 块。
//
// 只看两件事：有没有带 server 的整段配置（塞进去就嵌套了两个 server），
// 是不是长得离谱（nginx 的 location 块不会这么长）。
func rewriteUsable(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxRewriteBytes {
		return false
	}
	return !strings.Contains(s, "server {")
}

func looksLikeDomain(s string) bool {
	if !strings.Contains(s, ".") || len(s) < 4 || len(s) > 100 {
		return false
	}
	return safeToken(s)
}

// ===== 原 migrate_adopt.go =====
// apiMigrateAdopt 真正接管。参数只有名字，路径一律在这边重新拼——
// 前端传上来的东西不能直接当路径用。
func apiMigrateAdopt(w http.ResponseWriter, r *http.Request) {
	// 接管会把旧的网站目录挪过来，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()
	m := jsonBody(r)
	siteNames := uniqList(strList(m, "sites"))
	dbNames := uniqList(strList(m, "dbs"))
	if len(siteNames) == 0 && len(dbNames) == 0 {
		failJSON(w, "一个都没选。勾上要接管的站或库再来", 1)
		return
	}
	if !nginxUsable() {
		failJSON(w, "这台机器的 nginx 用不了，接管了也打不开站。先把 nginx 装好再来", 1)
		return
	}
	// 页面上会把旧面板在跑时的那几项禁用掉，但接口不能只靠页面拦——
	// 直接发一个请求就绕过去了，然后两边面板抢同一份 nginx 配置。
	if btProcessRunning() {
		failJSON(w, "旧面板现在还在跑。先执行 /etc/init.d/bt stop 把它停掉，"+
			"不然两边的 nginx 配置会互相顶掉。停完刷新页面再来", 1)
		return
	}

	res := []map[string]any{}
	good, bad := 0, 0

	// 站点先做：库归到站下面，站没接管成功的话库也得说清楚归谁。
	for _, name := range siteNames {
		ok, msg := adoptOneSite(name)
		res = append(res, map[string]any{"kind": "site", "name": name, "ok": ok, "msg": msg})
		if ok {
			good++
		} else {
			bad++
		}
	}
	// 账号密码索引扫一次就够。放在循环里扫，每个库都遍历一遍 wwwroot，
	// 五个库就是五分钟——用户会以为面板卡死了。
	creds := collectDBPasswords()
	for _, name := range dbNames {
		ok, msg := adoptOneDB(name, creds)
		res = append(res, map[string]any{"kind": "db", "name": name, "ok": ok, "msg": msg})
		if ok {
			good++
		} else {
			bad++
		}
	}

	db.logOp(sessionOf(r).Username, "从旧面板接管",
		fmt.Sprintf("站 %d 个、库 %d 个，成功 %d 项失败 %d 项", len(siteNames), len(dbNames), good, bad))
	msg := fmt.Sprintf("接管完成：成功 %d 项", good)
	if bad > 0 {
		msg = fmt.Sprintf("接管完成：成功 %d 项，失败 %d 项，下面逐条写了原因", good, bad)
	}
	okJSON(w, map[string]any{"steps": res}, msg)
}

// adoptOneSite 接管一个站：写配置 → 发布 → 登记。网站文件一个都不碰。
//
// 为什么不复制文件：文件本来就在这台机器的 /www/wwwroot 下，复制一遍
// 既浪费时间又可能把权限弄乱。接管的意思是"承认它已经在那儿了"。
func adoptOneSite(name string) (bool, string) {
	if !safeToken(name) {
		return false, "站名不合法，跳过"
	}
	root := filepath.Join(NginxWebRoot, name)
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return false, "目录不在了，可能刚被删掉。刷新页面重看"
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return false, "台账里已经有同名站了，跳过"
		}
	}

	domain, _, docRoot, _, _ := readBtVhost(name)
	if domain == "" {
		domain = name
	}
	if !safeToken(domain) {
		return false, "域名「" + domain + "」里有不认识的字符，不敢往配置里写"
	}

	// 旧面板的站有两种根：普通站就是站点目录，Laravel/ThinkPHP 这类框架站
	// 会把根设成下面的 public。只认站点目录的话，接过来首页能开、
	// 点任何链接都 404，用户会以为搬迁把站搞坏了。
	// 只认站点目录里面的子目录：指向外面的（比如 /etc）一律不采信。
	//
	// 台账里 RootPath 仍记站点目录（备份、文件管理、删除都该覆盖整个站，
	// .env 在 public 的上一层），DocRoot 单独记 public，只有 nginx 用它。
	siteDir := root
	realRoot := siteDir
	if docRoot != "" && doctRootInside(siteDir, docRoot) {
		// 配置里写着 public，但那个目录可能早被删了。指过去就是整站 403，
		// 还不如退回站点目录——至少首页还在，用户能看见东西。
		if st, err := os.Stat(docRoot); err == nil && st.IsDir() {
			realRoot = filepath.Clean(docRoot)
		}
	}

	php, phpVer, phpNote := resolvePHP(name, realRoot)
	if php && phpVer == "" {
		return false, phpNote
	}

	conf, cerr := renderNginxConfAdopt(name, domain, realRoot, 80, php, phpVer, btRewriteBlock(name))
	if cerr != nil {
		return false, cerr.Error()
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	local := filepath.Join(nginxConfDir(), name+".conf")
	if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
		return false, "写站点配置失败：" + err.Error()
	}
	if err := publishNginx(name, local); err != nil {
		return false, err.Error()
	}

	owner := 0
	id := db.next("sites")
	docField := ""
	if realRoot != siteDir {
		docField = realRoot
	}
	db.Sites = append(db.Sites, Site{
		ID: id, Name: name, Domain: domain, RootPath: siteDir, DocRoot: docField, Port: 80,
		PHPEnabled: b2i(php), PHPVersion: phpVer, Status: 1,
		Remark: "从旧面板接管", OwnerID: owner, CreatedAt: now(),
	})
	db.save()
	msg := "已接管，网站文件没动"
	if php {
		msg += "，PHP " + phpVer
	}
	if docField != "" {
		msg += "（网站根是 " + strings.TrimPrefix(docField, siteDir+"/") + "，照原样接的）"
	}
	return true, msg
}

// adoptOneDB 接管一个已有的库：只登记，不建库、不改密码。
//
// 为什么不改密码：这个库很可能正被一个还在跑的站用着，密码写在它的
// 配置文件里。我这边"顺手改个安全点的密码"，那边立刻就连不上了。
func adoptOneDB(name string, creds map[string]adoptItem) (bool, string) {
	if !validDbIdent(name) {
		return false, "库名不合法，跳过"
	}
	for _, d := range db.Dbs {
		if d.External {
			continue
		}
		if d.Name == name {
			return false, "台账里已经有同名库了，跳过"
		}
	}
	real, err := realDatabaseNames()
	if err != nil {
		return false, "读不到数据库列表，确认 MariaDB 正常"
	}
	if !real[name] {
		return false, "库里没有这个数据库，可能刚被删了。刷新重看"
	}

	// 从预先扫好的索引里找这个库的账号密码
	user, pass, siteName := "", "", ""
	if c, ok := creds[name]; ok {
		user, pass, siteName = c.DBUser, c.DBPass, c.Name
	}
	if user == "" {
		user = name
	}
	// 归属站必须真的在台账里，否则页面上的"属于 xx 站"会指向一个不存在的站，
	// 备份时按站筛库也会漏掉这个库。
	if siteName != "" {
		found := false
		for _, st := range db.Sites {
			if st.Name == siteName {
				found = true
				break
			}
		}
		if !found {
			siteName = ""
		}
	}

	id := db.next("dbs")
	db.Dbs = append(db.Dbs, Database{
		ID: id, Name: name, DbType: "mysql", Charset: "utf8mb4",
		Account: user, Password: pass, Host: "localhost",
		SiteName: siteName, Size: realDatabaseSize(name),
		Remark: "从旧面板接管", CreatedAt: now(),
	})
	db.save()

	if pass == "" {
		return true, "已接管，但没找到它的密码。去站点的配置文件里看一眼，填到「数据库」页里"
	}
	return true, "已接管，账号密码从站点的配置文件里读到的"
}

// ===== 原 migrate_util.go =====
// trimQuotes 去掉 nginx 配置里可能存在的引号：root "/www/x"; 是合法写法。
func trimQuotes(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

// copyNoSymlink 拷一棵目录树，软链接一律跳过。
//
// 为什么不能保留：备份包是外人给的。里面塞一个 foo -> /etc/shadow，
// 导入后 nginx 的 disable_symlinks 默认是 off，访问 /foo 就把系统密码文件
// 吐到公网上了。正常的网站备份几乎不用软链接，跳过对用户没影响。
// 设备文件、管道、socket 同理，一个都不拷。
func copyNoSymlink(src, dst string) (skipped int, err error) {
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(src, path)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode()&os.ModeSymlink != 0:
			skipped++
			return nil
		case !info.Mode().IsRegular():
			return nil
		default:
			return copyFile(path, target, info.Mode().Perm())
		}
	})
	return
}

// parseWpConfig 从 wp-config.php 里抠出库名、账号、密码。
// 抠不出来就当没有，不猜——猜错了写进台账，用户以后排错会更难。
func parseWpConfig(raw []byte) (name, user, pass string) {
	for _, m := range wpDBRe.FindAllSubmatch(raw, -1) {
		k := strings.ToUpper(string(m[1]))
		v := string(m[2])
		switch k {
		case "NAME":
			name = v
		case "USER":
			user = v
		case "PASSWORD":
			pass = v
		}
	}
	return name, user, pass
}

// fileHasPHP 目录里有没有 .php 文件（只看一层，够判断了）。
func fileHasPHP(root string) bool {
	if dirHasPHP(root) {
		return true
	}
	// 框架站（Laravel、ThinkPHP）入口全在 public 里，根上只有目录。
	// 只看根这一层会把 PHP 站判成静态站，配置里就不接 fastcgi，
	// 结果 index.php 被当普通文件下载。这里再往下一层看一眼。
	ents, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	seen := 0
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		seen++
		if seen > 200 {
			break
		}
		if dirHasPHP(filepath.Join(root, e.Name())) {
			return true
		}
	}
	return false
}

func dirHasPHP(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".php") {
			return true
		}
	}
	return false
}

// uniqList 去重并保序：用户在页面上点两下同一个站，不能导两遍。
func uniqList(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func indentText(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			lines[i] = ""
			continue
		}
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
