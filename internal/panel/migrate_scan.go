package panel

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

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
