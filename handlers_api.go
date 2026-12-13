// API 处理器：返回 {code:0,data,msg}，全部需登录。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ---------- 请求 JSON 解析 ----------
// 限制请求体大小，防止恶意大请求拖垮内存
func jsonBody(r *http.Request) map[string]any {
	var m map[string]any
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = json.Unmarshal(body, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func strVal(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// ---------- 系统 ----------
func apiSystemOverview(w http.ResponseWriter, r *http.Request) {
	okJSON(w, overview(), "ok")
}

func apiSystemMonitor(w http.ResponseWriter, r *http.Request) {
	okJSON(w, monitor(), "ok")
}

func apiSystemProcesses(w http.ResponseWriter, r *http.Request) {
	okJSON(w, processList(30), "ok")
}

// ---------- 网站 ----------
func apiSitesList(w http.ResponseWriter, r *http.Request) {
	// 站点管理员只看得到归自己的站，别人的站名都不该露出来
	okJSON(w, visibleSites(r), "ok")
}

func apiSitesAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strings.TrimSpace(strVal(m, "name"))
	if name == "" {
		failJSON(w, "站点名称不能为空", 1)
		return
	}
	if !safeToken(name) {
		failJSON(w, "站点名称不合法：仅允许字母、数字、点、横线、下划线，且不能含路径分隔符", 1)
		return
	}
	// 重名站点会共用同一个根目录和同一份 nginx 配置，后建的会覆盖先建的，
	// 删掉任意一个又会让另一个“看着在跑、其实没配置”——直接拒绝重名。
	for _, site := range db.Sites {
		if site.Name == name {
			failJSON(w, "这个网站名已经用过了，换一个（比如 myweb2）", 1)
			return
		}
	}
	domain := strVal(m, "domain")
	if domain != "" && !safeToken(domain) {
		failJSON(w, "绑定域名不合法：仅允许字母、数字、点、横线", 1)
		return
	}
	// 两个站绑同一个域名：nginx 只认第一个匹配的 server，另一个站从此"看着在跑、其实不生效"，
	// 而且改了半天没反应，最难查。这里直接拦。
	if why := domainTaken(domain, 0); why != "" {
		failJSON(w, why, 1)
		return
	}
	if domain == "" {
		domain = name + ".example.com"
	}
	// root_path 若由前端传入，也做白名单清洗，防止越界
	if rp := strings.TrimSpace(strVal(m, "root_path")); rp != "" {
		if !strings.HasPrefix(rp, "/") || strings.Contains(rp, "..") || !underWebRoot(rp) {
			failJSON(w, "网站根目录不合法：必须落在站点根目录 "+NginxWebRoot+" 之内", 1)
			return
		}
	}
	root := strVal(m, "root_path")
	if root == "" {
		root = NginxWebRoot
	}
	root = strings.TrimRight(root, "/") + "/" + name
	port := intFromAny(m["port"], 80)
	if port < 1 || port > 65535 {
		port = 80
	}
	php := intFromAny(m["php_enabled"], 0)
	if php > 0 {
		php = 1
	}
	phpVer := strings.TrimSpace(strVal(m, "php_version"))
	if php == 1 {
		// 版本必填：开了 PHP 却不知道用哪个，站点要么白屏要么跑错版本
		if why := checkPHPVersionUsable(phpVer); why != "" {
			failJSON(w, why, 1)
			return
		}
	} else {
		phpVer = ""
	}
	remark := strVal(m, "remark")

	os.MkdirAll(root, 0o755)
	// 目录交给 nginx/php 的运行用户：不然 PHP 站点连自己的上传目录、缓存目录都写不进去
	chownWeb(root)
	conf, cerr := renderNginxConf(name, domain, root, port, php, phpVer)
	if cerr != nil {
		failJSON(w, cerr.Error(), 1)
		return
	}
	os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), name+".conf")
	_ = os.WriteFile(localConf, []byte(conf), 0o644)
	idx := filepath.Join(root, "index.html")
	if _, err := os.Stat(idx); err != nil {
		_ = os.WriteFile(idx, []byte(defaultIndex(name, domain)), 0o644)
		chownWeb(idx)
	}

	// 发布到系统 nginx 并平滑重载；失败就不建台账，避免“看着建好了其实打不开”。
	if err := publishNginx(name, localConf); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	// 归属：管理员建站时可以指定归谁（给客户开站），不指定就归自己。
	owner := intFromAny(m["owner_id"], 0)
	if owner > 0 {
		if o := db.userByID(owner); o == nil {
			failJSON(w, "指定的站点归属人不存在，刷新页面看看", 1)
			return
		}
	}
	if owner == 0 {
		if me := currentUser(r); me != nil {
			owner = me.ID
		}
	}

	id := db.next("sites")
	db.Sites = append(db.Sites, Site{
		ID: id, Name: name, Domain: domain, RootPath: root,
		Port: port, PHPEnabled: php, PHPVersion: phpVer, Status: 1, Remark: remark,
		OwnerID: owner, CreatedAt: now(),
	})
	db.save()
	db.logOp(sessionOf(r).Username, "新增站点", name)
	okJSON(w, map[string]any{"id": id}, "站点创建成功")
}

