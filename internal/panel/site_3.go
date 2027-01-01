package panel

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// ===== 原 site_cert.go =====
// certCoversHost 台账里有没有一张证书能覆盖这个域名，而且文件真在盘上。
// 文件不在的不算——配置里写一个不存在的证书路径，nginx 当场起不来。
func certCoversHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || db == nil {
		return false
	}
	for _, c := range db.Certs {
		if !certCoversDomain(c, host) {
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
		return true
	}
	return false
}

// certCoversDomain 这张证书管不管这个域名。老记录没有 Domains 字段，
// 就只有 Domain 一个名字，不能把 nil 当成"什么都能管"。
func certCoversDomain(c SSLCert, domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return false
	}
	if strings.ToLower(strings.TrimSpace(c.Domain)) == d {
		return true
	}
	for _, n := range c.Domains {
		if strings.ToLower(strings.TrimSpace(n)) == d {
			return true
		}
	}
	return false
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
		// 先看"就是这个名字"的老记录；再看"这张证书覆盖了它没有"——
		// 只认完全相等的话，一张 example.com + www.example.com 的证书
		// 拿给 www 那个站用时就找不到，等于白申请。
		if !certCoversDomain(c, d) {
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

// siteCertBrief 给网站列表算那一格"加密锁"：现在到底有没有锁、锁到哪天。
// 判据和真正下发配置用的是同一套（siteCertFor 会核台账 + 核两个文件在不在），
// 不另立一套"看着像有"的判断——列表上绿的、实际打不开，比不显示更糟。
func siteCertBrief(domain string) (state, text string) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return "nohost", "没域名"
	}
	if cp, kp := siteCertFor(d); cp == "" || kp == "" {
		return "none", "没有"
	}
	// 台账里最后一条覆盖这个名字的记录，就是现在生效的那张证书
	rec, ok := SSLCert{}, false
	if db != nil {
		for i := len(db.Certs) - 1; i >= 0; i-- {
			if certCoversDomain(db.Certs[i], d) {
				rec, ok = db.Certs[i], true
				break
			}
		}
	}
	if !ok {
		// 文件在、台账没这条：说不出到期日，但锁确实是好的
		return "ok", "已装好"
	}
	t := certExpiryTime(rec.ValidTo)
	if t.IsZero() {
		return "ok", "已装好"
	}
	now := time.Now()
	if now.After(t) {
		return "expired", "已过期"
	}
	// 按"还剩几天"给，小白看得懂；离得远就直接说到期日
	days := int(t.Sub(now) / (24 * time.Hour))
	if days <= 14 {
		if days <= 0 {
			return "soon", "今天到期"
		}
		return "soon", "还剩 " + itoa(days) + " 天"
	}
	return "ok", "有效至 " + t.Format("01-02")
}

// certExpiryTime 按本机时区解析到期时间。parseCertDate 用的是 time.Parse（按 UTC 算），
// 拿它跟 time.Now() 比会差出 8 小时，"还剩 1 天"可能被算成"今天到期"。
func certExpiryTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, l := range []string{"2006-01-02 15:04:05", "2006-01-02", time.RFC3339} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t
		}
	}
	return parseCertDate(s)
}

// ===== 原 site_dir_repair.go =====
// siteDirMissing 台账有、目录没有。根目录没填的站也算（那是另一个毛病）。
func siteDirMissing(s Site) bool {
	root := siteDocRoot(s)
	if root == "" {
		return true
	}
	return !dirExists(root)
}

// missingDirSites 目录不在的那些站。给页面提示条和体检用同一本账。
func missingDirSites() []Site {
	storeMu.RLock()
	var sites []Site
	if db != nil {
		sites = append([]Site(nil), db.Sites...)
	}
	storeMu.RUnlock()
	var out []Site
	for _, s := range sites {
		if siteDirMissing(s) {
			out = append(out, s)
		}
	}
	return out
}

// repairDirOwn 按这个站的身份把目录交出去。
// 隔离站按隔离的规矩（属主是它、属组是网页服务器、750 + setgid）；
// 共用身份的站交给 PHP 身份，权限留 755 让网页服务器能读。
// 包级变量：真机上要真改属主，测试里跑不起 chown。
var repairDirOwn = func(site Site, root string) error {
	if siteIsolatedLive(site) {
		return sisoOwnTree(root, site.Name)
	}
	_ = os.Chmod(root, 0o755)
	return chownWebTree(root)
}

// apiSiteRepairDir 给这个站补一个空目录。
//
// 只建壳，不动已有文件：目录在的时候直接说"不用修"，绝不覆盖。
// 属主/属组按这个站的身份来，跟建站时一致，否则补完目录还是打不开、也传不进文件。
func apiSiteRepairDir(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	storeMu.RLock()
	var site Site
	found := false
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			site, found = db.Sites[i], true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		failJSON(w, "站点不存在", 1)
		return
	}
	if !canTouchSite(r, &site) {
		failJSON(w, "这个站点不属于你，不能操作", 1)
		return
	}
	root := siteDocRoot(site)
	if root == "" {
		failJSON(w, "这个站没记根目录，先去「设置」把根目录填上再来修", 1)
		return
	}
	if dirExists(root) {
		okJSON(w, map[string]any{"repaired": false, "root": root,
			"reason": "这个目录在的，不用修"}, "ok")
		return
	}
	// 跟建站、删站排同一队：正在往这个站放东西的时候建目录，会踩在同一个路径上。
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()
	if err := os.MkdirAll(root, 0o755); err != nil {
		failJSON(w, "建目录没成功："+err.Error(), 1)
		return
	}
	if err := repairDirOwn(site, root); err != nil {
		failJSON(w, "目录建好了，但归属没设对："+firstLine(err.Error()), 1)
		return
	}
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "补站点目录", site.Name+" "+root)
	db.save()
	storeMu.Unlock()
	okJSON(w, map[string]any{"repaired": true, "root": root}, fmt.Sprintf(
		"%s 的目录补回来了（%s，现在是空的）。文件面板找不回来，把网页传上去就恢复", site.Name, root))
}
