package panel

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
)

// ---------- SSL ----------
func apiSSLList(w http.ResponseWriter, r *http.Request) {
	// 必须拷一份再往字段上写：管理员那条路 visibleCerts 直接把 db.Certs 递出来，
	// 在它上面写字就是把"文件不在了"烙进台账，文件恢复了页面也还红着，直到重启。
	certs := append([]SSLCert(nil), visibleCerts(r)...)
	// 台账和磁盘对一遍：证书文件不在的，页面上不能还挂着"有效"。
	// 这比"显示得难看"严重得多——nginx 找不到证书文件会整个起不来，
	// 那时候所有站一起打不开，而面板上看着一切正常。
	for i := range certs {
		certs[i].FileGone = !certFilesOnDisk(certs[i])
	}
	okJSON(w, paginate(r, certs), "ok")
}

// certFilesOnDisk 这张证书的证书文件和私钥是不是都还在。
// 路径为空算"不在了"：没有路径的台账本来就不该给 nginx 用。
func certFilesOnDisk(c SSLCert) bool {
	if c.CertPath == "" || c.KeyPath == "" {
		return false
	}
	// 用 Stat 不用 Lstat：证书目录里常见的是指向 acme.sh 那边的软链，
	// 链接本身在、目标被清掉，nginx 一样读不到。Stat 跟到底才问得准。
	if _, err := os.Stat(c.CertPath); err != nil {
		return false
	}
	if _, err := os.Stat(c.KeyPath); err != nil {
		return false
	}
	return true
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
		failCode(w, codeBadParam, "域名不能为空")
		return
	}
	// 证书是按域名放进 DataDir/ssl/<域名>/ 的，所以域名必须先是域名：
	// 只允许字母、数字、点、横线。不挡这一下，"../" 就能把证书文件写到别的目录去。
	if !validDomain(domain) {
		failJSON(w, "这个域名不像是域名（只能是字母、数字、点和横线），检查一下再提交", 1)
		return
	}
	certPEM := strVal(m, "cert_pem")
	keyPEM := strVal(m, "key_pem")

	var certPath, keyPath string
	// 粘进来的证书到底管哪几个名字，以证书文件里的 SAN 为准。
	// 只记主域名的话，同一张证书管着的 www 在台账里等于不存在：
	// 绑 www 的站拿不到、开「让 www 当主地址」还会被拦下来说证书不全。
	var certDomains []string
	if strings.TrimSpace(certPEM) != "" || strings.TrimSpace(keyPEM) != "" {
		// 用户把证书内容粘进来了：这才是"真装上"。写到固定目录，校验能解析、
		// 私钥能对上证书，然后让站点配置去引用它。
		if strings.TrimSpace(certPEM) == "" || strings.TrimSpace(keyPEM) == "" {
			failJSON(w, "证书和私钥要一起粘进来，少一个都装不上", 1)
			return
		}
		dir := sslDirFor(domain)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			failJSON(w, "证书目录建不起来："+err.Error(), 1)
			return
		}
		cp := filepath.Join(dir, "fullchain.pem")
		kp := filepath.Join(dir, "key.pem")
		if err := os.WriteFile(cp, []byte(certPEM+"\n"), 0o600); err != nil {
			failJSON(w, "证书写不进去："+err.Error(), 1)
			return
		}
		if err := os.WriteFile(kp, []byte(keyPEM+"\n"), 0o600); err != nil {
			_ = os.Remove(cp)
			failJSON(w, "私钥写不进去："+err.Error(), 1)
			return
		}
		issuer, vf, vt, err := readCertMeta(cp)
		if err != nil {
			_ = os.Remove(cp)
			_ = os.Remove(kp)
			failJSON(w, "这段内容不是有效证书："+err.Error(), 1)
			return
		}
		if why := certKeyMatch(cp, kp); why != "" {
			_ = os.Remove(cp)
			_ = os.Remove(kp)
			failJSON(w, why, 1)
			return
		}
		certPath, keyPath = cp, kp
		certDomains = readCertDNSNames(cp)
		// 证书里带着签发机构和有效期，比手填的准
		m["issuer"] = issuer
		m["valid_from"] = vf
		m["valid_to"] = vt
	}

	id := db.next("ssl_certs")
	db.Certs = append(db.Certs, SSLCert{
		ID: id, Domain: domain, Domains: certDomains, Issuer: strVal(m, "issuer"),
		ValidFrom: strVal(m, "valid_from"), ValidTo: strVal(m, "valid_to"),
		Status: "valid", Remark: strVal(m, "remark"), CreatedAt: now(),
		CertPath: certPath, KeyPath: keyPath,
	})
	db.save()
	db.logOp(sessionOf(r).Username, "登记证书", domain)

	if certPath == "" {
		okJSON(w, map[string]any{"id": id},
			"信息记下了。但要 https 真的能用，得把证书内容粘进来，或者直接用「申请免费证书」")
		return
	}
	// 这张证书管着几个名字，就把几个名字的站都接上
	refreshNames := append([]string{domain}, certDomains...)
	var refreshErr error
	for _, n := range refreshNames {
		if e := refreshSiteConfsForDomain(n); e != nil && refreshErr == nil {
			refreshErr = e
		}
	}
	if refreshErr != nil {
		failJSON(w, "证书装好了，但站点配置重发失败（"+refreshErr.Error()+"）。去「我的网站」把这个站保存一次就接上了", 1)
		return
	}
	okJSON(w, map[string]any{"id": id}, "证书装好了，https://"+domain+" 现在能访问")
}