// domainTaken 检查这个域名是不是已经绑在别的站上。selfID 传 0 表示新建。
// 域名比对不分大小写：Nginx 里 a.com 和 A.com 是同一个。
func domainTaken(domain string, selfID int) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return ""
	}
	for _, site := range db.Sites {
		if site.ID == selfID {
			continue
		}
		if strings.ToLower(site.Domain) == d {
			return "域名 " + domain + " 已经绑在网站「" + site.Name + "」上了。同一个域名只能给一个站用，不然两个站互相抢，谁都打开不正常"
		}
	}
	return ""
}

// underWebRoot 判断给定目录是否在站点根目录之下（含根目录本身）。
// 站点根目录只能落在面板自己的网站目录里，避免以 root 身份往 /etc 等位置建目录、写首页。
func underWebRoot(p string) bool {
	base, err := filepath.Abs(NginxWebRoot)
	if err != nil {
		return false
	}
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	return withinDir(ap, base)
}

func nginxConfDir() string {
	return filepath.Join(DataDir, "nginx")
}

func apiSitesDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			site := db.Sites[i]
			// 先从系统 nginx 摘掉，再把本地配置和网站目录挪进回收站，可还原。
			if err := unpublishNginx(site.Name); err != nil {
				failJSON(w, err.Error(), 1)
				return
			}
			// 本地那份配置直接删，不进回收站。
			// 回收站只收站点根目录里的东西（还原也只认站点目录内），
			// 配置放进去永远还不回来，只是给用户堆一堆点不动的"还原"。
			// 配置本来就是可以随时重新生成的东西，值得留的只有用户的文件。
			confPath := filepath.Join(nginxConfDir(), site.Name+".conf")
			_ = os.Remove(confPath)
			var trouble []string
			if site.RootPath != "" {
				if _, err := os.Lstat(site.RootPath); err == nil {
					// 目录挪失败不阻断台账删除，但必须说清楚，不能骗用户说进了回收站
					if _, terr := moveToTrash(site.RootPath); terr != nil {
						trouble = append(trouble, "网站目录没挪进回收站（"+terr.Error()+"），文件还在 "+site.RootPath+" 原地")
						db.logOp(sessionOf(r).Username, "站点目录未进回收站", site.RootPath)
					}
				}
			}
			db.Sites = append(db.Sites[:i], db.Sites[i+1:]...)
			db.save()
			db.logOp(sessionOf(r).Username, "删除站点", itoa(id))
			if len(trouble) > 0 {
				okJSON(w, nil, "站点已经从面板删掉了，但"+strings.Join(trouble, "；")+"。想彻底删干净，进去手工删一下")
				return
			}
			okJSON(w, nil, "站点已删除，文件在回收站里")
			return
		}
	}
	failJSON(w, "站点不存在", 1)
}

func apiSitesToggle(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s := &db.Sites[i]
			if !canTouchSite(r, s) {
				failJSON(w, "这个站点不属于你，不能操作", 1)
				return
			}
			localConf := filepath.Join(nginxConfDir(), s.Name+".conf")
			if s.Status == 0 {
				// 当前是停用状态 → 启用：重新发布并平滑重载。
				if err := publishNginx(s.Name, localConf); err != nil {
					failJSON(w, err.Error(), 1)
					return
				}
				s.Status = 1
			} else {
				// 当前是运行状态 → 停用：从系统 nginx 摘掉，外面就访问不到。
				if err := unpublishNginx(s.Name); err != nil {
					failJSON(w, err.Error(), 1)
					return
				}
				s.Status = 0
			}
			db.save()
			okJSON(w, map[string]any{"status": s.Status}, "操作成功")
			return
		}
	}
	failJSON(w, "站点不存在", 1)
}

