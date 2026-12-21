// 备份范围：全量，或按「网站 / 数据库 / 计划任务」三组自己挑。
// 挑选时按单向依赖补全——选了网站，就把它的库、证书、nginx 配置、
// 跑它目录的计划任务一起带上，因为这些离了站点就是一堆没用的散件。
// 反向不补：只勾库、只勾任务都是合法用法（只想搬数据、只想搬跑批）。
package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// backupPlan 一次备份要带的东西（已经解析、去过重）。
type backupPlan struct {
	All   bool
	Sites []Site
	Dbs   []Database
	Crons []CronJob
	Certs []SSLCert
	// ExtSkipped 记下这个包故意没收的外部库。
	// 外部库在别人的机器上，本机 dump 不出来——真塞进清单，
	// mariadb-dump 会因为「本机没这个库」直接失败，整份备份跟着作废。
	ExtSkipped []string
}

// backupManifest 备份包里的清单。导入前先读它，缺什么当场说清楚，
// 不用等到解压完才发现「这个包里没有库」。
type backupManifest struct {
	CreatedAt    string         `json:"created_at"`
	PanelVersion string         `json:"panel_version"`
	Kind         string         `json:"kind"` // full 全量 / selective 自选
	Sites        []manifestSite `json:"sites"`
	Databases    []manifestDB   `json:"databases"`
	Crons        []manifestCron `json:"crons"`
	Certs        []manifestCert `json:"certs"`
	Notes        []string       `json:"notes"`
}

type manifestSite struct {
	Name     string `json:"name"`
	Domain   string `json:"domain"`
	RootPath string `json:"root_path"`
	Port     int    `json:"port"`
	PHP      int    `json:"php_enabled"`
	// PHPVersion 决定导过去的站跑哪个 PHP。缺了它，新机只能瞎猜一个版本，
	// 老站（比如 7.4 写的程序）落到 8.3 上就是白屏。
	PHPVersion string `json:"php_version"`
	Remark     string `json:"remark"`
	// DocSub 网站根相对站点目录的那一段（框架站是 "public"，普通站为空）。
	//
	// 只能存相对路径：清单是跨机器搬的，存绝对路径导到另一台机器上
	// 就指到一个不存在的地方，站直接 404。
	DocSub string `json:"doc_sub,omitempty"`
	// 站点自己的两个开关也带走：整站搬到新机器，结果 https 强制和
	// 「让 www 当主地址」都回到默认，站长打开一看就是"搬丢了"。
	// 用 omitempty，老面板读新包、新面板读老包都不出事。
	ForceHTTPS int `json:"force_https,omitempty"`
	PreferWWW  int `json:"prefer_www,omitempty"`
}

type manifestDB struct {
	Name     string `json:"name"`
	Account  string `json:"account"`
	Password string `json:"password"`
	Charset  string `json:"charset"`
	SiteName string `json:"site_name"`
}

type manifestCron struct {
	Name    string `json:"name"`
	Timing  string `json:"timing"`
	Command string `json:"command"`
	Status  int    `json:"status"`
}

type manifestCert struct {
	Domain  string `json:"domain"`
	Issuer  string `json:"issuer"`
	ValidTo string `json:"valid_to"`
	HasKey  bool   `json:"has_key"`
}

// siteRoot 站点目录，台账里没写就用站点名兜底。
// docSubOf 网站根相对站点目录的那一段，给备份清单用。
//
// 存相对而不是绝对：清单要能跨机器用。根不在站点目录里面的（手改过数据、
// 或者从别处接过来的）就当没有，导入时退回站点目录，至少不会指到别处去。
func docSubOf(s Site) string {
	dr := strings.TrimSpace(s.DocRoot)
	if dr == "" {
		return ""
	}
	root := siteRoot(s)
	rel, err := filepath.Rel(root, dr)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return rel
}

func siteRoot(s Site) string {
	if strings.TrimSpace(s.RootPath) != "" {
		return s.RootPath
	}
	return filepath.Join(NginxWebRoot, s.Name)
}

