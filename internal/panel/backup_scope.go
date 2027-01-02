// 备份范围：全量，或按「网站 / 数据库 / 计划任务」三组自己挑。
// 挑选时按单向依赖补全——选了网站，就把它的库、证书、nginx 配置、
// 跑它目录的计划任务一起带上，因为这些离了站点就是一堆没用的散件。
// 反向不补：只勾库、只勾任务都是合法用法（只想搬数据、只想搬跑批）。
package panel

import (
	"encoding/json"
	"fmt"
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
	// Apps 反代托管的应用。以前这里没有它——真机上验过：建了应用、做全量备份，
	// 包检查结果只有站点，应用一点痕迹都没有。换台机器恢复，应用就全没了，
	// 只能照着记忆一个个重建。应用带两样：清单里那一条台账，和它的程序目录。
	Apps []App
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
	Apps         []manifestApp  `json:"apps,omitempty"`
	Notes        []string       `json:"notes"`
}

// manifestApp 一条反代应用。只存"怎么重建"，不存 systemd 单元原文——
// 单元里的内存上限是按本机内存和已有应用重新分摊算的，照抄过来就是错的。
type manifestApp struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Domain  string `json:"domain"`
	Path    string `json:"path"`
	Target  string `json:"target"`
	Run     string `json:"run,omitempty"`
	Command string `json:"command,omitempty"`
	// WorkDir 原机器上的工作目录，原样记。恢复时按本机网站目录重新定位，
	// 定位不到（比如原机 /opt 下）就照这个路径建。
	WorkDir string `json:"workdir,omitempty"`
	// FilesSub 程序目录在包里的位置，空 = 包里没带文件（目录不在网站目录下，
	// 或者目录本来就不存在）。带了的才用。
	FilesSub string `json:"files_sub,omitempty"`
	// HasFiles 冗余标记，方便人看清单就知道这个包带没带程序文件。
	HasFiles bool `json:"has_files,omitempty"`
	// WebSub 工作目录相对原机网站目录的那一段，恢复时用来在新机重新定位。
	WebSub string `json:"web_sub,omitempty"`
	// Db 这条应用连的库（库名）。库里的数据在 sql/ 那份 dump 里，不在应用目录里；
	// 记着这一条，新机器上才能说清「先把这个库恢复出来，应用才连得上」。
	Db string `json:"db,omitempty"`

	// 下面几条只在 Kind == "container" 时有意义。容器型应用没有程序目录，
	// 一条应用就是「哪个镜像 + 容器里听哪个端口 + 挂了什么卷 + 什么环境变量」。
	// 不记下来，包搬到新机器只能得到一条反代还在、后面没人听的空应用。
	Image   string   `json:"image,omitempty"`
	CtrPort int      `json:"ctr_port,omitempty"`
	Volumes []string `json:"volumes,omitempty"`
	Env     []string `json:"env,omitempty"`
	MemMB   int      `json:"mem_mb,omitempty"`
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
	// Adv 进阶三项也带走：防盗链、限速、响应头都是这个站对外怎么表现的一部分，
	// 搬完新机器上没了，站长只会说搬丢了。老包没这一段 → 零值 → 什么都不加。
	Adv SiteAdv `json:"adv,omitempty"`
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

// appDir 应用的程序目录：台账里写了工作目录就用它，没写就按网站目录下的同名子目录算。
// 后者是约定俗成的放法（建站/apps 页面上也是这么提示的），能对上就带上。
func appDir(a App) string {
	if strings.TrimSpace(a.WorkDir) != "" {
		return a.WorkDir
	}
	return filepath.Join(NginxWebRoot, a.Name)
}

// appPackDir 应用目录在包里的名字。
// 加 app- 前缀是因为站点目录在包里就叫站点名，不加前缀万一同名，解包时两份文件会往一处落。
func appPackDir(name string) string { return appPrefixForPack + name }