// apiWordPressDeploy 给已有站点一键装 WordPress：建库 -> 开 PHP -> 部署，全程自动。
func apiWordPressDeploy(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var site *Site
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			site = &db.Sites[i]
		}
	}
	if site == nil {
		failJSON(w, "站点不存在，先建一个网站", 1)
		return
	}
	// 已装过就不重复装，避免覆盖现有博客
	for _, d := range db.Dbs {
		if d.SiteName == site.Name {
			failJSON(w, "这个站已经装过 WordPress 了，别重复装", 1)
			return
		}
	}
	// 1) 建独立库和用户
	rec, err := provisionDatabase(site.Name)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 2) 打开 PHP 并重写 nginx 配置，发布到系统 nginx
	//    版本没指定就用本机第一个真的跑着 FPM 的版本，并写回台账，
	//    免得下次改站又要重新猜一遍。
	site.PHPEnabled = 1
	if site.PHPVersion == "" {
		site.PHPVersion = firstRunningPHPVersion()
	}
	if site.PHPVersion == "" {
		failJSON(w, "本机没有在跑的 PHP-FPM。先去「应用商店」装 PHP，或者启动 php-fpm 再来", 1)
		return
	}
	conf, cerr := renderNginxConf(site.Name, site.Domain, siteDocRoot(*site), site.Port, site.PHPEnabled, site.PHPVersion)
	if cerr != nil {
		failJSON(w, cerr.Error(), 1)
		return
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), site.Name+".conf")
	_ = os.WriteFile(localConf, []byte(conf), 0o644)
	if err := publishNginx(site.Name, localConf); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 3) 生成 WordPress 管理员账号，用户不用自己想
	wpAdmin := "sanyi"
	wpPass := randomPassword(18)
	// 装到 nginx 真正当根用的目录。框架站的根在 public 里，装到站点目录
	// 的话，WordPress 明明装好了、首页还是 404。
	opts := WordPressOptions{
		SiteRoot: siteDocRoot(*site), SiteDomain: site.Domain, DB: rec,
		Title:      site.Name + " 的博客",
		AdminUser:  wpAdmin,
		AdminPass:  wpPass,
		AdminEmail: "admin@" + site.Domain,
	}
	if err := deployWordPress(opts); err != nil {
		db.logOp(sessionOf(r).Username, "装WordPress失败", site.Name)
		failJSON(w, err.Error(), 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "装WordPress", site.Name)
	okJSON(w, map[string]any{
		"wp_admin": wpAdmin, "wp_password": wpPass,
		"db_name": rec.Name,
	}, "WordPress 装好了，账号密码只显示这一次，请记好")
}

func apiSitesUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s := &db.Sites[i]
			if v := strings.TrimSpace(strVal(m, "domain")); v != "" {
				if !safeToken(v) {
					failJSON(w, "绑定域名不合法：仅允许字母、数字、点、横线", 1)
					return
				}
				if why := domainTaken(v, s.ID); why != "" {
					failJSON(w, why, 1)
					return
				}
				s.Domain = v
			}
			if v := strings.TrimSpace(strVal(m, "root_path")); v != "" {
				if !strings.HasPrefix(v, "/") || strings.Contains(v, "..") || !underWebRoot(v) {
					failJSON(w, "网站根目录不合法：必须落在站点根目录 "+NginxWebRoot+" 之内", 1)
					return
				}
				// 目录跟网站名、配置文件名是一套的。允许改会让站点指到一个空目录，
				// 页面立刻白屏，而面板不会帮你搬文件——所以这里只接受原值。
				if v != s.RootPath {
					failJSON(w, "网站建好以后目录不能改。要换目录请删了重建", 1)
					return
				}
				s.RootPath = v
			}
			// 备注允许清空：以前用「非空才写」，用户删掉备注保存后备注又冒出来。
			if _, ok := m["remark"]; ok {
				s.Remark = strings.TrimSpace(strVal(m, "remark"))
			}
			if v, ok := m["port"]; ok {
				p := intFromAny(v, s.Port)
				if p < 1 || p > 65535 {
					failJSON(w, "端口要在 1~65535 之间", 1)
					return
				}
				s.Port = p
			}
			if v, ok := m["php_enabled"]; ok {
				s.PHPEnabled = intFromAny(v, 0)
				if s.PHPEnabled > 1 {
					s.PHPEnabled = 1
				}
				if s.PHPEnabled == 0 {
					s.PHPVersion = ""
				}
			}
			if _, ok := m["php_version"]; ok {
				ver := strings.TrimSpace(strVal(m, "php_version"))
				if ver != "" {
					if why := checkPHPVersionUsable(ver); why != "" {
						failJSON(w, why, 1)
						return
					}
					s.PHPVersion = ver
				}
			}
			// 开 PHP 的站必须有版本，改站时发现空值立刻拦，别等 reload 后白屏
			if s.PHPEnabled == 1 && s.PHPVersion == "" {
				failJSON(w, "这个站点开着 PHP 但没定版本，先挑一个 PHP 版本", 1)
				return
			}
			// 改归属：把站点分给某个站点管理员，或者收回自己名下（传 0）。
			// 只管台账里的归属关系，不碰网站本身，改完对方刷新就能看见。
			if v, ok := m["owner_id"]; ok {
				o := intFromAny(v, s.OwnerID)
				if o > 0 && db.userByID(o) == nil {
					failJSON(w, "指定的站点归属人不存在", 1)
					return
				}
				s.OwnerID = o
			}
			conf, cerr := renderNginxConf(s.Name, s.Domain, siteDocRoot(*s), s.Port, s.PHPEnabled, s.PHPVersion)
			if cerr != nil {
				failJSON(w, cerr.Error(), 1)
				return
			}
			localConf := filepath.Join(nginxConfDir(), s.Name+".conf")
			_ = os.WriteFile(localConf, []byte(conf), 0o644)
			// 只有运行中的站点才同步到系统 nginx；停用的站点保持摘除状态。
			if s.Status == 1 {
				if err := publishNginx(s.Name, localConf); err != nil {
					failJSON(w, err.Error(), 1)
					return
				}
			}
			db.save()
			db.logOp(sessionOf(r).Username, "更新站点", itoa(id))
			okJSON(w, nil, "站点已更新")
			return
		}
	}
	failJSON(w, "更新失败", 1)
}

// renderNginxConf 生成站点配置。
//
// phpVer 是站点指定的 PHP 版本（"8.3" 这种）。开 PHP 就必须给版本，
// 而且这个版本的 FPM socket 必须真的在——以前找不到就回退到 9000 端口，
// 但 php-fpm 默认根本不听 TCP，结果就是配置语法正确、建站显示成功、打开 502。
// 现在找不到直接报错，不生成一个必定失败的配置。
// siteDocRoot nginx 该把哪个目录当根。
// 普通站就是站点目录；框架站的根在子目录里（如 public），台账单独记着。
func siteDocRoot(s Site) string {
	if s.DocRoot != "" {
		return s.DocRoot
	}
	return s.RootPath
}

func renderNginxConf(name, domain, root string, port int, php int, phpVer string) (string, error) {
	phpBlock := ""
	// 开了 PHP 时，找不到文件回退给 index.php，WordPress 伪静态才能用。
	fallback := "=404"
	if php == 1 {
		if why := checkPHPVersionUsable(phpVer); why != "" {
			return "", fmt.Errorf("%s", why)
		}
		sock := phpSocketFor(phpVer)
		fallback = "/index.php?$args"
		phpBlock = `    location ~ \.php$ {
        fastcgi_pass unix:` + sock + `;
        fastcgi_index index.php;
        fastcgi_param SCRIPT_FILENAME $document_root$fastcgi_script_name;
        include fastcgi_params;
    }
`
	} else {
		// 没开 PHP 的站，.php 文件必须挡住。否则 nginx 会把它当普通文件直接
		// 下载，config.php、wp-config.php 里的库密码就摊在公网上了。
		phpBlock = `    location ~ \.php$ {
        return 404;
    }
`
	}
	// 域名带不带 www 都写上，两个都能访问；本来就带 www 就别再加一层 www.www
	serverName := domain + " www." + domain
	if strings.HasPrefix(domain, "www.") {
		serverName = domain + " " + strings.TrimPrefix(domain, "www.")
	}
	// 开 PHP 的站让 index.php 先走：建站时生成的占位 index.html
	// 要是排在前面，用户传了自己的程序首页还是那个"站点已就绪"。
	idx := "index index.html index.php;"
	if php == 1 {
		idx = "index index.php index.html;"
	}
	out := "# 三亿控云生成 - 站点 " + name + "\n" +
		"server {\n" +
		"    listen " + itoa(port) + ";\n" +
		"    server_name " + serverName + ";\n" +
		"    root " + root + ";\n" +
		"    " + idx + "\n" +
		"    client_max_body_size 100m;\n" +
		"    location / {\n" +
		"        try_files $uri $uri/ " + fallback + ";\n" +
		"    }\n" +
		phpBlock +
		"}\n"

	// 这个域名有证书、证书文件也都在，就再起一个 443 的 server。
	// 只把证书登记进台账而不改站点配置的话，用户点完「申请证书」再打开
	// https:// 是连不上的——证书躺在那儿，谁也没用它。
	if cp, kp := siteCertFor(domain); cp != "" {
		out += "# 三亿控云生成 - 站点 " + name + "（HTTPS）\n" +
			"server {\n" +
			"    listen 443 ssl;\n" +
			"    server_name " + serverName + ";\n" +
			"    root " + root + ";\n" +
			"    ssl_certificate     " + cp + ";\n" +
			"    ssl_certificate_key " + kp + ";\n" +
			"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
			"    ssl_session_cache shared:SSL:10m;\n" +
			"    " + idx + "\n" +
			"    client_max_body_size 100m;\n" +
			"    location / {\n" +
			"        try_files $uri $uri/ " + fallback + ";\n" +
			"    }\n" +
			phpBlock +
			"}\n"
	}
	return out, nil
}