// parseBackupPlan 解析前端提交的选择。
// 三个组都不传 = 全量，保持老行为，别让人点「备份」备份了个空包。
func parseBackupPlan(m map[string]any) (*backupPlan, string) {
	siteNames := strList(m, "sites")
	dbNames := strList(m, "dbs")
	cronIDs := intList(m, "crons")

	p := &backupPlan{}
	if strVal(m, "all") == "1" || (len(siteNames) == 0 && len(dbNames) == 0 && len(cronIDs) == 0) {
		p.All = true
		p.Sites = append([]Site(nil), db.Sites...)
		for _, d := range db.Dbs {
			if d.External {
				// 本机没有这个库，dump 不出来；记一笔，包说明里要讲清楚
				p.ExtSkipped = append(p.ExtSkipped, d.Name)
				continue
			}
			p.Dbs = append(p.Dbs, d)
		}
		p.Crons = append([]CronJob(nil), db.Crons...)
		p.Certs = append([]SSLCert(nil), db.Certs...)
		return p, ""
	}

	wantSite := map[string]bool{}
	for _, n := range siteNames {
		wantSite[n] = true
	}
	for _, s := range db.Sites {
		if wantSite[s.Name] {
			p.Sites = append(p.Sites, s)
		}
	}
	if len(p.Sites) != len(siteNames) {
		return nil, "选的网站有的已经不在了，刷新页面重新选"
	}

	// 站点带库：站点名对上就算，这类库是站点的命根子
	dbSet := map[string]bool{}
	for _, s := range p.Sites {
		for _, d := range db.Dbs {
			// 外部库在本机上没有对应文件，塞进备份清单只会在打包时炸
			if d.External {
				continue
			}
			if d.SiteName == s.Name {
				dbSet[d.Name] = true
			}
		}
	}
	// 手选的库
	for _, n := range dbNames {
		dbSet[n] = true
	}
	for _, d := range db.Dbs {
		if d.External {
			continue
		}
		if dbSet[d.Name] {
			p.Dbs = append(p.Dbs, d)
		}
	}

	// 站点带证书：按域名匹配，忽略大小写和 www.
	certSeen := map[string]bool{}
	for _, c := range db.Certs {
		for _, s := range p.Sites {
			if sameDomain(c.Domain, s.Domain) {
				if !certSeen[c.Domain] {
					certSeen[c.Domain] = true
					p.Certs = append(p.Certs, c)
				}
			}
		}
	}

	// 计划任务：手选的，加上命令里跑这个站目录的
	cronSet := map[int]bool{}
	for _, id := range cronIDs {
		cronSet[id] = true
	}
	for _, j := range db.Crons {
		if cronSet[j.ID] {
			continue
		}
		for _, s := range p.Sites {
			root := strings.TrimSuffix(siteRoot(s), "/")
			if root != "" && strings.Contains(j.Command, root) {
				cronSet[j.ID] = true
				break
			}
		}
	}
	for _, j := range db.Crons {
		if cronSet[j.ID] {
			p.Crons = append(p.Crons, j)
		}
	}

	if len(p.Sites) == 0 && len(p.Dbs) == 0 && len(p.Crons) == 0 {
		return nil, "一个都没选，勾上要比备的东西再点备份"
	}
	return p, ""
}

