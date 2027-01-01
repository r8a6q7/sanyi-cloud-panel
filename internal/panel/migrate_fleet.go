// 整机搬迁：旧机器上跑 bt-export.sh，打出来一个包，里面是
//
//	manifest.json
//	sites/<站名>.tar.gz     每个站的网站文件
//	dbs/<库名>.sql.gz       每个库的导出
//	certs/<站名>/*.pem      每个站的证书（有才带）
//
// 这里做的事就是把它一件件落到本机上。底层完全复用单站导入那套
// （importBtSiteAs / importBtDB），不另起炉灶——两条路走同一个落地逻辑，
// 才不会出现"单站导入是好的、整机导入漏了交属主"这种事。
package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// fleetFormat 整机包的格式标记。认这个字段才动手，别的包一律不碰。
const fleetFormat = "sanyi-migrate-1"

// fleetManifest 是 bt-export.sh 写出来的清单。
type fleetManifest struct {
	Format string        `json:"format"`
	From   string        `json:"from"`
	At     string        `json:"at"`
	Sites  []fleetSiteIn `json:"sites"`
	DBs    []fleetDBIn   `json:"dbs"`
}

type fleetSiteIn struct {
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
	Root    string   `json:"root"`
	PHP     string   `json:"php"`
	DBs     []string `json:"dbs"`
	Cert    int      `json:"cert"`
}

type fleetDBIn struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// fleetPreview 给前端看的预览条目。用户在页面上勾哪些、导哪些。
type fleetPreview struct {
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
	PHP     string   `json:"php"`
	DBs     []string `json:"dbs"`
	Cert    bool     `json:"cert"`
	Size    int64    `json:"size"`
}

// readFleetManifest 在解开的包里找 manifest.json。
// 旧面板的包常带一层目录，所以"根目录"和"唯一子目录"两处都找。
func readFleetManifest(xdir string) (*fleetManifest, string, error) {
	cands := []string{xdir}
	if ents, err := os.ReadDir(xdir); err == nil && len(ents) == 1 && ents[0].IsDir() {
		cands = append([]string{filepath.Join(xdir, ents[0].Name())}, cands...)
	}
	for _, d := range cands {
		b, err := os.ReadFile(filepath.Join(d, "manifest.json")) // #nosec G304 -- 路径来自解包目录
		if err != nil {
			continue
		}
		var mf fleetManifest
		if json.Unmarshal(b, &mf) != nil {
			continue
		}
		if mf.Format != fleetFormat {
			continue
		}
		return &mf, d, nil
	}
	return nil, "", fmt.Errorf("包里没有整机清单（manifest.json）")
}

// pickFleetDomain 从站点的域名列表里挑一个能用的当主域名。
// 旧机器的 server_name 里可能写着 _、*、IP、带端口的，这些当域名用会坏事。
func pickFleetDomain(s fleetSiteIn) string {
	for _, d := range s.Domains {
		d = strings.TrimSpace(d)
		if d == "" || d == "_" || strings.Contains(d, "*") {
			continue
		}
		if strings.Contains(d, ":") {
			continue
		}
		if looksLikeDomain(d) || isIPLike(d) {
			return strings.ToLower(d)
		}
	}
	return ""
}

