// HTTP 服务器：路由、会话中间件、模板渲染、静态资源。
package main

import (
	"context"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// ---------- 响应 ----------
func okJSON(w http.ResponseWriter, data any, msg string) {
	writeJSON(w, map[string]any{"code": 0, "msg": msg, "data": emptyIfNil(data)})
}

// emptyIfNil 把"没有内容的列表"发成 []，而不是 null。
// Go 里 var x []T 序列化出来是 null，前端 .map() 当场抛错，
// 用户看到的就是"点了没反应、弹窗里一片空"。空列表要长得像列表。
func emptyIfNil(data any) any {
	if data == nil {
		return nil
	}
	v := reflect.ValueOf(data)
	if v.Kind() == reflect.Slice && v.IsNil() {
		return reflect.MakeSlice(v.Type(), 0, 0).Interface()
	}
	return data
}

func failJSON(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, map[string]any{"code": code, "msg": msg})
}

func writeJSON(w http.ResponseWriter, obj any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(obj)
}

// ---------- 模板引擎 ----------
// 布局：base.html 定义 "layout" 壳（内含 {{template "content" .}} 等槽位），
// 每个页面 = 独立编译的模板集（base + 该页内容块），避免命名空间冲突。
type PageData struct {
	Active          string
	PanelName       string
	PanelVersion    string
	CurrentUsername string
	Avatar          string
	// IsAdmin 决定侧边栏显示哪些菜单；RoleName 是给人看的身份称呼。
	// 注意：这只管"看得见什么"，真正的拦截在后端闸门，藏菜单不等于有权限。
	IsAdmin  bool
	RoleName string
	// SettingsTab 记住设置页当前停在哪一页（sec/notice/update/api），刷新和分享链接都能回到原位
	SettingsTab string
	// 各页面扩展字段
	Sites     []Site
	Databases []Database
	// RealDbs / DbSizes：从 MariaDB 实时拉的真实状态，用来核对台账、显示真实大小
	RealDbs         map[string]bool
	DbSizes         map[string]string
	Jobs            []CronJob
	Rules           []FirewallRule
	Certs           []SSLCert
	Containers      []map[string]any
	Images          []map[string]any
	DockerOK        bool
	DockerMsg       string
	DockerInstalled bool
	RunningCount    int
	Components      []map[string]any
	Settings        map[string]any
	// 防火墙 / SSL 页统计字段
	FwAvailable  bool
	FwMsg        string
	FwKind       string
	FwNote       string
	FwApplied    int
	FwStale      int
	FwPanelPort  int
	AllowCount   int
	ValidCount   int
	ExpiredCount int
	// 是否仍在使用出厂默认密码（前端显示安全警示条）
	DefaultPassInUse bool
	// 首页「新手三步」进度用
	SiteCount int
	CertCount int
	// 磁盘上的前端资源比程序本体旧（只换了二进制没更新 web 目录）。
	// 表现是"功能明明做了，页面上就是没有"，所以必须明着提示。
	WebStale      bool
	WebStaleVer   string
	WebStaleFound string
	// 告警：后台扫出来的"哪里不对劲"，取缓存不现场算。
	// 只给管理员，站点管理员看见别人的站点名没意义。
	Alerts      []Alert
	AlertsTop   []Alert
	AlertsMore  int
	AlertsError bool
	// Notices 客户后台顶部横幅要显示的公告（只在客户页面填）。
	Notices []Announcement
	// IsClient 客户账号（客户后台、同意页的判断用）
	IsClient bool
	// ReadOnly 整机只读开着时，页面顶部挂一条说明，免得用户点哪儿都没反应还以为是坏了
	ReadOnly bool
	// Terms 开工前的四条说明（同意页用）
	Terms []string
	// ---------- 品牌（没开白标时就是默认那套） ----------
	IsWhiteLabel bool
	BrandCompany string
	BrandFooter  string
	BrandLogo    string
	BrandHome    string
}

var (
	baseContent       string
	clientBaseContent string
	standaloneSet     = map[string]bool{"login": true, "404": true, "500": true, "agree": true}
	clientSet         = map[string]bool{"client_sites": true, "client_renewals": true}
	pageTmpls         = map[string]*template.Template{}
	tmplMu            sync.Mutex
)

func readTemplate(name string) string {
	b, err := os.ReadFile(filepath.Join(TemplateDir, name+".html")) // #nosec G304 -- 模板名是本程序内部常量（base/login/404 等），不来自请求
	if err != nil {
		return ""
	}
	return string(b)
}

func funcs() template.FuncMap {
	return template.FuncMap{
		"upper": func(s string) string {
			if s == "" {
				return ""
			}
			b := []byte(s)
			if b[0] >= 'a' && b[0] <= 'z' {
				b[0] -= 32
			}
			return string(b)
		},
		"len": func(items any) int {
			v := reflect.ValueOf(items)
			if v.Kind() == reflect.Slice || v.Kind() == reflect.Array || v.Kind() == reflect.Map || v.Kind() == reflect.String {
				return v.Len()
			}
			return 0
		},
		// hasWP 判断站点是否已经装过 WordPress（存在以该站点名关联的数据库）。
		// 站点归属人显示成名字；0 表示还没分配给谁
		"userName": func(id int) string {
			if id == 0 {
				return "未分配"
			}
			if u := db.userByID(id); u != nil {
				return u.Username
			}
			return "已删除的账号"
		},
		// customerName 站点挂的客户名；0 = 没挂客户。
		"customerName": func(id int) string {
			if id == 0 {
				return "没挂客户"
			}
			if c := findCustomer(id); c != nil {
				return c.Name
			}
			return "已删除的客户"
		},
		"hasWP": func(dbs []Database, siteName string) bool {
			for _, d := range dbs {
				if d.SiteName == siteName {
					return true
				}
			}
			return false
		},
	}
}

func getPageTemplate(page string) *template.Template {
	tmplMu.Lock()
	defer tmplMu.Unlock()
	if t, ok := pageTmpls[page]; ok {
		return t
	}
	if baseContent == "" {
		baseContent = readTemplate("base")
	}
	var t *template.Template
	if standaloneSet[page] {
		// 独立整页（登录/404/500）：顶层模板名用页面名
		t = template.Must(template.New(page).Funcs(funcs()).Parse(readTemplate(page)))
	} else if clientSet[page] {
		// 客户后台：client_base 壳 + 该页内容块
		if clientBaseContent == "" {
			clientBaseContent = readTemplate("client_base")
		}
		t = template.New("sanyi").Funcs(funcs())
		template.Must(t.Parse(clientBaseContent))
		template.Must(t.Parse(readTemplate(page)))
	} else {
		// 布局页：base 壳 + 该页内容块
		t = template.New("sanyi").Funcs(funcs())
		template.Must(t.Parse(baseContent))
		template.Must(t.Parse(readTemplate(page)))
	}
	pageTmpls[page] = t
	return t
}