// entries 把计划摊成打包清单，同时生成 manifest。
// 自选包不塞 store.json：整份台账盖回去会把没选的站也一起回滚，是灾难。
func (p *backupPlan) entries() ([]archiveEntry, *backupManifest, error) {
	entries := []archiveEntry{}
	man := &backupManifest{
		CreatedAt:    now(),
		PanelVersion: PanelVersion,
		Sites:        []manifestSite{},
		Databases:    []manifestDB{},
		Crons:        []manifestCron{},
		Certs:        []manifestCert{},
	}
	if p.All {
		man.Kind = "full"
		man.Notes = append(man.Notes, "全量备份：含面板台账、全部网站、全部库、全部站点配置和证书")
		if len(p.ExtSkipped) > 0 {
			man.Notes = append(man.Notes, "外部数据库 "+strings.Join(p.ExtSkipped, "、")+
				" 没进这个包——它们在你连的那台机器上，备份要去那边做")
		}
	} else {
		man.Kind = "selective"
		man.Notes = append(man.Notes, "自选备份：只含你勾选的内容，不含面板台账（导入时按清单补建；在本机恢复时站还在就就地盖回去）")
	}

	seen := map[string]bool{}
	add := func(path, name string) {
		if seen[name] {
			return
		}
		if _, err := os.Lstat(path); err != nil {
			return
		}
		seen[name] = true
		entries = append(entries, archiveEntry{path, name})
	}

	// 1) 网站目录
	for _, s := range p.Sites {
		root := siteRoot(s)
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			continue
		}
		add(root, "files/"+s.Name)
		man.Sites = append(man.Sites, manifestSite{
			Name: s.Name, Domain: s.Domain, RootPath: root,
			Port: s.Port, PHP: s.PHPEnabled, PHPVersion: s.PHPVersion, Remark: s.Remark,
			DocSub: docSubOf(s), ForceHTTPS: s.ForceHTTPS, PreferWWW: s.PreferWWW,
		})
	}

	// 2) 数据库导出
	if len(p.Dbs) > 0 {
		sqlDir := filepath.Join(DataDir, "tmp-sql")
		_ = os.RemoveAll(sqlDir)
		if err := os.MkdirAll(sqlDir, 0o700); err != nil {
			return nil, nil, err
		}
		for _, rec := range p.Dbs {
			sqlFile := filepath.Join(sqlDir, rec.Name+".sql")
			if err := dumpDatabase(rec, sqlFile); err != nil {
				return nil, nil, err
			}
			entries = append(entries, archiveEntry{sqlFile, "sql/" + rec.Name + ".sql"})
			man.Databases = append(man.Databases, manifestDB{
				Name: rec.Name, Account: rec.Account, Password: rec.Password,
				Charset: rec.Charset, SiteName: rec.SiteName,
			})
		}
	}

	// 3) 站点配置：没有它，文件搬过去也跑不起来
	for _, s := range p.Sites {
		add(systemNginxConf(s.Name), "nginx/"+s.Name+".conf")
	}

	// 4) 证书（含私钥）
	for _, c := range p.Certs {
		hasKey := false
		if strings.TrimSpace(c.CertPath) != "" {
			add(c.CertPath, "ssl/"+safeFileBase(c.Domain)+".crt")
		}
		if strings.TrimSpace(c.KeyPath) != "" {
			if _, err := os.Lstat(c.KeyPath); err == nil {
				hasKey = true
				add(c.KeyPath, "ssl/"+safeFileBase(c.Domain)+".key")
			}
		}
		man.Certs = append(man.Certs, manifestCert{
			Domain: c.Domain, Issuer: c.Issuer, ValidTo: c.ValidTo, HasKey: hasKey,
		})
	}

	// 5) 计划任务只进清单（不落地成文件）
	for _, j := range p.Crons {
		man.Crons = append(man.Crons, manifestCron{
			Name: j.Name, Timing: j.Timing, Command: j.Command, Status: j.Status,
		})
	}

	// 6) 全量包才带台账
	if p.All {
		if _, err := os.Lstat(DBPath); err == nil {
			add(DBPath, "store/store.json")
		}
	}

	// 7) 清单本身
	manDir := filepath.Join(DataDir, "tmp-manifest")
	_ = os.RemoveAll(manDir)
	if err := os.MkdirAll(manDir, 0o700); err != nil {
		return nil, nil, err
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	manFile := filepath.Join(manDir, "manifest.json")
	if err := os.WriteFile(manFile, raw, 0o600); err != nil {
		return nil, nil, err
	}
	entries = append(entries, archiveEntry{manFile, "manifest.json"})
	return entries, man, nil
}