func isIPLike(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 3 {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// fleetNameTaken 这个名字的站是不是已经有了。有就不动，宁可少搬一个，
// 也不能把用户已有的站盖掉。
func fleetNameTaken(name string) bool {
	for _, s := range db.Sites {
		if strings.EqualFold(s.Name, name) {
			return true
		}
	}
	return false
}

// fleetDomainTaken 这个域名是不是已经绑在别的站上了。
// nginx 同域名两个 server 会互相抢，导进来就是个定时炸弹。
func fleetDomainTaken(domain string) bool {
	if domain == "" {
		return false
	}
	for _, s := range db.Sites {
		if strings.EqualFold(s.Domain, domain) {
			return true
		}
		if strings.EqualFold(s.Name, domain) {
			return true
		}
	}
	return false
}

// fleetDBSkip 这个库该不该跳过。台账里有、或者数据库里真有，都跳过：
// 搬家的铁律是"不覆盖"。宁可这个库用户自己手动处理，也不能把现有数据灌乱。
func fleetDBSkip(name string, real map[string]bool) string {
	if fleetDBTaken(name) {
		return "库 " + name + " 本机已经有了，没动它"
	}
	if real != nil && real[name] {
		return "库 " + name + " 在本机数据库里已经存在（可能是以前建的），没动它，也没覆盖"
	}
	return ""
}

func fleetDBTaken(name string) bool {
	for _, d := range db.Dbs {
		if d.External {
			continue
		}
		if strings.EqualFold(d.Name, name) {
			return true
		}
	}
	return false
}

// apiMigrateImportFleet 批量导入整机包。
//
// body: {"token":"...","sites":["a.com","b.com"]}，sites 不传就全导。
// 逐条落，一条失败不影响下一条——用户搬十个站，不能因为第八个站的名
// 不合法，前七个也白导了。
func apiMigrateImportFleet(w http.ResponseWriter, r *http.Request) {
	// 整机导入会往网站目录里放文件，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()
	m := jsonBody(r)
	token := strings.TrimSpace(strVal(m, "token"))
	if token == "" || !safeToken(token) {
		failJSON(w, "导入凭证不对，重新传一次包", 1)
		return
	}
	dir := importDir(token)
	xdir := filepath.Join(dir, "x")
	if _, err := os.Stat(xdir); err != nil {
		failJSON(w, "这个包已经清理掉了（超过 24 小时或重新传过）。重新传一次", 1)
		return
	}
	defer os.RemoveAll(dir)

	mf, mdir, err := readFleetManifest(xdir)
	if err != nil {
		failJSON(w, "这个包不是整机迁移包："+err.Error(), 1)
		return
	}

	want := map[string]bool{}
	if v, ok := m["sites"].([]any); ok {
		for _, it := range v {
			if s, ok2 := it.(string); ok2 && strings.TrimSpace(s) != "" {
				want[strings.TrimSpace(s)] = true
			}
		}
	}

	type oneResult struct {
		Name   string `json:"name"`
		Domain string `json:"domain"`
		OK     bool   `json:"ok"`
		Msg    string `json:"msg"`
	}
	var results []oneResult
	okN, skipN, failN := 0, 0, 0
	add := func(name, domain string, ok bool, msg string) {
		results = append(results, oneResult{Name: name, Domain: domain, OK: ok, Msg: msg})
		if ok {
			okN++
		} else if strings.HasPrefix(msg, "跳过") {
			skipN++
		} else {
			failN++
		}
	}

	for _, s := range mf.Sites {
		name := strings.TrimSpace(s.Name)
		if !safeToken(name) {
			add(name, "", false, "跳过：站名不合法（只能用字母、数字、点、横线、下划线）")
			continue
		}
		if len(want) > 0 && !want[name] {
			continue
		}
		if fleetNameTaken(name) {
			add(name, "", false, "跳过：本机已经有一个叫 "+name+" 的站了，没动它")
			continue
		}
		domain := pickFleetDomain(s)
		if fleetDomainTaken(domain) {
			add(name, domain, false, "跳过：域名 "+domain+" 已经绑在别的站上了，先处理掉那个再来")
			continue
		}

		// 解站点包：包在 sites/<站名>.tar.gz，解到 work/<站名>
		pkg := filepath.Join(mdir, "sites", name+".tar.gz")
		work := filepath.Join(dir, "work", name)
		if err := os.MkdirAll(work, 0o700); err != nil {
			add(name, domain, false, "临时目录建不起来，看磁盘")
			continue
		}
		if _, err := os.Stat(pkg); err == nil {
			if _, err := extractAny(pkg, strings.ToLower(filepath.Base(pkg)), work); err != nil {
				_ = os.RemoveAll(work)
				add(name, domain, false, "站点包解不开："+err.Error())
				continue
			}
		} else {
			add(name, domain, false, "包里没有这个站的网站文件（只有清单里写了）")
			continue
		}

		msg := importBtSiteAs(work, name, domain)
		if strings.Contains(msg, "没建起来") || strings.Contains(msg, "失败") || strings.Contains(msg, "没拷完") {
			add(name, domain, false, msg)
			_ = os.RemoveAll(work)
			continue
		}

		// 这个站带的库。先拉一次真实库列表：台账可能没登记，但库在数据库里是真有的，
		// 那种情况直接跳过，别走到"库名已存在"再报错——用户会以为搬家失败了。
		realDbs, _ := realDatabaseNames()
		dbMsgs := []string{}
		for _, dbn := range s.DBs {
			dbn = strings.TrimSpace(dbn)
			if dbn == "" {
				continue
			}
			if !validDbIdent(dbn) {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 名字不合法，没导")
				continue
			}
			if why := fleetDBSkip(dbn, realDbs); why != "" {
				dbMsgs = append(dbMsgs, why)
				continue
			}
			gz := filepath.Join(mdir, "dbs", dbn+".sql.gz")
			if _, err := os.Stat(gz); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 的数据没在包里，跳过")
				continue
			}
			dbwork := filepath.Join(dir, "dbwork", dbn)
			if err := os.MkdirAll(dbwork, 0o700); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 临时目录建不起来")
				continue
			}
			plain := filepath.Join(dbwork, dbn+".sql")
			if err := gunzipFile(gz, plain); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 解压失败："+err.Error())
				continue
			}
			if _, err := importBtDB(dbwork, dbn); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 没导进去："+err.Error())
				continue
			}
			dbMsgs = append(dbMsgs, "库 "+dbn+" 导好了")
		}

		// 这个站的证书
		if s.Cert == 1 && domain != "" {
			if msg, err := importBtCert(filepath.Join(mdir, "certs", name), domain); err != nil {
				dbMsgs = append(dbMsgs, "证书没装上："+err.Error())
			} else {
				dbMsgs = append(dbMsgs, msg)
			}
		}

		full := msg
		if len(dbMsgs) > 0 {
			full += "；" + strings.Join(dbMsgs, "；")
		}
		add(name, domain, true, full)
		_ = os.RemoveAll(work)
	}

	summary := fmt.Sprintf("搬完：成功 %d 个，跳过 %d 个，失败 %d 个", okN, skipN, failN)
	okJSON(w, map[string]any{"results": results, "ok": okN, "skipped": skipN, "failed": failN, "summary": summary}, summary)
}