// siteCertFor 找这个域名能用的证书：台账里有、两个文件都真在盘上。
// 文件不在就返回空——配置里只要写上一个不存在的证书路径，
// nginx -t 当场失败，这台机器上所有站点一起起不来。
func siteCertFor(domain string) (certPath, keyPath string) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" || db == nil {
		return "", ""
	}
	for i := len(db.Certs) - 1; i >= 0; i-- {
		c := db.Certs[i]
		if strings.ToLower(strings.TrimSpace(c.Domain)) != d {
			continue
		}
		if c.CertPath == "" || c.KeyPath == "" {
			continue
		}
		if _, err := os.Stat(c.CertPath); err != nil {
			continue
		}
		if _, err := os.Stat(c.KeyPath); err != nil {
			continue
		}
		return c.CertPath, c.KeyPath
	}
	return "", ""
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

// ---------- 数据库 ----------
func apiDatabasesList(w http.ResponseWriter, r *http.Request) {
	okJSON(w, db.Dbs, "ok")
}

func apiDatabasesDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Dbs {
		if db.Dbs[i].ID == id {
			rec := db.Dbs[i]
			// 先在 MariaDB 里真正删掉库和用户，删不掉就不抹台账，避免“看着没了其实还在”。
			stmts := []string{
				fmt.Sprintf("DROP DATABASE IF EXISTS `%s`;", rec.Name),
				fmt.Sprintf("DROP USER IF EXISTS '%s'@'localhost';", rec.Account),
				"FLUSH PRIVILEGES;",
			}
			for _, sql := range stmts {
				if _, code, err := runRootStdinText("mariadb", nil, sql, acmeOtherTimeout); err != nil || code != 0 {
					failJSON(w, "数据库没删掉，确认 MariaDB 正常运行", 1)
					return
				}
			}
			db.Dbs = append(db.Dbs[:i], db.Dbs[i+1:]...)
			db.save()
			db.logOp(sessionOf(r).Username, "删除数据库", rec.Name)
			okJSON(w, nil, "数据库和用户都已删除")
			return
		}
	}
	failJSON(w, "数据库不存在", 1)
}

// ---------- 工具 ----------
func pathID(r *http.Request, key string) int {
	return intFromAny(r.PathValue(key), 0)
}

// safeToken 白名单校验：站点名/域名只允许字母、数字、点、横线、下划线，杜绝路径穿越与配置注入
func safeToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	// 纯点号（如 ".."）虽然字符合法，但拼进路径就是上级目录，单独拒绝
	if strings.Trim(s, ".") == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func intFromAny(v any, def int) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		// 空串才是"没传"。注意 "0" 是合法值，必须原样返回：
		// 把 0 当成"没传"会让"停用账号""把站点收回自己名下"这类操作静默失效。
		if t == "" {
			return def
		}
		n := 0
		for _, c := range t {
			if c < '0' || c > '9' {
				return def
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	return def
}
