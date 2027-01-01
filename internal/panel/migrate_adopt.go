package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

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