// webAssetsStale 判断磁盘上的页面资源是不是跟当前程序对得上。
//
// 页面模板是运行时从 TemplateDir 读的，不编进二进制。所以"只换程序不换 web 目录"
// 会出现最坑的一种现象：接口都通了、功能也实现了，页面上就是没有那个按钮。
// install.sh 会在 web/VERSION 里写下当时装的版本号，这里拿来对一下。
//
// 找不到 VERSION 文件时不报"对不上"。
// 理由：只换程序不换 web 的那种坑里，web 目录一定还留着上一次安装写的旧
// VERSION（install.sh 每次都写），所以照样能抓到。反过来，完全没有 VERSION
// 说明这套页面根本不是安装脚本铺的（本地直接跑程序、手动解压覆盖），
// 这种时候新旧根本判断不了——按"对不上"报警只会让人白跑一遍安装脚本、
// 还多一次重启。判断不了就闭嘴。
var (
	webStaleOnce  sync.Once
	webStaleVal   bool
	webStaleFound string
)

func webAssetsStale() (bool, string) {
	webStaleOnce.Do(func() {
		// 标记文件放在 web 根上（web/VERSION），而 TemplateDir 通常指 web/templates，
		// 所以两个位置都找一下，别因为差一层目录就永远误报。
		cands := []string{
			filepath.Join(TemplateDir, "VERSION"),
			filepath.Join(TemplateDir, "..", "VERSION"),
		}
		for _, p := range cands {
			b, err := os.ReadFile(p) // #nosec G304 -- 候选路径是程序内置的固定两处 VERSION 文件
			if err != nil {
				continue
			}
			v := strings.TrimSpace(string(b))
			webStaleFound = v
			webStaleVal = v != PanelVersion
			return
		}
		// 一个版本标记都没读到：判断不了，不误报。
		webStaleVal = false
	})
	return webStaleVal, webStaleFound
}

func renderPage(w http.ResponseWriter, page string, data PageData) {
	t := getPageTemplate(page)
	if data.PanelName == "" {
		// 白标开了就用客户自己的名字，没开就是三亿控云
		data.PanelName = brandName()
	}
	data.IsWhiteLabel = whiteLabelOn()
	data.ReadOnly = readonlyOn()
	data.BrandCompany = brandCompany()
	data.BrandFooter = brandFooter()
	data.BrandLogo = brandLogoURL()
	data.BrandHome = brandHomeURL()
	if data.PanelVersion == "" {
		data.PanelVersion = PanelVersion
	}
	if data.IsAdmin {
		items, _ := currentAlerts()
		data.Alerts = items
		if len(items) > 3 {
			data.AlertsTop = items[:3]
			data.AlertsMore = len(items) - 3
		} else {
			data.AlertsTop = items
		}
		for _, it := range items {
			if it.Level == stError {
				data.AlertsError = true
				break
			}
		}
	}
	// 客户后台：把当前该显示的公告塞进页面，顶部横幅直接用，不再多打一次接口。
	if clientSet[page] {
		data.Notices = activeNotices(time.Now())
	}
	if stale, found := webAssetsStale(); stale {
		data.WebStale = true
		data.WebStaleVer = PanelVersion
		data.WebStaleFound = found
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	name := "layout"
	if standaloneSet[page] {
		name = page
	}
	if err := t.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("渲染 %s 失败: %v", page, err)
	}
}

// ---------- 中间件 ----------
func pageAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := readSession(r)
		if sess == nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		r = withSession(r, sess)
		// 客户账号只能进客户后台，管理区的页面一个都不让他落进来。
		// /agree 和 /logout 必须放行：客户没同意之前被押到同意页，
		// 要是这里再把他踢回客户后台，就会和下面的同意拦截互相踢成死循环。
		if u := currentUser(r); u != nil && u.Role == RoleClient &&
			!strings.HasPrefix(r.URL.Path, "/client") &&
			r.URL.Path != "/agree" && r.URL.Path != "/logout" &&
			!strings.HasPrefix(r.URL.Path, "/static/") {
			http.Redirect(w, r, "/client/sites", http.StatusFound)
			return
		}
		// 还没看过开工前那四句话：先押到同意页，同意完才让进。
		if u := currentUser(r); needsTerms(u) &&
			r.URL.Path != "/agree" && r.URL.Path != "/logout" &&
			!strings.HasPrefix(r.URL.Path, "/static/") {
			http.Redirect(w, r, "/agree", http.StatusFound)
			return
		}
		// 还在用初始密码：先押到设置页改掉，别让面板带着初始密码在公网上跑。
		// 只押管理员：站点管理员的号是管理员开出来的，密码不归他改，押过去只会
		// 被管理员页闸门弹回仪表盘、再弹回设置页，来回死循环。
		// /agree 必须放行：新装的机器默认同时"没同意 + 还在用初始密码"，
		// 这里要是也把同意页押走，就会和上面那条互相踢，浏览器直接报重定向次数过多。
		if db != nil && db.getSetting("default_password_in_use") == "1" && isAdmin(r) &&
			r.URL.Path != "/settings" && r.URL.Path != "/agree" && r.URL.Path != "/logout" {
			http.Redirect(w, r, "/settings?force=1", http.StatusFound)
			return
		}
		next(w, r)
	}
}

func apiAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := readSession(r)
		var apiTok *APIToken
		if sess == nil {
			if plain := tokenFromRequest(r); plain != "" {
				found := findTokenBySecret(plain)
				if found == nil {
					recordAPICall(r, 0, http.StatusUnauthorized, 0, "令牌无效或已吊销")
					errJSON(w, http.StatusUnauthorized, codeUnauthorized, "API 令牌无效、已过期，或者已经被吊销了")
					return
				}
				apiTok = found
				tokID := apiTok.ID
				// 令牌有效：从这一行起，不管最后放不放行，这趟都记一笔。
				// 包一层响应壳拿状态码；拒绝的原因写进 note，翻账时一眼看得懂。
				sw := &respSnap{ResponseWriter: w}
				w = sw
				t0 := time.Now()
				note := ""
				defer func() {
					recordAPICall(r, tokID, auditStatus(sw.status), time.Since(t0), note)
				}()
				if apiTokenPathBlocked(r.URL.Path) {
					note = "路径不对外"
					errJSON(w, http.StatusForbidden, codeForbidden, "这个接口不对 API 开放（账号、令牌这类东西只能人在面板上看）")
					return
				}
				if !apiRateAllow(apiTok.ID) {
					note = "超频"
					w.Header().Set("Retry-After", "60")
					errJSON(w, http.StatusTooManyRequests, codeRateLimited, "调得太快了，这个令牌每分钟最多 120 次，等一分钟再来")
					return
				}
				// 单站点令牌总闸：白名单之外的路径一律拒绝，防止别的站数据从别的接口漏出去
				if apiTok.SiteID > 0 && !apiSiteScopedPathAllowed(r.Method, r.URL.Path) {
					note = "越出站点范围"
					errJSON(w, http.StatusForbidden, codeForbidden, "这串令牌绑定了单个站点，只能访问该站点相关的接口")
					return
				}
				// 写操作的边界：必须 write 级，且必须落在白名单里。
				// 白名单之外的一律拒绝——API 不给高危操作开口子。
				//
				// 部署令牌单独一条路：只认 AI 部署那几个接口，读也只认规则和状态。
				// 它永远拿不到备份、证书、文件管理这些权限。
				if apiTok.Level == apiLevelDeploy && !aiDeployPathAllowed(r.Method, r.URL.Path) {
					note = "部署令牌越权"
					errJSON(w, http.StatusForbidden, codeForbidden, "这串令牌只能用来给网站换网页，别的接口一律不开放")
					return
				}
				if !isReadMethod(r.Method) {
					if apiTok.Level != apiLevelWrite && apiTok.Level != apiLevelDeploy {
						note = "只读令牌想写"
						errJSON(w, http.StatusForbidden, codeForbidden, "这个令牌是只读的，只能查，不能改")
						return
					}
					if apiTok.Level == apiLevelWrite && !apiTokenWriteAllowed(r.Method, r.URL.Path) {
						note = "高危接口不对 API 开放"
						errJSON(w, http.StatusForbidden, codeForbidden, "这个接口不让 API 动：它属于高危操作，必须人到面板上亲手点")
						return
					}
				}
				// 用量记在令牌上：Calls 终身累计，Daily 按天记。
				// 读请求只加内存计数，写请求（此时已持写锁）才落盘。
				day := time.Now().Format("2006-01-02")
				db.mu.Lock()
				for i := range db.Tokens {
					if db.Tokens[i].ID == apiTok.ID {
						db.Tokens[i].Calls++
						db.Tokens[i].LastUsedAt = now()
						bumpTokenDaily(&db.Tokens[i], day)
						apiTok = &db.Tokens[i]
						break
					}
				}
				db.mu.Unlock()
				if !isReadMethod(r.Method) {
					db.save()
				}
				sess = &Session{Username: "api:" + apiTok.Name, Role: RoleAdmin}
			}
		}
		if sess == nil {
			errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
			return
		}
		r = withSession(r, sess)
		// 把令牌本身也放进 context，handler 才能判断这是不是单站点级令牌
		if apiTok != nil {
			r = withAPIToken(r, apiTok)
		}
		// 开工前那四句话没点同意的人，接口这边也不放行：
		// 否则绕开同意页直接调接口，等于条款白写。只放开"同意"这一个接口。
		if apiTok == nil {
			if u := currentUser(r); needsTerms(u) && r.URL.Path != "/api/agree" {
				errJSON(w, http.StatusForbidden, codeForbidden, "还没看完开工前那四句话，回面板点一下同意再来")
				return
			}
		}
		// 初始密码没改之前，只放开设置相关的接口（改密、看日志），
		// 其它接口一律拒绝，避免拿着初始密码就能建站、删库。
		// /api/agree 也放开：新装机默认"没同意 + 还在用初始密码"，两个闸门要是
		// 互相锁住（同意要改密、改密要同意），人就被关在门外进不来。
		if db != nil && db.getSetting("default_password_in_use") == "1" &&
			!strings.HasPrefix(r.URL.Path, "/api/settings") &&
			r.URL.Path != "/api/agree" {
			errJSON(w, http.StatusForbidden, codeForbidden, "请先在「系统设置」里改掉初始密码")
			return
		}
		next(w, r)
	}
}

type ctxKey int

const (
	sessKey   ctxKey = 0
	apiTokKey ctxKey = 1
)

// currentAPIToken 取当前请求的 API 令牌；不是令牌请求（人登录的）返回 nil。
func currentAPIToken(r *http.Request) *APIToken {
	if t, ok := r.Context().Value(apiTokKey).(*APIToken); ok {
		return t
	}
	return nil
}

func withAPIToken(r *http.Request, t *APIToken) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), apiTokKey, t))
}

func withSession(r *http.Request, s *Session) *http.Request {
	ctx := context.WithValue(r.Context(), sessKey, s)
	return r.WithContext(ctx)
}

func sessionOf(r *http.Request) *Session {
	if s, ok := r.Context().Value(sessKey).(*Session); ok {
		return s
	}
	return nil
}