// scopeDesc 一句话说清这个包带了什么，写进备份列表
func (p *backupPlan) scopeDesc() string {
	if p.All {
		s := "全量：" + itoa(len(p.Sites)) + " 个网站、" + itoa(len(p.Dbs)) + " 个库"
		if len(p.ExtSkipped) > 0 {
			s += "（" + itoa(len(p.ExtSkipped)) + " 个外部库不在包里）"
		}
		return s
	}
	parts := []string{}
	if len(p.Sites) > 0 {
		parts = append(parts, itoa(len(p.Sites))+" 个网站")
	}
	if len(p.Dbs) > 0 {
		parts = append(parts, itoa(len(p.Dbs))+" 个库")
	}
	if len(p.Crons) > 0 {
		parts = append(parts, itoa(len(p.Crons))+" 个任务")
	}
	return "自选：" + strings.Join(parts, "、")
}

// safeFileBase 域名当文件名用：去掉路径分隔符，防止写出目录
func safeFileBase(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "..", "_")
	if s == "" {
		s = "cert"
	}
	return s
}

// backupOptions 给前端：哪些东西可以勾，每个网站自带什么
func apiBackupOptions(w http.ResponseWriter, r *http.Request) {
	sites := []map[string]any{}
	for _, s := range db.Sites {
		dbN, certN, cronN := 0, 0, 0
		for _, d := range db.Dbs {
			if d.External {
				continue
			}
			if d.SiteName == s.Name {
				dbN++
			}
		}
		for _, c := range db.Certs {
			if sameDomain(c.Domain, s.Domain) {
				certN++
			}
		}
		root := strings.TrimSuffix(siteRoot(s), "/")
		for _, j := range db.Crons {
			if root != "" && strings.Contains(j.Command, root) {
				cronN++
			}
		}
		sites = append(sites, map[string]any{
			"name": s.Name, "domain": s.Domain, "detail": root,
			"db_count": dbN, "cert_count": certN, "cron_count": cronN,
		})
	}
	dbs := []map[string]any{}
	for _, d := range db.Dbs {
		// 外部库不列进备份勾选：选了也备不了，让人白高兴一场比不显示更糟
		if d.External {
			continue
		}
		dbs = append(dbs, map[string]any{
			"name": d.Name, "site_name": d.SiteName, "size": d.Size,
		})
	}
	crons := []map[string]any{}
	for _, j := range db.Crons {
		crons = append(crons, map[string]any{
			"id": j.ID, "name": j.Name, "timing": j.Timing,
			"command": j.Command, "status": j.Status,
		})
	}
	sort.Slice(dbs, func(i, k int) bool { return dbs[i]["name"].(string) < dbs[k]["name"].(string) })
	okJSON(w, map[string]any{
		"sites": sites, "databases": dbs, "crons": crons,
		"notes": []string{
			"勾了网站，它自己的库、证书、站点配置、跑它目录的计划任务会自动带上，不用再勾一遍",
			"只勾库或只勾任务也可以：那就是只想搬数据、只搬跑批",
			"备份包里会有证书私钥和库密码，别放网盘、别发群里",
		},
	}, "")
}

// strList 从 JSON 取字符串数组，容忍单值和缺省
func strList(m map[string]any, key string) []string {
	out := []string{}
	raw, ok := m[key]
	if !ok || raw == nil {
		return out
	}
	switch v := raw.(type) {
	case []any:
		for _, it := range v {
			s := strings.TrimSpace(strVal(map[string]any{"x": it}, "x"))
			if s != "" {
				out = append(out, s)
			}
		}
	case string:
		s := strings.TrimSpace(v)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// intList 同上，取整数数组
func intList(m map[string]any, key string) []int {
	out := []int{}
	raw, ok := m[key]
	if !ok || raw == nil {
		return out
	}
	switch v := raw.(type) {
	case []any:
		for _, it := range v {
			if n := intFromAny(it, -1); n >= 0 {
				out = append(out, n)
			}
		}
	case float64:
		out = append(out, int(v))
	}
	return out
}