// appPrefixForPack 包内应用目录的前缀，单独提出来是因为恢复那边也要按它找目录。
const appPrefixForPack = "app-"

// appFilesSub 应用的程序目录要不要进包、进包叫什么、相对网站目录是哪一段。
//
// 只带落在网站目录里面的：那是面板自己管的地方。别的（/home /opt /srv）只记台账，
// 目录留给用户自己拷——把家目录整个打进备份包，体积和隐私都不对。
// webSub 是相对网站目录的段，恢复时按新机器自己的网站目录重新定位：
// 存绝对路径跨机器就没用了。
func appFilesSub(a App) (dir, sub, webSub string) {
	dir = appDir(a)
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return dir, "", ""
	}
	base, err := filepath.Abs(NginxWebRoot)
	if err != nil {
		return dir, "", ""
	}
	ad, err := filepath.Abs(dir)
	if err != nil {
		return dir, "", ""
	}
	rel, err := filepath.Rel(base, ad)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return dir, "", ""
	}
	return dir, "files/" + appPackDir(a.Name), filepath.ToSlash(rel)
}

// parseBackupPlan 解析前端提交的选择。
// 三个组都不传 = 全量，保持老行为，别让人点「备份」备份了个空包。
func parseBackupPlan(m map[string]any) (*backupPlan, string) {
	siteNames := strList(m, "sites")
	dbNames := strList(m, "dbs")
	cronIDs := intList(m, "crons")
	appNames := strList(m, "apps")

	p := &backupPlan{}
	if strVal(m, "all") == "1" || (len(siteNames) == 0 && len(dbNames) == 0 && len(cronIDs) == 0 && len(appNames) == 0) {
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
		p.Apps = append([]App(nil), db.Apps...)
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

	// 应用：手选。不跟着站点自动带——站点和应用是两套东西，
	// 自动带会让人以为"备份了站点就顺带备份了应用"，其实应用的程序目录
	// 完全可能在别处，带不到就是假的安心。
	appSeen := map[string]bool{}
	for _, n := range appNames {
		found := false
		for _, a := range db.Apps {
			if a.Name != n {
				continue
			}
			found = true
			if !appSeen[n] {
				appSeen[n] = true
				p.Apps = append(p.Apps, a)
			}
			break
		}
		if !found {
			return nil, "选的应用「" + n + "」已经不在了，刷新页面重新选"
		}
	}

	if len(p.Sites) == 0 && len(p.Dbs) == 0 && len(p.Crons) == 0 && len(p.Apps) == 0 {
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
		Apps:         []manifestApp{},
	}
	if p.All {
		man.Kind = "full"
		man.Notes = append(man.Notes, "全量备份：含面板台账、全部网站、全部应用、全部库、全部站点配置和证书")
		if len(p.ExtSkipped) > 0 {
			man.Notes = append(man.Notes, "外部数据库 "+strings.Join(p.ExtSkipped, "、")+
				" 没进这个包——它们在你连的那台机器上，备份要去那边做")
		}
	} else {
		man.Kind = "selective"
		man.Notes = append(man.Notes, "自选备份：只含你勾选的内容，不含面板台账（导入时按清单补建；在本机恢复时站还在就就地盖回去，应用同此）")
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
	//
	// 目录不在的站不能静默跳过：自选备份里用户点的就是它，跳过会生成一个
	// "备份成功、站里一个文件都没有"的包，等到真出事要恢复才发现是空的。
	// 全量备份不一样——不能因为一个站的目录丢了就整份备不成，跳过但写进说明。
	missingSites := []string{}
	for _, s := range p.Sites {
		root := siteRoot(s)
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			missingSites = append(missingSites, s.Name)
			continue
		}
		add(root, "files/"+s.Name)
		man.Sites = append(man.Sites, manifestSite{
			Name: s.Name, Domain: s.Domain, RootPath: root,
			Port: s.Port, PHP: s.PHPEnabled, PHPVersion: s.PHPVersion, Remark: s.Remark,
			DocSub: docSubOf(s), ForceHTTPS: s.ForceHTTPS, PreferWWW: s.PreferWWW, Adv: s.Adv,
		})
	}

	if len(missingSites) > 0 {
		if !p.All {
			return nil, nil, fmt.Errorf("这几个站的目录在服务器上已经不在了：%s。"+
				"先回「我的网站」给它们补一个空目录（或者把不要的站删掉）再来备份——不然备出来的是个空包",
				strings.Join(missingSites, "、"))
		}
		man.Notes = append(man.Notes, "这些站的目录在服务器上已经不在了，没进这个包："+
			strings.Join(missingSites, "、"))
	}

	// 2) 应用：程序目录（只带网站目录里的）+ 台账那一条
	//
	// 为什么不带 /home /opt /srv 里的程序目录：那是用户自己的地盘，
	// 整个家目录可能好几个 G，还夹着 .ssh、.cache 这些不该出现在备份包里的东西。
	// 这几种情况台账照记，包说明里写清楚"程序文件没带、在新机器上要自己拷"——
	// 说清楚比假装带全了强。
	//
	// systemd 单元也不带：单元里的内存上限是按这台机器的内存和已有应用重新分摊算的，
	// 照抄到新机器上是错的，恢复时按新机器重算重装。
	appNoFiles := []string{}
	appCtrData := []string{}
	for _, a := range p.Apps {
		m := manifestApp{
			Name: a.Name, Kind: a.Kind, Domain: a.Domain, Path: a.Path,
			Target: a.Target, Run: a.Run, Command: a.Command, WorkDir: a.WorkDir, Db: a.Db,
		}
		// 容器型：没有程序目录可打包，要记的是"怎么把容器重新跑起来"。
		// 卷里的数据（常常就是这应用的数据库文件）不打包——可能几个 G，
		// 而且那是用户程序自己的数据目录；记下卷的路径，新机器上把目录建好、
		// 数据自己带过去，比塞进备份包里强。
		if a.Kind == appCtrKind {
			m.Image = a.Image
			m.CtrPort = a.CtrPort
			m.MemMB = a.MemMB
			m.Volumes = append([]string(nil), a.Volumes...)
			m.Env = append([]string(nil), a.Env...)
			if len(a.Volumes) > 0 {
				hosts := make([]string, 0, len(a.Volumes))
				for _, v := range a.Volumes {
					hosts = append(hosts, strings.SplitN(v, ":", 2)[0])
				}
				appCtrData = append(appCtrData, a.Name+"（"+strings.Join(hosts, "、")+"）")
			}
			man.Apps = append(man.Apps, m)
			continue
		}
		if dir, sub, webSub := appFilesSub(a); sub != "" {
			add(dir, sub)
			m.FilesSub = sub
			m.HasFiles = true
			m.WebSub = webSub
		} else if a.WorkDir != "" {
			appNoFiles = append(appNoFiles, a.Name+"（"+a.WorkDir+"）")
		}
		man.Apps = append(man.Apps, m)
	}
	if len(appNoFiles) > 0 {
		man.Notes = append(man.Notes, "这些应用的程序文件没进包，新机器上要自己拷过去："+
			strings.Join(appNoFiles, "、")+"。台账（域名、端口、启动命令）在清单里，恢复时照样重建")
	}
	if len(appCtrData) > 0 {
		man.Notes = append(man.Notes, "这些容器应用的数据目录没进包，新机器上目录会建好，数据要自己拷过去："+
			strings.Join(appCtrData, "、")+"。镜像、端口、卷、环境变量都在清单里，恢复时容器自动重建")
	}

	// 3) 数据库导出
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
		if len(p.Apps) > 0 {
			s += "、" + itoa(len(p.Apps)) + " 个应用"
		}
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
	if len(p.Apps) > 0 {
		parts = append(parts, itoa(len(p.Apps))+" 个应用")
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
	apps := []map[string]any{}
	for _, a := range db.Apps {
		dir, sub, _ := appFilesSub(a)
		apps = append(apps, map[string]any{
			"name": a.Name, "domain": a.Domain, "target": a.Target,
			"run": a.Run, "detail": dir, "with_files": sub != "",
		})
	}
	sort.Slice(dbs, func(i, k int) bool { return dbs[i]["name"].(string) < dbs[k]["name"].(string) })
	okJSON(w, map[string]any{
		"sites": sites, "databases": dbs, "crons": crons, "apps": apps,
		"notes": []string{
			"勾了网站，它自己的库、证书、站点配置、跑它目录的计划任务会自动带上，不用再勾一遍",
			"只勾库或只勾任务也可以：那就是只想搬数据、只搬跑批",
			"勾了应用会带上它的域名、端口、启动命令和程序目录（程序放在网站目录里的才带得走）；守护服务的配置恢复时按新机器重算",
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

// backupArchivePath 把台账里的备份文件名拼成落盘路径，顺带把名字复核一遍。
//
// 为什么要复核：台账里的 Filename 不是面板现写的——整站备份恢复会把整份台账
// 换成包里的那一份，包是外部给的，里面的 Filename 完全可以是
// "../../etc/cron.d/x"。这种名字一路拼进 backupsDir，就是一次路径穿越：
// 能读、能删、能拿 mariaDB dump 往系统目录写文件。
//
// 规矩：名字必须本来就是纯文件名（洗一遍还等于原样），拼出来必须落在备份目录里。
// 不满足就当"这个文件不存在"——宁可让人看不到一条记录，也不能让路径跑出去。
func backupArchivePath(name string) (string, bool) {
	dir := filepath.Clean(backupsDir())
	raw := strings.TrimSpace(name)
	if raw == "" {
		return "", false
	}
	base := safeFileBase(raw)
	if base != raw {
		return "", false
	}
	p := filepath.Join(dir, base)
	if !withinDir(p, dir) {
		return "", false
	}
	return p, true
}

// sanitizeRestoredLedger 整站恢复把台账整份换成了包里那一份，而包是外部给的：
// 备份记录的文件名、被纳管库的名字都可能写着 "../.."。这两个字段后面都会被
// 拼进路径（备份目录、库备份目录），所以换回台账的当场就过一遍筛子：
//   - 备份记录的文件名不合法 → 丢掉这条记录（那个文件本来也不在备份目录里）；
//   - 库名不合法 → 不纳管（面板所有库操作本就只认 [a-z][a-z0-9_]）；
//   - 计划指向的库名不合法或者库没纳管 → 停用，别让它每分钟去拼一次路径。
func sanitizeRestoredLedger() (dropBak, dropDB, stopPlan int) {
	keepBak := make([]BackupItem, 0, len(db.Backups))
	for _, b := range db.Backups {
		if _, ok := backupArchivePath(b.Filename); ok {
			keepBak = append(keepBak, b)
			continue
		}
		dropBak++
	}
	db.Backups = keepBak

	keepDB := make([]Database, 0, len(db.Dbs))
	for _, x := range db.Dbs {
		if x.External || validDbIdent(x.Name) {
			keepDB = append(keepDB, x)
			continue
		}
		dropDB++
	}
	db.Dbs = keepDB

	for i := range db.DBBackupPlans {
		p := &db.DBBackupPlans[i]
		if !validDbIdent(p.DBName) {
			p.Enabled = 0
			p.LastErr = "库名不合法（整站备份带进来的），计划已停用"
			stopPlan++
			continue
		}
		if findDatabaseByName(p.DBName) == nil {
			p.Enabled = 0
			p.LastErr = "台账里没有这个库了，计划已停用"
			stopPlan++
		}
	}
	return
}