// certKeyMatch 确认私钥和证书是一对。装错对的话 nginx -t 过不了，
// 整机所有站点一起起不来，宁可现在就拦住。
func certKeyMatch(certPath, keyPath string) string {
	certData, err := os.ReadFile(certPath) // #nosec G304 -- 路径由程序内部拼出
	if err != nil {
		return "证书文件读不出来"
	}
	keyData, err := os.ReadFile(keyPath) // #nosec G304 -- 路径由程序内部拼出
	if err != nil {
		return "私钥文件读不出来"
	}
	cb, _ := pem.Decode(certData)
	if cb == nil {
		return "证书不是 PEM 格式"
	}
	kb, _ := pem.Decode(keyData)
	if kb == nil {
		return "私钥不是 PEM 格式"
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return "证书解析失败"
	}
	priv, err := parsePrivateKey(kb.Bytes)
	if err != nil {
		return "私钥解析失败"
	}
	pub, ok := priv.Public().(*ecdsa.PublicKey)
	if !ok {
		// RSA 私钥也支持，这里只做"公钥能不能对上"的比对
		rsaPub, ok2 := priv.Public().(*rsa.PublicKey)
		if !ok2 {
			return "私钥类型认不出来（支持 RSA / ECDSA）"
		}
		rp, ok3 := cert.PublicKey.(*rsa.PublicKey)
		if !ok3 || rp.N.Cmp(rsaPub.N) != 0 {
			return "私钥和证书不是一对，装上去 nginx 也起不来"
		}
		return ""
	}
	ep, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || ep.X.Cmp(pub.X) != 0 || ep.Y.Cmp(pub.Y) != 0 {
		return "私钥和证书不是一对，装上去 nginx 也起不来"
	}
	return ""
}

// parsePrivateKey 依次试 PKCS8 / EC / PKCS1。
func parsePrivateKey(der []byte) (crypto.Signer, error) {
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
	}
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	return nil, fmt.Errorf("不是能认的私钥格式")
}

func apiSSLDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Certs {
		if db.Certs[i].ID != id {
			continue
		}
		domain := db.Certs[i].Domain
		// 这张证书管的所有名字：只按主域名刷，绑 www 的那个独立站
		// 配置里还引着已经删掉的文件，nginx -t 当场失败，整机站点一起起不来。
		names := append([]string{domain}, db.Certs[i].Domains...)
		if !certBelongsTo(r, domain) {
			failCode(w, codeForbidden, "这个证书对应的域名不属于你")
			return
		}
		db.Certs = append(db.Certs[:i], db.Certs[i+1:]...)
		db.save()
		// 站点配置里还引着这张证书的话，得先把它从配置里摘掉。
		// 只删台账不重发，配置就指向一个被清空的路径，nginx -t 当场失败，
		// 这台机器上所有站点一起起不来。
		var refreshErr error
		for _, n := range names {
			if e := refreshSiteConfsForDomain(n); e != nil && refreshErr == nil {
				refreshErr = e
			}
		}
		if refreshErr != nil {
			failJSON(w, "证书记录已删，但站点配置没切回 HTTP（"+refreshErr.Error()+"）。去「我的网站」把这个站保存一次", 1)
			return
		}
		db.logOp(sessionOf(r).Username, "删除证书", domain)
		okJSON(w, nil, "证书已删除，站点已经改回 HTTP 访问")
		return
	}
	failCode(w, codeCertNotFound, "证书不存在")
}

// apiSSLApply 真实调用 acme.sh 申请并安装证书（可能耗时几十秒）。
// apiSSLApply 只下单，签发交给后台任务（ssl_job.go）——签发要连外网跑几十秒，
// 占着全局写锁会让整站在申请期间转圈。
func apiSSLApply(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := strings.TrimSpace(strVal(m, "domain"))
	// 从"给哪个网站申请"里选的那种：前端只报站点 id，域名由服务端自己取，
	// 用户一个字母都不用敲，也不会把 www.example.com 和 example.com 敲成两个站。
	// 手填 domain 的老路径照旧能用——脚本、AI 发布、单站点令牌都走它。
	// 只有"没手填域名"时才按站点取——用户手填了就以他填的为准，
	// 免得选错站之后怎么改都没反应，只能在两个地方来回猜。
	if sid := intFromAny(m["site_id"], 0); sid > 0 && domain == "" {
		var site *Site
		for i := range db.Sites {
			if db.Sites[i].ID == sid {
				site = &db.Sites[i]
				break
			}
		}
		if site == nil {
			failCode(w, codeSiteNotFound, "选的那个网站已经不在了，刷新页面重选一次")
			return
		}
		if !canTouchSite(r, site) {
			failCode(w, codeForbidden, "这个网站不归你管，不能给它申请证书")
			return
		}
		if strings.TrimSpace(site.Domain) == "" {
			failCode(w, codeBadParam, "这个网站还没绑域名。先去「网站」里给它绑个域名，再来申请证书")
			return
		}
		domain = site.Domain
	}
	if domain == "" {
		failCode(w, codeBadParam, "域名不能为空")
		return
	}
	// 填中文也认：后台统一用 ASCII（xn--）形态去跑 acme.sh、存证书目录，
	// 这样「王强.中国」和 xn--41t256b.xn--fiqs8s 不会变成两份证书。
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		failCode(w, codeBadParam, "域名不合法："+domain)
		return
	}
	email := strings.TrimSpace(strVal(m, "email"))
	if email != "" {
		if _, err := mail.ParseAddress(email); err != nil {
			failCode(w, codeBadParam, "邮箱格式不对："+email)
			return
		}
	}
	// 单站点级令牌：只能给绑定的站点申请证书
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		if bound == "" {
			failCode(w, codeSiteNotFound, "绑定的站点已经不在了，这串令牌没法用")
			return
		}
		if !strings.EqualFold(bound, domain) {
			failCode(w, codeForbidden, "这串令牌只能给它绑定的站点（"+bound+"）申请证书")
			return
		}
	}
	if !sslJob.begin(domain) {
		failCode(w, codeStateConflict, "已经有一个证书在申请/续期了（"+domain+"），等它完事再来")
		return
	}
	// 要不要连 www 一起：默认要。一张证书管两个名字，才不会出现
	// "主域名绿锁、www 提示不安全"这种一半好一半坏的结果。
	withWWW := true
	if v, ok := m["with_www"]; ok {
		withWWW = boolFromAny(v, true)
	}
	names := certNames(domain, withWWW)
	// 单站点级令牌的，只能给它自己那个域名申请，别借着 www 顺手扩张
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		kept := []string{}
		for _, n := range names {
			if strings.EqualFold(n, bound) || strings.EqualFold(n, "www."+strings.ToLower(bound)) ||
				strings.EqualFold("www."+n, bound) {
				kept = append(kept, n)
			}
		}
		if len(kept) == 0 {
			kept = []string{domain}
		}
		names = kept
	}

	user := sessionOf(r).Username
	go runSSLApply(domain, names, email, user)
	okJSON(w, map[string]any{"job": true, "domain": domain, "names": names},
		"正在申请证书（"+strings.Join(names, "、")+"），页面会显示进度，不用一直等着")
}