// importBtCert 把旧机器带过来的证书装上。
//
// 目录里可能是旧面板的 privkey.pem + fullchain.pem，也可能是别的面板的
// key.pem + cert.pem，几种常见名字都认。装之前照样验一遍：
// 解析得了、私钥能和证书对上，才写进台账并重发 nginx——一对错的证书
// 会让整台机器的 nginx 起不来，不能先装上再说。
func importBtCert(srcDir, domain string) (string, error) {
	readFirst := func(names ...string) string {
		for _, n := range names {
			p := filepath.Join(srcDir, n)
			fi, err := os.Stat(p)
			if err != nil || fi.Size() == 0 {
				continue
			}
			b, err := os.ReadFile(p) // #nosec G304 -- 路径来自解包目录
			if err == nil && len(b) > 0 {
				return string(b)
			}
		}
		return ""
	}
	certPEM := readFirst("fullchain.pem", "cert.pem", "domain.crt")
	keyPEM := readFirst("privkey.pem", "key.pem", "domain.key")
	if certPEM == "" || keyPEM == "" {
		return "", fmt.Errorf("包里缺证书或私钥文件")
	}

	dir := sslDirFor(domain)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("证书目录建不起来")
	}
	cp := filepath.Join(dir, "fullchain.pem")
	kp := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cp, []byte(certPEM+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("证书写不进去")
	}
	if err := os.WriteFile(kp, []byte(keyPEM+"\n"), 0o600); err != nil {
		_ = os.Remove(cp)
		return "", fmt.Errorf("私钥写不进去")
	}
	issuer, vf, vt, err := readCertMeta(cp)
	if err != nil {
		_ = os.Remove(cp)
		_ = os.Remove(kp)
		return "", fmt.Errorf("这段内容不是有效证书：%s", err.Error())
	}
	if why := certKeyMatch(cp, kp); why != "" {
		_ = os.Remove(cp)
		_ = os.Remove(kp)
		return "", fmt.Errorf("%s", why)
	}

	// 旧面板那边申请的证书通常一张管 www + 裸域两个名字，
	// 名单要照证书文件里的 SAN 记下来，不然绑 www 的站搬过来 https 就哑了。
	names := readCertDNSNames(cp)

	// 同一域名之前登记过证书的话，更新那一条，不要堆两条
	updated := false
	for i := range db.Certs {
		if strings.EqualFold(db.Certs[i].Domain, domain) {
			db.Certs[i].Issuer = issuer
			db.Certs[i].ValidFrom = vf
			db.Certs[i].ValidTo = vt
			db.Certs[i].Status = "valid"
			db.Certs[i].CertPath = cp
			db.Certs[i].KeyPath = kp
			db.Certs[i].Domains = names
			db.Certs[i].Remark = "从旧面板整机包导入"
			db.Certs[i].CreatedAt = now()
			updated = true
			break
		}
	}
	if !updated {
		db.Certs = append(db.Certs, SSLCert{
			ID: db.next("ssl_certs"), Domain: domain, Domains: names, Issuer: issuer,
			ValidFrom: vf, ValidTo: vt, Status: "valid",
			CertPath: cp, KeyPath: kp, Remark: "从旧面板整机包导入", CreatedAt: now(),
		})
	}
	db.save()
	var refreshErr error
	for _, n := range append([]string{domain}, names...) {
		if e := refreshSiteConfsForDomain(n); e != nil && refreshErr == nil {
			refreshErr = e
		}
	}
	if refreshErr != nil {
		return "证书装好了，但站点配置重发失败（" + refreshErr.Error() + "），去「我的网站」把这个站保存一次就接上了", nil
	}
	return "证书装好了", nil
}