// ---------- 全局面板中间件 ----------
// storeGuard：面板数据是内存切片 + JSON 落盘，多请求并发读写会触发
// "concurrent map read and map write" 直接崩进程，或写坏数据。
// 统一用读写锁包住整个 mux：GET/HEAD 走读锁（可并发），写请求串行。
func storeGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 健康检查不碰台账，必须绕开全局锁，两个原因：
		// 1) 面板开启 HTTPS 时的自检就是打到 /healthz，如果不豁免，
		//    自检会卡在它自己持有的写锁上，非死即超时；
		// 2) 外部监控探活也不该被面板的长写操作（建站、备份）连带卡死。
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		// 「整机只读」排在最前面：连下面那些为性能开的豁免口子（跑计划任务、
		// 传迁移包、点升级、AI 发布）也要挡。这些恰恰都是"改东西"的重头。
		// 只读原子变量，不碰台账，所以放在锁外面是安全的。
		if readonlyBlocks(r) {
			readonlyReject(w, r)
			return
		}
		// 「立即执行计划任务」会跑一条可能很久的命令，自己在 handler 内精细加锁，
		// 不能整段占住全局写锁，否则整个面板在这段时间里全部卡住。
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/cron/") &&
			strings.HasSuffix(r.URL.Path, "/run") {
			next.ServeHTTP(w, r)
			return
		}
		// 查更新要发外网请求（6~10 秒），升级要下载十来兆的文件。
		// 这俩不碰台账，绝不能让全站陪着转圈。
		if strings.HasPrefix(r.URL.Path, "/api/update/") {
			next.ServeHTTP(w, r)
			return
		}
		// 查"域名现在指向谁"要连外网跟跳转，最长几秒，而且根本不改台账。
		// 让它占着全局锁，等于一个查域名的小动作把建站、改配置全堵住。
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/upstream") {
			next.ServeHTTP(w, r)
			return
		}
		// 手动触发告警扫描要逐个站点去连（站点多的时候十几秒），而且它自己
		// 读台账时会拿读锁——在写锁里面再拿读锁会当场锁死。必须整段豁免。
		if r.Method == http.MethodPost && r.URL.Path == "/api/alerts/scan" {
			next.ServeHTTP(w, r)
			return
		}
		// 创建备份：真正的打包已经交给后台任务（backup_job.go），这里只下单。
		// 注意这里给的是读锁、不是完全不锁：storeGuard 在 apiAuth 外层，
		// 鉴权要读用户表和令牌表，一点不锁就会跟并发写请求抢内存（历史上崩过）。
		// 下单本身毫秒级，台账由后台任务自己单独持写锁写，不用整段占写锁。
		if r.Method == http.MethodPost && r.URL.Path == "/api/backups" {
			storeMu.RLock()
			defer storeMu.RUnlock()
			next.ServeHTTP(w, r)
			return
		}
		// 搬迁里只有这两条该豁免：扫描要遍历网站目录算大小（几万个文件），
		// 传包要解压几百 MB。它们都不改台账，占着写锁会让全站陪着转圈。
		//
		// 接管和导入（含整机批量导入 import-fleet）必须走全局写锁，跟建站、建库一个口径
		// ——它们要动 db 和落盘，db.save 的前提就是调用方持锁，绕过去就是并发写内存。
		if r.URL.Path == "/api/migrate/scan" || r.URL.Path == "/api/migrate/upload" {
			next.ServeHTTP(w, r)
			return
		}
		// AI 预检：要收 20MB 的包、解 100MB，全程只在隔离区里动，不碰台账。
		// 预检记录单独落 ai-deploy/checks.json（见 aideploy.go），不走全局写锁；
		// 否则 AI 传一次包，整个面板陪着转圈。
		if r.Method == http.MethodPost && aiDeployCheckPath.MatchString(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// 读规则要顺手算一遍线上文件树指纹，大站可能几百毫秒到几秒。
		// 台账只在一小段里读，指纹在锁外算，不占着全局锁。
		//
		// AI 部署整段（/api/sites/{id}/ai/...）都豁免全局锁，理由有三个，
		// 少一个都不行：
		//   1) 确认发布要当场换目录、连本机 nginx 验证，十几秒起步，
		//      占着全局写锁等于把整个面板冻住；
		//   2) 这些 handler 内部自己会拿读写锁（读台账、写设置），
		//      外层再套一把写锁就是同一把锁重入，直接死锁；
		//   3) 部署记录单独落 ai-deploy/*.json，不碰 store.json。
		if aiDeployAnyPath.MatchString(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// /mcp 明确豁免，锁挪进 handleMCPCall 里按工具拿：
		//   - AI 发布那几个工具内部自己会拿读写锁（跟上面 /api/sites/{id}/ai/... 一样），
		//     外层再套一把写锁就是同一把锁重入，直接死锁——踩过，整个面板冻住，只能重启；
		//   - 其余工具照旧按读写拿锁，跟 REST 一个口径。
		if r.URL.Path == "/mcp" {
			next.ServeHTTP(w, r)
			return
		}
		// 登出虽然挂在 GET 上，但它要作废服务端会话令牌（写台账），
		// 所以必须走写锁。当成只读请求处理会让它在读锁改 Users，跟别的请求抢内存。
		if r.URL.Path == "/logout" {
			storeMu.Lock()
			defer storeMu.Unlock()
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			storeMu.RLock()
			defer storeMu.RUnlock()
		} else {
			storeMu.Lock()
			defer storeMu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders：补齐面板常用安全响应头，降低点击劫持/嗅探/MIME 混淆风险。
// 模板里有内联 script，CSP 对 script 放宽，其余仍收紧。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self' 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// recoverPanic：单个请求 panic 时返回 500，不让整个面板进程退出。
//
// 顺带把这次崩溃留个底：记进反馈账本（带堆栈），页面上也给出四位错误码。
// 用户报"7F3A"的时候，作者在设置页一看就知道是哪个动作崩的。
func recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				stack := debug.Stack()
				log.Printf("请求 %s %s panic: %v", r.Method, r.URL.Path, rec)
				recordPanic(r, rec, stack)

				s, isSnap := w.(*respSnap)
				if isSnap {
					s.panicked = true
					// 已经吐过头了（比如下载到一半崩的），再写就是画蛇添足。
					if s.status != 0 {
						return
					}
				}
				code := actionCode(actionName(r.Method, r.URL.Path))
				if wantsHTML(r) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(panicPage(code)))
					return
				}
				errJSON(w, http.StatusInternalServerError, codeInternal,
					"面板内部出了个错（错误码 "+code+"），刷新再试一次；还不行就把错误码告诉作者")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// wantsHTML 判断这次请求是有人在看页面，还是接口调用。
func wantsHTML(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
		return false
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html") || r.Method == http.MethodGet
}

// panicPage 崩溃页。故意不套模板引擎：模板这时候再炸一次就真没法收场了。
// 内容极简，只有一件事——把错误码交给用户，让他能原样转给作者。
func panicPage(code string) string {
	return `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>面板出了个错</title>
<style>
body{margin:0;background:#f6f7f9;font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;color:#1f2937}
.box{max-width:520px;margin:12vh auto;background:#fff;border:1px solid #e5e7eb;border-radius:12px;padding:28px}
h1{font-size:20px;margin:0 0 12px}
p{line-height:1.9;color:#4b5563;margin:0 0 14px}
.code{display:inline-block;font-size:26px;letter-spacing:3px;font-weight:600;color:#0f766e;
background:#f0fdfa;border:1px solid #99f6e4;border-radius:8px;padding:6px 14px;margin:4px 0 16px}
.btn{display:inline-block;background:#0f766e;color:#fff;border:0;border-radius:8px;
padding:10px 18px;font-size:15px;cursor:pointer;margin-right:8px;text-decoration:none}
.btn2{background:#e5e7eb;color:#111827}
.tip{font-size:13px;color:#6b7280;margin-top:14px}
</style></head><body>
<div class="box">
  <h1>面板自己出了个错</h1>
  <p>不是你操作错了，也不是网站坏了。刷新一下再试；还不行，把下面这串码发给作者。</p>
  <div class="code">` + code + `</div>
  <div>
    <button class="btn" id="cp">复制反馈信息</button>
    <a class="btn btn2" href="/dashboard">回首页</a>
  </div>
  <p class="tip" id="msg">点「复制反馈信息」会带走版本、系统和这次崩溃的位置，域名和 IP 已经打码。</p>
</div>
<script>
document.getElementById('cp').onclick = async function () {
  var btn = this, msg = document.getElementById('msg');
  btn.disabled = true;
  try {
    var res = await fetch('/api/feedback/text?code=` + code + `', {headers: {'Accept': 'application/json'}});
    if (res.status === 401) throw new Error('登录过期了，重新登录再点');
    var d = await res.json();
    var text = (d && d.data && d.data.text) || '';
    if (!text) throw new Error('没拿到内容');
    try {
      if (navigator.clipboard && navigator.clipboard.writeText && window.isSecureContext) {
        await navigator.clipboard.writeText(text);
      } else {
        var ta = document.createElement('textarea');
        ta.value = text; ta.style.position = 'fixed'; ta.style.left = '-9999px';
        document.body.appendChild(ta); ta.select();
        var ok = document.execCommand('copy');
        ta.remove();
        if (!ok) throw new Error('浏览器拦了');
      }
      msg.textContent = '复制好了，直接粘到微信发过去就行。';
    } catch (e2) {
      // http 下面板可能不让自动复制，把原文摊出来让人手动选，
      // 总比只给一句"失败"强。
      var box = document.getElementById('raw');
      if (!box) {
        box = document.createElement('textarea');
        box.id = 'raw'; box.readOnly = true;
        box.style.cssText = 'width:100%;height:200px;margin-top:14px;font-size:12px;line-height:1.6;border:1px solid #e5e7eb;border-radius:8px;padding:10px;box-sizing:border-box';
        document.querySelector('.box').appendChild(box);
      }
      box.value = text; box.focus(); box.select();
      msg.textContent = '浏览器没让自动复制，框里的字已经全选，按 Ctrl+C（手机长按复制）就行。';
    }
  } catch (e) {
    msg.textContent = '没拿到反馈信息（' + e.message + '）。登录面板后去「设置 → 遇到问题」再点一次。';
  }
  btn.disabled = false;
};
</script>
</body></html>`
}

// ---------- 路由 ----------
func newServer() *http.ServeMux {
	mux := http.NewServeMux()

	// 版本化对外描述。公开可读，不用令牌——工具得先拉到描述才谈得上接。
	// 注意它走自己的路径，不被下面的 apiVersionAlias 改写（那个只改 /api/v1/xxx 里的业务路径）。
	mux.HandleFunc("GET /api/v1/openapi.json", handleOpenAPI)

	// 页面
	mux.HandleFunc("GET /", handleIndex)
	mux.HandleFunc("GET /login", handleLogin)
	mux.HandleFunc("POST /login", handleLoginPost)
	mux.HandleFunc("GET /logout", handleLogout)
	mux.HandleFunc("GET /agree", pageAuth(handleAgree))
	mux.HandleFunc("GET /brand/logo", handleBrandLogo)
	mux.HandleFunc("GET /api/whitelabel", apiAuth(adminOnly(apiWhiteLabelGet)))
	mux.HandleFunc("POST /api/whitelabel", apiAuth(adminOnly(apiWhiteLabelSave)))
	mux.HandleFunc("POST /api/whitelabel/logo", apiAuth(adminOnly(apiWhiteLabelLogo)))
	mux.HandleFunc("DELETE /api/whitelabel/logo", apiAuth(adminOnly(apiWhiteLabelLogoClear)))
	mux.HandleFunc("POST /api/agree", apiAuth(anyRole(apiTermsAgree)))
	mux.HandleFunc("GET /api/mail/notify", apiAuth(adminOnly(apiMailNotifyGet)))
	mux.HandleFunc("POST /api/mail/notify", apiAuth(adminOnly(apiMailNotifySave)))
	mux.HandleFunc("GET /api/mail/logs", apiAuth(adminOnly(apiMailLogs)))

	// 反馈信息：出错时攒的那点东西。生成文本谁都能用（客户踩坑最多），
	// 看清单和清空只给管理员。
	mux.HandleFunc("GET /api/feedback/text", apiAuth(anyRole(apiFeedbackText)))
	mux.HandleFunc("GET /api/feedback/recent", apiAuth(adminOnly(apiFeedbackRecent)))
	mux.HandleFunc("POST /api/feedback/clear", apiAuth(adminOnly(apiFeedbackClear)))
	mux.HandleFunc("POST /api/feedback/contact", apiAuth(adminOnly(apiFeedbackContact)))
	mux.HandleFunc("GET /dashboard", pageAuth(handleDashboard))
	mux.HandleFunc("GET /sites", pageAuth(handleSites))
	mux.HandleFunc("GET /customers", pageAuthAdmin(handleCustomers))
	mux.HandleFunc("GET /client/sites", pageAuth(handleClientSites))
	mux.HandleFunc("GET /client/renewals", pageAuth(handleClientRenewals))
	mux.HandleFunc("GET /databases", pageAuthAdmin(handleDatabases))
	mux.HandleFunc("GET /files", pageAuthAdmin(handleFiles))
	mux.HandleFunc("GET /logs", pageAuthAdmin(handleLogs))
	mux.HandleFunc("GET /trash", pageAuthAdmin(handleTrash))
	mux.HandleFunc("GET /backup", pageAuthAdmin(handleBackup))
	mux.HandleFunc("GET /migrate", pageAuthAdmin(handleMigrate))
	mux.HandleFunc("GET /cron", pageAuthAdmin(handleCron))
	mux.HandleFunc("GET /firewall", pageAuthAdmin(handleFirewall))
	mux.HandleFunc("GET /ssl", pageAuth(handleSSL))
	mux.HandleFunc("GET /docker", pageAuthAdmin(handleDocker))
	mux.HandleFunc("GET /apps", pageAuthAdmin(handleApps))
	mux.HandleFunc("GET /php", pageAuthAdmin(handlePHP))
	mux.HandleFunc("GET /settings", pageAuthAdmin(handleSettings))

	// API - 系统
	mux.HandleFunc("GET /healthz", handleHealthz)
	// MCP 端点：JSON-RPC over POST，给 Claude/Cursor 这类 AI 工具挂
	mux.HandleFunc("POST /mcp", mcpAuth(handleMCP))

	// 面板自更新
	mux.HandleFunc("GET /api/update/check", apiAuth(adminOnly(apiUpdateCheck)))
	mux.HandleFunc("GET /api/update/status", apiAuth(adminOnly(apiUpdateStatus)))
	mux.HandleFunc("POST /api/update/apply", apiAuth(adminOnly(apiUpdateApply)))
	mux.HandleFunc("GET /api/selfcheck", apiAuth(adminOnly(apiSelfCheck)))
	// 告警：哪里不对劲、出事了怎么通知你
	mux.HandleFunc("GET /api/alerts", apiAuth(adminOnly(apiAlerts)))
	mux.HandleFunc("POST /api/alerts/settings", apiAuth(adminOnly(apiAlertsSave)))
	mux.HandleFunc("POST /api/alerts/test", apiAuth(adminOnly(apiAlertsTest)))
	mux.HandleFunc("POST /api/alerts/scan", apiAuth(adminOnly(apiAlertsScan)))

	// 旧面板搬迁：扫描要遍历网站目录算大小、传包要解压几百 MB。
	// 两条都不碰台账主数据（接管时才写），整段豁免全局写锁。
	mux.HandleFunc("GET /api/migrate/scan", apiAuth(adminOnly(apiMigrateScan)))
	mux.HandleFunc("POST /api/migrate/adopt", apiAuth(adminOnly(apiMigrateAdopt)))
	mux.HandleFunc("POST /api/migrate/upload", apiAuth(adminOnly(apiMigrateUpload)))
	mux.HandleFunc("POST /api/migrate/import", apiAuth(adminOnly(apiMigrateImport)))
	mux.HandleFunc("POST /api/migrate/import-fleet", apiAuth(adminOnly(apiMigrateImportFleet)))
	mux.HandleFunc("GET /api/system/overview", apiAuth(anyRole(apiSystemOverview)))
	mux.HandleFunc("GET /api/system/monitor", apiAuth(anyRole(apiSystemMonitor)))
	mux.HandleFunc("GET /api/system/processes", apiAuth(adminOnly(apiSystemProcesses)))

	// API - 网站
	mux.HandleFunc("GET /api/php/versions", apiAuth(adminOnly(apiPHPVersions)))
	// PHP 设置页：读/改 php.ini 和进程池。改系统文件的活，只给管理员
	mux.HandleFunc("GET /api/php/settings", apiAuth(adminOnly(apiPHPSettings)))
	mux.HandleFunc("POST /api/php/settings", apiAuth(adminOnly(apiPHPSettingsSave)))
	mux.HandleFunc("GET /api/php/extensions", apiAuth(adminOnly(apiPHPExtList)))
	mux.HandleFunc("POST /api/php/extensions", apiAuth(adminOnly(apiPHPExtInstall)))
	mux.HandleFunc("GET /api/sites", apiAuth(anyRole(apiSitesList)))
	mux.HandleFunc("POST /api/sites", apiAuth(adminOnly(apiSitesAdd)))
	// 粘贴网页建站：粘一整页 HTML，建站和上线一步做完
	mux.HandleFunc("POST /api/sites/paste", apiAuth(adminOnly(apiSitesPaste)))
	mux.HandleFunc("DELETE /api/sites/{id}", apiAuth(adminOnly(apiSitesDelete)))
	mux.HandleFunc("PUT /api/sites/{id}", apiAuth(adminOnly(apiSitesUpdate)))
	mux.HandleFunc("GET /api/sites/{id}/upstream", apiAuth(adminOnly(apiSiteUpstream)))
	mux.HandleFunc("POST /api/sites/{id}/cdn-mode", apiAuth(adminOnly(apiSiteCdnMode)))
	mux.HandleFunc("POST /api/sites/{id}/toggle", apiAuth(anyRole(apiSitesToggle)))
	mux.HandleFunc("POST /api/sites/{id}/wordpress", apiAuth(adminOnly(apiWordPressDeploy)))
	mux.HandleFunc("GET /api/sites/{id}/wordpress", apiAuth(adminOnly(apiWordPressStatus)))
	// 站点体检：装完当场查一遍，修好之后回来再查一遍
	mux.HandleFunc("GET /api/sites/{id}/health", apiAuth(adminOnly(apiSiteHealth)))
	// 排障问诊：站打不开时，把该看的看一遍，用人话给结论（不联网、不调模型）
	mux.HandleFunc("GET /api/sites/{id}/diagnose", apiAuth(adminOnly(apiSiteDiagnose)))
	// 把问诊结果交给配好的 AI 再讲一遍大白话（没配 AI 时这个接口只回提示）
	mux.HandleFunc("POST /api/sites/{id}/diagnose/explain", apiAuth(adminOnly(apiDiagnoseExplain)))
	mux.HandleFunc("POST /api/sites/{id}/health/fix", apiAuth(adminOnly(apiSiteHealthFix)))

	// API - 客户层：客户档案、站点绑客户、续费登记、到期快筛
	mux.HandleFunc("GET /api/customers", apiAuth(adminOnly(apiCustomersList)))
	mux.HandleFunc("POST /api/customers", apiAuth(adminOnly(apiCustomersCreate)))
	mux.HandleFunc("PUT /api/customers/{id}", apiAuth(adminOnly(apiCustomersUpdate)))
	mux.HandleFunc("DELETE /api/customers/{id}", apiAuth(adminOnly(apiCustomersDelete)))
	mux.HandleFunc("POST /api/sites/{id}/customer", apiAuth(adminOnly(apiSiteCustomerBind)))
	mux.HandleFunc("POST /api/sites/{id}/renew", apiAuth(adminOnly(apiSiteRenew)))
	mux.HandleFunc("GET /api/expiring", apiAuth(anyRole(apiExpiring)))
	mux.HandleFunc("GET /api/my/renewals", apiAuth(anyRole(apiMyRenewals)))
	mux.HandleFunc("GET /api/my/notices", apiAuth(anyRole(apiMyNotices)))
	mux.HandleFunc("GET /api/notices", apiAuth(adminOnly(apiNoticesList)))
	mux.HandleFunc("POST /api/notices", apiAuth(adminOnly(apiNoticesCreate)))
	mux.HandleFunc("PUT /api/notices/{id}", apiAuth(adminOnly(apiNoticesUpdate)))
	mux.HandleFunc("DELETE /api/notices/{id}", apiAuth(adminOnly(apiNoticesDelete)))

	// API - AI 整站部署（第一段：读规则 + 上传预检）
	// 不走 adminOnly：部署令牌被包装成管理员会话，真正的边界在 apiAuth 的
	// 部署令牌分支和 handler 里的站点归属核对。
	mux.HandleFunc("GET /api/sites/{id}/ai/rules", apiAuth(apiAIRules))
	mux.HandleFunc("POST /api/sites/{id}/ai/checks", apiAuth(apiAICheck))
	// 第二段：申请发布、查进度、确认、取消、回滚、版本列表、站点开关。
	// 确认和回滚只能管理员本人点，handler 里用 aiIsAdminHuman 判定——
	// 既要是登录进来的人（不是令牌，部署令牌会被包装成管理员会话），
	// 角色还得确实是管理员（站点管理员登录同样没有令牌，光看「不是令牌」会放错人）。
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments", apiAuth(apiAIDeployCreate))
	mux.HandleFunc("GET /api/sites/{id}/ai/deployments", apiAuth(apiAIDeployList))
	mux.HandleFunc("GET /api/sites/{id}/ai/deployments/{deployment_id}", apiAuth(apiAIDeployGet))
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments/{deployment_id}/confirm", apiAuth(apiAIDeployConfirm))
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments/{deployment_id}/cancel", apiAuth(apiAIDeployCancel))
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments/{deployment_id}/rollback", apiAuth(apiAIDeployRollback))
	// 回滚是按“备份版本”来的，跟具体哪条部署单没关系，所以另给一条干净的路。
	mux.HandleFunc("POST /api/sites/{id}/ai/rollback", apiAuth(apiAIDeployRollback))
	mux.HandleFunc("GET /api/sites/{id}/ai/rollbacks", apiAuth(apiAIRollbackVersions))
	mux.HandleFunc("GET /api/sites/{id}/ai/settings", apiAuth(adminOnly(apiAISettingsGet)))
	mux.HandleFunc("POST /api/sites/{id}/ai/settings", apiAuth(adminOnly(apiAISettingsSet)))

	// API - 数据库
	mux.HandleFunc("GET /api/databases", apiAuth(adminOnly(apiDatabasesList)))
	mux.HandleFunc("POST /api/databases", apiAuth(adminOnly(apiDatabasesCreate)))
	mux.HandleFunc("PUT /api/databases/{id}", apiAuth(adminOnly(apiDatabasesUpdate)))
	mux.HandleFunc("DELETE /api/databases/{id}", apiAuth(adminOnly(apiDatabasesDelete)))
	mux.HandleFunc("POST /api/databases/{id}/password", apiAuth(adminOnly(apiDatabasesPassword)))
	// 外部数据库：只登记、只连测。建/删/备份一概不给——那是人家的库。
	mux.HandleFunc("POST /api/databases/external", apiAuth(adminOnly(apiDatabasesExternalCreate)))
	mux.HandleFunc("POST /api/databases/{id}/test", apiAuth(adminOnly(apiDatabasesExternalTest)))
	// 「删掉的库」：删之前自动留的备份，30 天内能捞回来。高危，只给管理员。
	mux.HandleFunc("GET /api/db-trash", apiAuth(adminOnly(apiDbTrashList)))
	mux.HandleFunc("POST /api/db-trash/{id}/restore", apiAuth(adminOnly(apiDbTrashRestore)))
	mux.HandleFunc("DELETE /api/db-trash/{id}", apiAuth(adminOnly(apiDbTrashPurge)))

	// API - 文件
	mux.HandleFunc("GET /api/files", apiAuth(adminOnly(apiFilesList)))
	mux.HandleFunc("GET /api/files/read", apiAuth(adminOnly(apiFilesRead)))
	mux.HandleFunc("POST /api/files/write", apiAuth(adminOnly(apiFilesWrite)))
	mux.HandleFunc("POST /api/files/mkdir", apiAuth(adminOnly(apiFilesMkdir)))
	mux.HandleFunc("POST /api/files/mkfile", apiAuth(adminOnly(apiFilesMkfile)))
	mux.HandleFunc("POST /api/files/delete", apiAuth(adminOnly(apiFilesDelete)))
	mux.HandleFunc("POST /api/files/rename", apiAuth(adminOnly(apiFilesRename)))
	mux.HandleFunc("POST /api/files/upload", apiAuth(adminOnly(apiFilesUpload)))
	mux.HandleFunc("POST /api/files/unzip", apiAuth(adminOnly(apiFilesUnzip)))
	mux.HandleFunc("GET /api/files/download", apiAuth(adminOnly(apiFilesDownload)))

	// API - 回收站
	mux.HandleFunc("GET /api/trash", apiAuth(adminOnly(apiTrashList)))
	mux.HandleFunc("POST /api/trash/empty", apiAuth(adminOnly(apiTrashEmpty)))
	mux.HandleFunc("POST /api/trash/{id}/restore", apiAuth(adminOnly(apiTrashRestore)))
	mux.HandleFunc("POST /api/trash/{id}/purge", apiAuth(adminOnly(apiTrashPurge)))

	// API - 文件备份
	mux.HandleFunc("GET /api/backups", apiAuth(adminOnly(apiBackupList)))
	mux.HandleFunc("POST /api/backups", apiAuth(adminOnly(apiBackupCreate)))
	mux.HandleFunc("GET /api/backups/status", apiAuth(adminOnly(apiBackupStatus)))
	mux.HandleFunc("GET /api/backup/options", apiAuth(adminOnly(apiBackupOptions)))
	mux.HandleFunc("POST /api/backups/import/upload", apiAuth(adminOnly(apiBackupImportUpload)))
	mux.HandleFunc("POST /api/backups/import/run", apiAuth(adminOnly(apiBackupImportRun)))
	mux.HandleFunc("GET /api/backups/download/{id}", apiAuth(adminOnly(apiBackupDownload)))
	mux.HandleFunc("POST /api/backups/{id}/restore", apiAuth(adminOnly(apiBackupRestore)))
	mux.HandleFunc("POST /api/backups/cleanup", apiAuth(adminOnly(apiBackupCleanup)))
	mux.HandleFunc("DELETE /api/backups/{id}", apiAuth(adminOnly(apiBackupDelete)))
	// 备份存到别处（另一块盘 / 另一台服务器）
	mux.HandleFunc("GET /api/backup/mirror", apiAuth(adminOnly(apiBackupMirrorGet)))
	mux.HandleFunc("POST /api/backup/mirror", apiAuth(adminOnly(apiBackupMirrorSave)))
	mux.HandleFunc("POST /api/backup/mirror/test", apiAuth(adminOnly(apiBackupMirrorTest)))
	mux.HandleFunc("POST /api/backup/mirror/push", apiAuth(adminOnly(apiBackupMirrorPush)))
	// 网站里能放多大：按机器档位卡图片/音频，视频一律不收
	mux.HandleFunc("GET /api/upload/limits", apiAuth(adminOnly(apiUploadLimitsGet)))
	mux.HandleFunc("POST /api/upload/limits", apiAuth(adminOnly(apiUploadLimitsSave)))
	mux.HandleFunc("GET /api/traffic/summary", apiAuth(adminOnly(apiTrafficSummary)))

	// API - 诊断包
	mux.HandleFunc("GET /api/diagnose", apiAuth(adminOnly(apiDiagnoseList)))
	mux.HandleFunc("POST /api/diagnose", apiAuth(adminOnly(apiDiagnoseCreate)))
	mux.HandleFunc("GET /api/diagnose/download/{id}", apiAuth(adminOnly(apiDiagnoseDownload)))
	mux.HandleFunc("DELETE /api/diagnose/{id}", apiAuth(adminOnly(apiDiagnoseDelete)))

	// API - 计划任务
	mux.HandleFunc("GET /api/cron", apiAuth(adminOnly(apiCronList)))
	mux.HandleFunc("POST /api/cron", apiAuth(adminOnly(apiCronAdd)))
	mux.HandleFunc("DELETE /api/cron/{id}", apiAuth(adminOnly(apiCronDelete)))
	mux.HandleFunc("POST /api/cron/{id}/toggle", apiAuth(adminOnly(apiCronToggle)))
	mux.HandleFunc("POST /api/cron/{id}/run", apiAuth(adminOnly(apiCronRun)))

	// API - 防火墙
	mux.HandleFunc("GET /api/firewall", apiAuth(adminOnly(apiFirewallList)))
	mux.HandleFunc("GET /api/firewall/status", apiAuth(adminOnly(apiFirewallStatus)))
	mux.HandleFunc("GET /api/firewall/verify", apiAuth(adminOnly(apiFirewallVerify)))
	mux.HandleFunc("POST /api/firewall", apiAuth(adminOnly(apiFirewallAdd)))
	mux.HandleFunc("POST /api/firewall/{id}/apply", apiAuth(adminOnly(apiFirewallApply)))
	mux.HandleFunc("POST /api/firewall/{id}/revoke", apiAuth(adminOnly(apiFirewallRevoke)))
	mux.HandleFunc("DELETE /api/firewall/{id}", apiAuth(adminOnly(apiFirewallDelete)))

	// API - SSL
	mux.HandleFunc("GET /api/ssl", apiAuth(anyRole(apiSSLList)))
	mux.HandleFunc("POST /api/ssl", apiAuth(adminOnly(apiSSLAdd)))
	mux.HandleFunc("DELETE /api/ssl/{id}", apiAuth(adminOnly(apiSSLDelete)))
	mux.HandleFunc("POST /api/ssl/apply", apiAuth(adminOnly(apiSSLApply)))
	mux.HandleFunc("POST /api/ssl/dns/start", apiAuth(adminOnly(apiSSLApplyDNS)))
	mux.HandleFunc("POST /api/ssl/dns/finish", apiAuth(adminOnly(apiSSLApplyDNSFinish)))
	mux.HandleFunc("GET /api/ssl/status", apiAuth(anyRole(apiSSLStatus)))
	// 申请证书时的域名候选池：把 nginx 里写着、DNS 又真指向本机的域名捞出来，
	// 省得用户对着一串空下拉框自己敲。只读，管理员才看得到站点归属。
	mux.HandleFunc("GET /api/ssl/domains", apiAuth(adminOnly(apiSSLDomains)))
	// 重装/换数据目录后，系统 nginx 里可能躺着上一版的站点配置（sanyi-*.conf）。
	// 它们是"建什么都建不了"的常见原因，得能查出来、能一键停用。
	mux.HandleFunc("GET /api/sites/orphans", apiAuth(adminOnly(apiSiteOrphans)))
	mux.HandleFunc("POST /api/sites/orphans/disable", apiAuth(adminOnly(apiSiteOrphansDisable)))
	mux.HandleFunc("POST /api/ssl/{id}/renew", apiAuth(anyRole(apiSSLRenew)))

	// 一条龙建站：域名解析过来以后，建站+签证书+地址归一一次做完。
	// 每项都能"先不做"，所以它不是"一个大按钮"，而是带确认清单的向导。
	mux.HandleFunc("GET /api/onboard/check", apiAuth(adminOnly(apiOnboardCheck)))
	mux.HandleFunc("POST /api/onboard/run", apiAuth(adminOnly(apiOnboardRun)))
	mux.HandleFunc("POST /api/onboard/repair", apiAuth(adminOnly(apiOnboardRepair)))
	mux.HandleFunc("GET /api/onboard/status", apiAuth(anyRole(apiOnboardStatus)))

	// API - Docker
	mux.HandleFunc("GET /api/docker", apiAuth(adminOnly(apiDockerList)))
	mux.HandleFunc("POST /api/docker/install", apiAuth(adminOnly(apiDockerInstall)))
	mux.HandleFunc("POST /api/docker/daemon", apiAuth(adminOnly(apiDockerDaemon)))
	mux.HandleFunc("POST /api/docker/{cid}/{action}", apiAuth(adminOnly(apiDockerCtl)))

	// API - 应用商店
	mux.HandleFunc("GET /api/market/components", apiAuth(adminOnly(apiMarketComponents)))
	mux.HandleFunc("POST /api/market/install", apiAuth(adminOnly(apiMarketInstall)))
	mux.HandleFunc("POST /api/market/wordpress", apiAuth(adminOnly(apiMarketWordpress)))

	// API - 设置
	mux.HandleFunc("GET /api/settings", apiAuth(anyRole(apiSettingsGet)))
	// AI 接入口：一套设置（地址+钥匙+模型名）三种用法，不填也不影响别的功能
	mux.HandleFunc("GET /api/assistant/settings", apiAuth(adminOnly(apiAssistantGet)))
	mux.HandleFunc("POST /api/assistant/settings", apiAuth(adminOnly(apiAssistantSave)))
	mux.HandleFunc("POST /api/assistant/test", apiAuth(adminOnly(apiAssistantTest)))
	mux.HandleFunc("POST /api/settings/panel", apiAuth(adminOnly(apiSettingsPanel)))
	mux.HandleFunc("POST /api/settings/password", apiAuth(anyRole(apiSettingsPassword)))
	mux.HandleFunc("GET /api/settings/logs", apiAuth(adminOnly(apiSettingsLogs)))
	// nginx 旧配置备份：列一下、整批收拾（挪进子目录，不删）
	mux.HandleFunc("GET /api/settings/nginx-oldconfs", apiAuth(adminOnly(apiNginxOldConfsList)))
	mux.HandleFunc("POST /api/settings/nginx-oldconfs/clean", apiAuth(adminOnly(apiNginxOldConfsClean)))
	// 系统操作保护：档位 + 这台机器上不归面板管的站和库
	mux.HandleFunc("GET /api/guard/status", apiAuth(adminOnly(apiGuardStatus)))
	// 对外 API 令牌（只有登录着的管理员能管，令牌自己进不来）
	mux.HandleFunc("GET /api/tokens", apiAuth(adminOnly(apiTokensList)))
	mux.HandleFunc("POST /api/tokens", apiAuth(adminOnly(apiTokensCreate)))
	mux.HandleFunc("POST /api/tokens/{id}/revoke", apiAuth(adminOnly(apiTokensRevoke)))
	mux.HandleFunc("DELETE /api/tokens/{id}", apiAuth(adminOnly(apiTokensDelete)))
	// 令牌调用账：逐条明细 + 按天/按租户汇总，都只在面板上给人看
	mux.HandleFunc("GET /api/audit", apiAuth(adminOnly(apiAuditList)))
	mux.HandleFunc("GET /api/tokens/usage", apiAuth(adminOnly(apiTokenUsage)))
	// /api/ 底下的漏网请求兜一句人话。
	// 以前路径写错（比如把 /api/system/overview 写成 /api/system/disk）
	// 会掉进页面兜底，给客户端回一个 302 跳登录页——对方只会以为是钥匙失效，
	// 其实是接口名写错了，翻半天翻不出来。
	// 具体路由都比这个模式更具体，Go 1.22 的多路复用器会先命中它们。
	apiNotFound := func(w http.ResponseWriter, r *http.Request) {
		errJSON(w, http.StatusNotFound, codeNotFound,
			"没这个接口："+r.URL.Path+"。清单见 /api/v1/openapi.json，或翻面板里的《对外API说明》")
	}
	// 必须按方法逐个注册：不带方法的 "/api/" 跟页面兜底的 "GET /"
	// 在 Go 1.22 的多路复用器里判不出谁优先，启动就 panic。
	for _, m := range []string{"GET ", "POST ", "PUT ", "PATCH ", "DELETE "} {
		mux.HandleFunc(m+"/api/", apiNotFound)
	}
	mux.HandleFunc("GET /api/settings/https", apiAuth(adminOnly(apiPanelHTTPSStatus)))
	mux.HandleFunc("GET /api/security/check", apiAuth(adminOnly(apiSecurityCheck)))
	mux.HandleFunc("POST /api/settings/https/enable", apiAuth(adminOnly(apiPanelHTTPSEnable)))
	mux.HandleFunc("POST /api/settings/https/disable", apiAuth(adminOnly(apiPanelHTTPSDisable)))

	// API - 账号（管理员专属）
	mux.HandleFunc("GET /api/users", apiAuth(adminOnly(apiUsersList)))
	mux.HandleFunc("POST /api/users", apiAuth(adminOnly(apiUsersAdd)))
	mux.HandleFunc("PUT /api/users/{id}", apiAuth(adminOnly(apiUsersUpdate)))
	mux.HandleFunc("DELETE /api/users/{id}", apiAuth(adminOnly(apiUsersDelete)))
	mux.HandleFunc("POST /api/settings/multi_user", apiAuth(adminOnly(apiMultiUserToggle)))

	// 网站日志：只读。日志里带访客 IP 和请求地址，先只给管理员
	mux.HandleFunc("GET /api/logs", apiAuth(adminOnly(apiLogFiles)))
	mux.HandleFunc("GET /api/logs/read", apiAuth(adminOnly(apiLogRead)))
	mux.HandleFunc("GET /api/logs/download", apiAuth(adminOnly(apiLogDownload)))

	// 静态资源
	// 升级面板时 css/js 的文件名不变，浏览器要是死抱着旧缓存不放，界面就会花。
	// 这里让浏览器每次都回服务器问一句"变了吗"：没变回 304，几乎不耗流量。
	staticFS := http.StripPrefix("/static/", http.FileServer(http.Dir(StaticDir)))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		staticFS.ServeHTTP(w, r)
	})

	// 404
	mux.HandleFunc("/", handle404)

	return mux
}