// apiSSLRenew 手动续期；force=1 时强制续。
func apiSSLRenew(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		failCode(w, codeForbidden, "客户账号只能看，证书的事交给服务你的人处理")
		return
	}
	id := pathID(r, "id")
	var domain string
	for _, c := range db.Certs {
		if c.ID == id {
			domain = c.Domain
		}
	}
	if domain == "" {
		failCode(w, codeCertNotFound, "证书不存在")
		return
	}
	if !certBelongsTo(r, domain) {
		failCode(w, codeForbidden, "这个证书对应的域名不属于你")
		return
	}
	// 单站点级令牌：只能续绑定站点的证书
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		if bound == "" {
			failCode(w, codeSiteNotFound, "绑定的站点已经不在了，这串令牌没法用")
			return
		}
		if !strings.EqualFold(bound, domain) {
			failCode(w, codeForbidden, "这串令牌只能给它绑定的站点（"+bound+"）续期")
			return
		}
	}
	force := r.URL.Query().Get("force") == "1"
	if !sslJob.begin(domain) {
		failCode(w, codeStateConflict, "已经有一个证书在申请/续期了（"+domain+"），等它完事再来")
		return
	}
	user := sessionOf(r).Username
	go runSSLRenew(domain, force, user)
	okJSON(w, map[string]any{"job": true, "domain": domain}, "正在续期，页面会显示进度")
}

// apiSSLSyncNames 按证书文件里的实际名字改台账。
//
// 26 年 12 月那批证书的台账是照"申请名单"写的：名单里带 www，证书里只有主域名。
// 页面上一直写着"这一张还管 www.xxx"，实际一打开就是证书不对的红页。
// 新签发的已经以文件为准了，老记录得有人愿意按一下才改得过来——
// 读证书文件、写台账，都在这一个动作里，改完回一句人话。
func apiSSLSyncNames(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var c *SSLCert
	for i := range db.Certs {
		if db.Certs[i].ID == id {
			c = &db.Certs[i]
			break
		}
	}
	if c == nil {
		failJSON(w, "这张证书不在台账里，刷新页面看看", 1105)
		return
	}
	actual := readCertDNSNames(c.CertPath)
	if len(actual) == 0 {
		failJSON(w, "证书文件读不出来（可能被删了、或者搬机器时没带过来），台账改不了。到「网站加密锁」重新申请一次证书", 1)
		return
	}
	old := c.Domains
	if len(old) == 0 {
		old = []string{c.Domain}
	}
	miss := missingCertNames(actual, old) // 双向都看：文件里有台账里没有的，也要补上
	if len(missingCertNames(old, actual)) == 0 && len(miss) == 0 {
		okJSON(w, map[string]any{"domains": actual, "note": "台账跟证书文件本来就是一致的，没动"},
			"台账跟证书文件本来就是一致的，没动")
		return
	}
	c.Domains = actual
	db.save()
	db.logOp(sessionOf(r).Username, "按证书文件改台账", c.Domain)
	shown := make([]string, len(actual))
	for i, n := range actual {
		shown[i] = domainDisplay(n)
	}
	msg := "改好了。这张证书实际覆盖 " + strings.Join(shown, "、") + "，台账按这个记"
	if gone := missingCertNames(old, actual); len(gone) > 0 {
		shownGone := make([]string, len(gone))
		for i, n := range gone {
			shownGone[i] = domainDisplay(n)
		}
		msg += "；" + strings.Join(shownGone, "、") + " 证书里没有，拿它打开会提示证书不对，要用就单独申请一张"
	}
	okJSON(w, map[string]any{"domains": actual, "note": msg}, msg)
}