// buildHandler 组装最终对外 Handler：
// 安全头 → 错误记账 → panic 兜底 → 全局数据锁 → 路由。
//
// 记账必须夹在 panic 兜底外面：里面那层已经把 panic 变成 500 了，
// 外面这层只看最终状态码，不用再操心并发和崩溃。
func buildHandler() http.Handler {
	// 顺序有讲究：apiVersionAlias 必须在 storeGuard 外面。里面的锁策略、
	// 只读拦截、路径豁免全是按 "/api/xxx" 判的，改写晚一步就全落空。
	return securityHeaders(recordErrors(recoverPanic(apiVersionAlias(storeGuard(newServer())))))
}

// apiVersionAlias 让 /api/v1/xxx 走 /api/xxx 那一套。
//
// 为什么用改写而不是把每条路由再注册一遍：注册两遍等于开两个入口各自演化，
// 迟早出现"v1 能用、老路径不能"这种分裂；改写只有一处，永远同一套逻辑、
// 同一套权限判断、同一套错误码。查询串原样带过去。
//
// openapi.json 单独放过：它是这个前缀下唯一一个"新东西"，没有老路径对应。
func apiVersionAlias(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/api/v1"
		if r.URL.Path == prefix+"/openapi.json" || !strings.HasPrefix(r.URL.Path, prefix+"/") {
			next.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/api" + strings.TrimPrefix(r.URL.Path, prefix)
		r2.RequestURI = r2.URL.Path
		if r.URL.RawQuery != "" {
			r2.RequestURI += "?" + r.URL.RawQuery
		}
		next.ServeHTTP(w, r2)
	})
}
