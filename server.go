// HTTP 服务器：路由、会话中间件、模板渲染、静态资源。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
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
	FwAvailable bool
	FwMsg       string
	FwKind      string
	FwNote      string
	FwApplied   int
	FwStale     int
	FwPanelPort int
	// 开机补回这块：能不能开、开没开、为什么不能开
	FwPersistOn   bool
	FwPersistCan  bool
	FwPersistNote string
	AllowCount    int
	ValidCount    int
	ExpiredCount  int
	// 证书台账还在、磁盘上的证书文件没了的张数（现场算）。
	// 不算进"有效"：那种证件 nginx 用不了，说"有效"是骗人。
	GoneCount int
	// 是否仍在使用出厂默认密码（前端显示安全警示条）
	DefaultPassInUse bool
	// 首页「新手三步」进度用
	SiteCount int
	CertCount int
	// 首页「今天要做什么」：最多三条，数据来自告警缓存、证书张数、备份台账。
	Todos []TodoItem
	// 被用户按下「先不管」、还没到期的条数；页面据此给一个恢复入口。
	TodoHidden int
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
	// Help 是「使用说明」页的数据（章节目录、当前章、搜索结果）。
	Help *helpPageView
	// ClientHelp 是客户版「使用说明」的数据（只有第 13 章那一本）。
	ClientHelp *clientHelpView
	// HelpLink 是顶栏那个「这一页怎么用」跳去的地址；空串就不显示按钮。
	HelpLink string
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
	clientSet         = map[string]bool{"client_sites": true, "client_renewals": true, "client_help": true}
	pageTmpls         = map[string]*template.Template{}
	tmplMu            sync.Mutex
)

// readTemplate 读一个模板文件。读不到就如实报错，不要拿空字符串冒充——
// 空内容 Parse("") 是"成功"的，页面会渲染成一片空白还回 200，
// 排查的人只会以为"面板坏了"，看不出是 web 目录没跟上程序。
func readTemplate(name string) (string, error) {
	path := filepath.Join(TemplateDir, name+".html")
	b, err := os.ReadFile(path) // #nosec G304 -- 模板名是本程序内部常量（base/login/404 等），不来自请求
	if err != nil {
		return "", fmt.Errorf("读不到页面模板 %s（%s）：%w", name+".html", path, err)
	}
	if len(b) == 0 {
		return "", fmt.Errorf("页面模板 %s 是空文件（%s）", name+".html", path)
	}
	return string(b), nil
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

func getPageTemplate(page string) (*template.Template, error) {
	tmplMu.Lock()
	defer tmplMu.Unlock()
	if t, ok := pageTmpls[page]; ok {
		return t, nil
	}
	body, err := readTemplate(page)
	if err != nil {
		return nil, err
	}
	var t *template.Template
	if standaloneSet[page] {
		// 独立整页（登录/404/500）：顶层模板名用页面名
		t, err = template.New(page).Funcs(funcs()).Parse(body)
		if err != nil {
			return nil, fmt.Errorf("页面模板 %s.html 语法有问题：%w", page, err)
		}
	} else {
		shell := "base"
		if clientSet[page] {
			// 客户后台：client_base 壳
			shell = "client_base"
		}
		shellBody, err := readTemplate(shell)
		if err != nil {
			return nil, err
		}
		t, err = template.New("sanyi").Funcs(funcs()).Parse(shellBody)
		if err != nil {
			return nil, fmt.Errorf("外壳模板 %s.html 语法有问题：%w", shell, err)
		}
		if _, err := t.Parse(body); err != nil {
			return nil, fmt.Errorf("页面模板 %s.html 语法有问题：%w", page, err)
		}
	}
	pageTmpls[page] = t
	return t, nil
}

// templateBrokenPage 是"模板文件缺了/坏了"时给用户看的那一屏。
//
// 以前这种情况渲染出来是一片空白、状态码还是 200：用户以为面板死了，
// 排查的人也不知道是"只换了程序、没同步 web 目录"这种最常见的原因。
// 现在老老实实回 500，把缺哪个文件、该往哪儿补写在上面。
func templateBrokenPage(w http.ResponseWriter, page string, cause error) {
	log.Printf("页面 %s 出不来：%v", page, cause)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>页面缺文件 - %s</title>
<style>
body{margin:0;padding:40px 20px;font:15px/1.8 -apple-system,"PingFang SC","Microsoft YaHei",sans-serif;background:#f6f7f9;color:#222}
.box{max-width:640px;margin:0 auto;background:#fff;border:1px solid #e6e8eb;border-radius:10px;padding:26px 28px}
h1{font-size:19px;margin:0 0 14px}
p{margin:0 0 12px}
code{background:#f2f3f5;padding:1px 5px;border-radius:4px;font-size:13px}
.hint{color:#555;font-size:14px}
</style></head><body><div class="box">
<h1>这个页面打不开：页面文件不全</h1>
<p>面板程序是好的，缺的是页面模板文件（%s）。这种情况几乎都是<b>只换了程序、没同步 web 目录</b>造成的。</p>
<p class="hint">怎么补：把安装包里 <code>web</code> 整个目录覆盖到面板目录下（跟程序放一起），
或者重跑一次安装脚本，然后重启面板服务。</p>
<p class="hint">具体原因：<code>%s</code></p>
<p class="hint">补完还不行，就把这句话连同面板日志一起发出来。</p>
</div></body></html>`, htmlEscape(PanelName), htmlEscape(page), htmlEscape(cause.Error()))
}

// htmlEscape 只为上面那一屏准备：那几处内容里有变量，不能直接拼进 HTML。
func htmlEscape(s string) string {
	return html.EscapeString(s)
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
	t, err := getPageTemplate(page)
	if err != nil {
		templateBrokenPage(w, page, err)
		return
	}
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
	// 每个功能页头顶挂一个「这一页怎么用」，指到说明书里讲它的那一节。
	// 说明书编在二进制里，所以这里查得到就一定跳得过去。
	// 客户后台翻的是另一本（第 13 章，客户版布局），别把他指到管理端的 /help。
	if clientSet[page] {
		data.HelpLink = clientHelpLink(page)
	} else {
		data.HelpLink = helpLink(page)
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
		sess := authReadSession(r)
		var apiTok *APIToken
		if sess == nil {
			if plain := tokenFromRequest(r); plain != "" {
				found := authFindToken(r, plain)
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
					authSave(r)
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
			if u := authCurrentUser(r); needsTerms(u) && r.URL.Path != "/api/agree" {
				errJSON(w, http.StatusForbidden, codeForbidden, "还没看完开工前那四句话，回面板点一下同意再来")
				return
			}
		}
		// 初始密码没改之前，只放开设置相关的接口（改密、看日志），
		// 其它接口一律拒绝，避免拿着初始密码就能建站、删库。
		// /api/agree 也放开：新装机默认"没同意 + 还在用初始密码"，两个闸门要是
		// 互相锁住（同意要改密、改密要同意），人就被关在门外进不来。
		if db != nil && authSetting(r, "default_password_in_use") == "1" &&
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
// loginExemptFromGlobalLock 判断这条请求要不要绕开全局锁。
// 单独抽成函数是为了能被测试钉住：谁把 /login 挪回全局写锁，
// "一个人登录、全站排队"就会悄悄回来，而且不报任何错。
func loginExemptFromGlobalLock(method, path string) bool {
	return method == http.MethodPost && path == "/login"
}

// selfLockKey 给"自己管锁"的请求打个标记。
//
// storeGuard 不替这些请求拿全局锁（它们要么慢、要么内部还要再拿一遍），
// 但 apiAuth 在它们里面仍要读用户表和令牌表——一点不锁就会跟并发写请求
// 抢内存，历史上就是这么崩过。所以 apiAuth 看到这个标记，会自己套一把读锁。
const selfLockKey ctxKey = 2

func storeLockSelfManaged(r *http.Request) bool {
	v, _ := r.Context().Value(selfLockKey).(bool)
	return v
}

func markSelfLocked(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), selfLockKey, true))
}

// pathSelfLocked 列出"锁由 handler 自己管理"的路径，以及为什么。
// 这里必须和 storeGuard 里的豁免分支保持一致：判定为 true 的请求，
// apiAuth 会自己拿读锁去读台账，不会再有人替它挡住并发写。
func pathSelfLocked(method, path string) bool {
	// 登录：验密码是 bcrypt，几十到几百毫秒。整段占写锁 = 一个人登录全站排队。
	if loginExemptFromGlobalLock(method, path) {
		return true
	}
	// 立即执行计划任务：可能跑很久，handler 内部精细加锁。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/cron/") && strings.HasSuffix(path, "/run") {
		return true
	}
	// 列/清"台账里没有的定时片段"：读 /etc/cron.d、删几个小文件，但如果外面还拿着写锁，
	// 就会让"打开定时任务页"跟全站写请求一起排队。
	if method == http.MethodGet && path == "/api/cron/orphans" {
		return true
	}
	if method == http.MethodPost && path == "/api/cron/orphans/purge" {
		return true
	}
	// 查更新要发外网请求（6~10 秒），升级要下载十来兆，都不碰台账。
	if strings.HasPrefix(path, "/api/update/") {
		return true
	}
	// 查"域名指向谁"要连外网跟跳转，最长几秒，也不改台账。
	if method == http.MethodGet && strings.HasSuffix(path, "/upstream") {
		return true
	}
	// 手动告警扫描：站点多时要十几秒，而且它自己会拿读锁（写锁里再拿读锁直接锁死）。
	if method == http.MethodPost && path == "/api/alerts/scan" {
		return true
	}
	// 清空回收站 / 清回收站里没记录的那堆：可能删几个 G，占着写锁就是全站陪着等。
	// handler 删文件在锁外，改台账自己拿一小段写锁。
	if method == http.MethodPost && (path == "/api/trash/empty" || path == "/api/trash/orphans/purge") {
		return true
	}
	// 彻底删除一条回收站记录：可能是个几个 G 的整站目录，删到一半也得好几秒。
	// 占着写锁删，全站陪着等；handler 里删文件不持锁、记账自己拿锁。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/trash/") && strings.HasSuffix(path, "/purge") {
		return true
	}
	// 删库：先导出（大库几十秒到几分钟）再 DROP，都是外部命令。删文件、导库在锁外，
	// 台账自己拿一小段写锁。
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/databases/") {
		return true
	}
	// 彻底删掉一条库备份：可能是个几百兆的 .sql.gz，删文件在锁外，记账自己拿锁。
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/db-trash/") {
		return true
	}
	// 列网站目录里不归面板管的东西：要 Walk 几万个文件数大小，占着读锁
	// 就是"打开网站页、全站写请求跟着排队"。handler 自己抄一眼台账就去扫盘。
	if method == http.MethodGet && path == "/api/sites/orphans/dirs" {
		return true
	}
	// 清掉这些目录：可能几个 G，删文件在锁外，记账自己拿一小段写锁。
	if method == http.MethodPost && path == "/api/sites/orphans/dirs/purge" {
		return true
	}
	// 站点隔离的残留（池文件、专用账号、私有目录）：要扫几个池目录、读一遍 /etc/passwd，
	// 清的时候还要 userdel + reload php-fpm，都是外部动作。台账只抄一眼，活全在锁外。
	if (method == http.MethodGet && path == "/api/sites/orphans/isolation") ||
		(method == http.MethodPost && path == "/api/sites/orphans/isolation/purge") {
		return true
	}
	// 应用托管里的孤儿服务：每个单元都要问 systemd、查账号，清的时候还要 stop/disable/userdel，
	// 单元多就是好几秒。台账只抄一眼，活全在锁外。
	if (method == http.MethodGet && path == "/api/apps/orphans") ||
		(method == http.MethodPost && path == "/api/apps/orphans/purge") {
		return true
	}
	// 停用野站配置：改名 + nginx -t + reload 三段都在锁外，读锁只扫一眼台账、
	// 写锁只记一条日志。以前整段占着写锁，孤儿多的时候全站陪着排队。
	if method == http.MethodPost && path == "/api/sites/orphans/disable" {
		return true
	}
	// 面板内 AI 对话：一次问话要等外网模型回话（十来秒），还可能连着查两三样再回，
	// 整段占着全局写锁就是"一个人问机器，全站排队"。工具自己拿一小段读锁抄数据。
	if method == http.MethodPost && path == "/api/ai/chat" {
		return true
	}
	// 搬迁扫描（几万个文件算大小）与迁移包上传（解压几百 MB），都不改台账。
	if path == "/api/migrate/scan" || path == "/api/migrate/upload" {
		return true
	}
	// AI 预检：收 20MB 包、解 100MB，只在隔离区里动。
	if method == http.MethodPost && aiDeployCheckPath.MatchString(path) {
		return true
	}
	// AI 部署整段：要换目录、连本机 nginx 验证，十几秒起步；
	// 而且这些 handler 自己会拿读写锁，外层再套写锁就是同一把锁重入。
	if aiDeployAnyPath.MatchString(path) {
		return true
	}
	// /mcp：锁挪进 handleMCPCall 里按工具拿。
	if path == "/mcp" {
		return true
	}
	// 传文件、解压：真正的慢活在锁外面做（读请求体、写磁盘、跑 tar/unzip），
	// 台账只在最后记一条操作日志。以前整段占着写锁，传一个 30MB 包
	// 就把面板冻住 1.9 秒，传几百兆的整站包等于几分钟打不开。
	if method == http.MethodPost && path == "/api/files/upload" {
		return true
	}
	if method == http.MethodPost && path == "/api/files/unzip" {
		return true
	}
	// 提上一层：跟解压同一类活（一次 rename 一整棵树），而且 handler 自己要拿
	// 写锁记一条操作日志——外层再套写锁就是同一把锁重入，当场自锁死。
	// 这条是真机上撞出来的：文件搬完了、响应回不来、之后所有请求全部等锁超时。
	if method == http.MethodPost && path == "/api/files/lift" {
		return true
	}
	// 导出备份（打包成 zip）：几份几百兆，边打边发；台账只在校验编号时读一眼、
	// 最后记一条日志。占了全局锁就是"有人在下载备份，全站等它"。
	if method == http.MethodGet && path == "/api/backups/export" {
		return true
	}
	// 手动导出数据库：dump 一个几百兆的库要几分钟，还可能要写用户指定目录。
	// 台账只在开导前读一眼库名、导完记一条；占着全局锁就是"导一个库全站等它"。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/databases/") && strings.HasSuffix(path, "/export") {
		return true
	}
	// 改密码：验原密码和算新哈希都是 bcrypt，一次 0.4~0.5 秒。
	// 整段占着写锁，就是"谁改密码谁让全站等半秒"。锁内只做三件事：
	// 抄哈希 / 复核哈希没被改过 / 换令牌，bcrypt 全在锁外。
	if method == http.MethodPost && path == "/api/settings/password" {
		return true
	}
	// 建站：发布那一段（nginx -t / reload / 等 400ms 验真）在锁外，
	// handler 自己拿"读锁校验 → 写锁记账"。两个建站之间用 siteCreateMu 排队。
	if method == http.MethodPost && (path == "/api/sites" || path == "/api/sites/paste") {
		return true
	}
	// 删站：摘 nginx 配置 + reload + 等 400ms 验真（测试机实测占锁 435ms）。
	// 锁外摘配置，锁里只做"目录挪回收站 + 删台账 + 吊销令牌"。
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/sites/") {
		return true
	}
	// 改站（PUT）：重写配置 + nginx -t + reload + 等 400ms 验真，跟建站删站一样
	// 是"改 nginx 配置"的活。已全部挪到锁外，锁里只复核"没人动过"再落账。
	if method == http.MethodPut && strings.HasPrefix(path, "/api/sites/") {
		return true
	}
	// 常用软件页的「一键 WordPress」也是建站：发布那半秒挪到锁外，
	// 真正的装库装 WordPress 本来就在后台任务里。以前整段占写锁，点一次全站等半秒。
	if method == http.MethodPost && path == "/api/market/wordpress" {
		return true
	}
	// 站点启停：启用要重发配置 + reload + 等 400ms 验真，停用要摘配置 + reload + 验真。
	// 以前整段占写锁，停一个站全站等半秒。handler 自己拿"读锁抄 → 锁外动 nginx → 写锁复核落账"。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/sites/") &&
		strings.HasSuffix(path, "/toggle") {
		return true
	}
	// 补站点目录：handler 里要读台账、还要跟建站排同一队，锁得自己管。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/sites/") &&
		strings.HasSuffix(path, "/repair-dir") {
		return true
	}
	// 存量站一键改独立运行：接口只占坑就回话，真活在后台上跑。但它一开始要读
	// 一遍台账挑出哪些站没独立——外层的 storeGuard 若先拿了写锁，这里再要读锁
	// 就是同一把锁重入（12-20 冻面板那条老路）。所以锁交给 handler 自己管。
	if method == http.MethodPost && path == "/api/sites/isolate-all" {
		return true
	}
	// 把 PHP 从网页服务器身份里拆出来：同样只占坑就回话，活在后台上跑；
	// 而且开头要读一遍台账和池文件，外层先拿写锁就会自锁。
	if method == http.MethodPost && path == "/api/sites/shared-identity" {
		return true
	}
	// 装 PHP 扩展：装包几分钟，现在丢后台任务，接口本身只做校验就回话。
	if method == http.MethodPost && path == "/api/php/extensions" {
		return true
	}
	// Docker 这三件：装 Docker 要 dnf 装几百兆、起服务要等十几秒、
	// 启停容器等 docker 回话（慢的时候几十秒）。现在都丢后台任务，handler 只做校验和占坑。
	if method == http.MethodPost && (path == "/api/docker/install" || path == "/api/docker/daemon" ||
		(strings.HasPrefix(path, "/api/docker/") && strings.Count(path, "/") == 4)) {
		return true
	}
	// 查 Docker 列表：dockerInstalled/dockerDaemonOK/dockerListContainers 全是敲 docker 命令，
	// 机器上容器多了能敲好几秒，而且根本不碰台账。以前它整段挂着全局读锁，
	// 2026-12-20 实测一次占锁 248ms——这期间任何要写锁的动作（建站、改配置）都得排队。
	// 让 handler 自己管锁：apiAuth 只为查会话拿一下读锁，敲 docker 全在锁外。
	if method == http.MethodGet && path == "/api/docker" {
		return true
	}
	// 异地备份的「测一下 / 马上送」「看桶里有什么 / 拉回来」：全是等外网，
	// 传一份几十上百兆、拉一份也要几分钟。以前整段占着全局写锁，传备份期间整站排队。
	// 现在 handler 自己做网络活，台账只在末尾记一笔时拿一下写锁。
	if strings.HasPrefix(path, "/api/backup/mirror/") &&
		(method == http.MethodPost || method == http.MethodGet) &&
		(path != "/api/backup/mirror") {
		// 只有 GET/POST /api/backup/mirror 本身（读配置、存配置）仍走全局锁，其余自己管
		return true
	}
	// 打诊断包：要跑一堆命令读系统、再把日志和 nginx 配置打成 tar.gz，
	// 站点和日志多了十几秒起步。现在丢后台任务，接口只做校验和占坑。
	if method == http.MethodPost && path == "/api/diagnose" {
		return true
	}
	// 改 PHP 设置：写 php.ini / 进程池 + reload + 等 1.2 秒看进程活没活。
	// handler 用自己的 phpOpMu 排队，台账只在最后记一条日志时拿一下写锁。
	if method == http.MethodPost && path == "/api/php/settings" {
		return true
	}
	return false
}

// storeGuard：面板数据是内存切片 + JSON 落盘，多请求并发读写会触发
// "concurrent map read and map write" 直接崩进程，或写坏数据。
// 统一用读写锁包住整个 mux：GET/HEAD 走读锁（可并发），写请求串行。
// isStaticAsset 判断这条请求是不是纯静态文件：不读台账、不写台账，可以不进全局锁。
// 只放两类：/static/ 下的一切（含说明书截图 /static/help/），和站点图标兜底。
// 注意 /brand/logo 不算：它要去设置里查有没有上传白标 logo，得走锁。
func isStaticAsset(path string) bool {
	if strings.HasPrefix(path, "/static/") {
		return true
	}
	return path == "/favicon.ico"
}

// jsonBodyGuard：JSON 接口的请求体先过一遍。
//
// 以前 jsonBody 解析失败只是回一个空 map，接口照自己的"传了才改"逻辑往下走，
// 于是坏 JSON、超 1MB 的 body 都会拿到 200 和一句"已保存"——面板说存了，
// 其实一个字节都没动。这种"说得比做得多"的回应比直接报错更伤人：
// 用户以为改好了，回头发现没生效，再也不知道该信哪一句。
//
// 所以在这里挡：正文超过上限回 413，解析不了回 400 并说清哪里不对，
// 而且正文要原样放回去给下游读（jsonBody、r.FormValue 都还得能用）。
// 只认 Content-Type 里写着 application/json 的请求：表单登录、multipart 上传、
// 纯文本粘贴都不受影响，行为跟原来完全一样。
func jsonBodyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, jsonBodyMaxLen+1))
		_ = r.Body.Close()
		if err != nil {
			errJSON(w, http.StatusBadRequest, codeBadParam, "请求体没读全（连接断在中途），这一次什么都没改，重发一次")
			return
		}
		if len(body) > jsonBodyMaxLen {
			errJSON(w, http.StatusRequestEntityTooLarge, codeTooLarge, fmt.Sprintf("请求内容太大了（超过 %d KB），面板不收这么大的 JSON；要传文件请走上传", jsonBodyMaxLen/1024))
			return
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var probe any
			if jerr := json.Unmarshal(body, &probe); jerr != nil {
				errJSON(w, http.StatusBadRequest, codeBadParam, fmt.Sprintf("发过来的不是合法的 JSON（%v），这一次什么都没改——检查一下引号、逗号和末尾多不多逗号", jerr))
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// jsonBodyMaxLen 单个 JSON 请求体的上限，跟 jsonBody 里 LimitReader 同一个数。
const jsonBodyMaxLen = 1 << 20

func storeGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 先给"自己管锁"的请求打标，apiAuth 据此决定要不要自己拿读锁。
		selfLocked := pathSelfLocked(r.Method, r.URL.Path)
		if selfLocked {
			r = markSelfLocked(r)
		}
		// 健康检查不碰台账，必须绕开全局锁，两个原因：
		// 1) 面板开启 HTTPS 时的自检就是打到 /healthz，如果不豁免，
		//    自检会卡在它自己持有的写锁上，非死即超时；
		// 2) 外部监控探活也不该被面板的长写操作（建站、备份）连带卡死。
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		// 静态资源（css / js / 说明书截图 / 站点图标）一个字节都不碰台账，没有理由排队。
		// 它们以前也拿读锁，而且是"进锁 → 读文件 → 往慢客户端写"整段不撒手：
		// 测试机日志里 `GET /static/help/xxx.png` 占着锁 1.5~3.4 秒，说明书一开就十几张，
		// 这期间任何保存动作都得在外面等。读锁能并发、写锁不能，所以真正被堵的是写请求。
		if isStaticAsset(r.URL.Path) {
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
		// 自己管锁的请求，这里一律不加锁——但已经打过标记了（apiAuth 会自己补读锁）。
		//
		// 「谁自管锁」只有一个出处：上面的 pathSelfLocked。这里只认它的结果，
		// 不再按路径另列一份名单。
		//
		// 2026-12-20 清掉了这里原来那批逐条内联的豁免分支（跑计划任务、登录、
		// 查更新、域名指向、告警扫描、搬迁扫描与传包、AI 预检与部署、/mcp、上传解压、
		// 改密码、建站/改站/删站/启停、一键 WordPress、PHP 扩展与设置、Docker）。
		// 它们排在 return 后面，一句都执行不到，纯死代码；留着最坏的后果是让人以为
		// "豁免要在两处都写一遍"，然后只改一处——那就正好是 2026-12-20 在测试机上
		// 真踩过的那次自锁（拿着写锁再去要读锁，整个面板连 /api/sites 都不回）。
		//
		// 下面只剩两条真正特殊的：备份下单（要读锁不要写锁）、登出（GET 但要写锁）。
		if selfLocked {
			next.ServeHTTP(w, r)
			return
		}
		// 创建备份：真正的打包已经交给后台任务（backup_job.go），这里只下单。
		// 注意这里给的是读锁、不是完全不锁：storeGuard 在 apiAuth 外层，
		// 鉴权要读用户表和令牌表，一点不锁就会跟并发写请求抢内存（历史上崩过）。
		// 下单本身毫秒级，台账由后台任务自己单独持写锁写，不用整段占写锁。
		if r.Method == http.MethodPost && r.URL.Path == "/api/backups" {
			if !waitStoreLock(r, false) {
				storeBusy(w, r)
				return
			}
			defer storeMu.RUnlock()
			next.ServeHTTP(w, r)
			return
		}
		// 登出虽然挂在 GET 上，但它要作废服务端会话令牌（写台账），
		// 所以必须走写锁。当成只读请求处理会让它在读锁改 Users，跟别的请求抢内存。
		if r.URL.Path == "/logout" {
			st := time.Now()
			if !waitStoreLock(r, true) {
				storeBusy(w, r)
				return
			}
			done := lockTiming(r.Method, r.URL.Path, true, st)
			defer done()
			defer storeMu.Unlock()
			next.ServeHTTP(w, r)
			return
		}
		// 等锁最多 storeLockWait 秒：等不到就回 503「面板正忙」，不再无限期转圈。
		// 这段话写在 lock_bound.go 的头顶，那里也解释了为什么。
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			st := time.Now()
			if !waitStoreLock(r, false) {
				storeBusy(w, r)
				return
			}
			done := lockTiming(r.Method, r.URL.Path, false, st)
			defer done()
			defer storeMu.RUnlock()
		} else {
			st := time.Now()
			if !waitStoreLock(r, true) {
				storeBusy(w, r)
				return
			}
			done := lockTiming(r.Method, r.URL.Path, true, st)
			defer done()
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
	// 首页提示「先不管」：只给管理员（忽略是整块面板一份，客户不该影响别人的首页）
	mux.HandleFunc("POST /api/todos/dismiss", apiAuth(adminOnly(apiTodoDismiss)))
	mux.HandleFunc("POST /api/todos/restore", apiAuth(adminOnly(apiTodoRestore)))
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
	mux.HandleFunc("GET /client/help", pageAuth(handleClientHelp))
	mux.HandleFunc("GET /databases", pageAuthAdmin(handleDatabases))
	// 文件页：管理员看整个网站目录，站点管理员只看自己那个站（范围在 files_scope.go 里算）
	mux.HandleFunc("GET /files", pageAuthFiles(handleFiles))
	mux.HandleFunc("GET /logs", pageAuthAdmin(handleLogs))
	mux.HandleFunc("GET /trash", pageAuthAdmin(handleTrash))
	mux.HandleFunc("GET /backup", pageAuthAdmin(handleBackup))
	mux.HandleFunc("GET /migrate", pageAuthAdmin(handleMigrate))
	mux.HandleFunc("GET /cron", pageAuthAdmin(handleCron))
	mux.HandleFunc("GET /firewall", pageAuthAdmin(handleFirewall))
	mux.HandleFunc("GET /ssl", pageAuth(handleSSL))
	mux.HandleFunc("GET /docker", pageAuthAdmin(handleDocker))
	mux.HandleFunc("GET /apps", pageAuthAdmin(handleApps))
	// 应用托管：反代规则由面板生成、发布、启动自检补建
	mux.HandleFunc("GET /hosting", pageAuthAdmin(handleHosting))
	mux.HandleFunc("GET /php", pageAuthAdmin(handlePHP))
	mux.HandleFunc("GET /settings", pageAuthAdmin(handleSettings))
	// 使用说明：说明书编在二进制里，客户账号看不到（讲的全是管理区怎么用）
	mux.HandleFunc("GET /help", pageAuthAdmin(handleHelp))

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
	mux.HandleFunc("GET /api/apps", apiAuth(adminOnly(apiAppList)))
	// 台账里没有、机器上还留着的应用服务：列出来、能清。见 app_orphan.go
	mux.HandleFunc("GET /api/apps/orphans", apiAuth(adminOnly(apiAppOrphans)))
	mux.HandleFunc("POST /api/apps/orphans/purge", apiAuth(adminOnly(apiAppOrphansPurge)))
	mux.HandleFunc("POST /api/apps", apiAuth(adminOnly(apiAppCreate)))
	mux.HandleFunc("POST /api/apps/{id}/update", apiAuth(adminOnly(apiAppUpdate)))
	mux.HandleFunc("POST /api/apps/{id}/delete", apiAuth(adminOnly(apiAppDelete)))
	mux.HandleFunc("POST /api/apps/{id}/republish", apiAuth(adminOnly(apiAppRepublish)))
	mux.HandleFunc("GET /api/apps/{id}/service", apiAuth(adminOnly(apiAppServiceState)))
	mux.HandleFunc("POST /api/apps/{id}/service/{action}", apiAuth(adminOnly(apiAppServiceAction)))
	mux.HandleFunc("GET /api/apps/{id}/service/logs", apiAuth(adminOnly(apiAppServiceLogs)))
	mux.HandleFunc("GET /api/apps/{id}/health", apiAuth(adminOnly(apiAppHealth)))
	mux.HandleFunc("GET /api/apps/{id}/db", apiAuth(adminOnly(apiAppDbEnv)))
	mux.HandleFunc("POST /api/apps/{id}/db/rewrite", apiAuth(adminOnly(apiAppDbRewrite)))
	mux.HandleFunc("GET /api/php/versions", apiAuth(adminOnly(apiPHPVersions)))
	// PHP 设置页：读/改 php.ini 和进程池。改系统文件的活，只给管理员
	mux.HandleFunc("GET /api/php/settings", apiAuth(adminOnly(apiPHPSettings)))
	mux.HandleFunc("POST /api/php/settings", apiAuth(adminOnly(apiPHPSettingsSave)))
	// 模拟一台机器：只算不回写。买机/迁机前先看看"32 核 64G 会配成什么样"
	mux.HandleFunc("POST /api/capacity/preview", apiAuth(adminOnly(apiCapacityPreview)))
	// 数据库容量：账上给多少 vs 实际跑着多少；写进配置；重启让它生效（重启要人点）
	mux.HandleFunc("GET /api/capacity/db", apiAuth(adminOnly(apiDBCapacityStatus)))
	mux.HandleFunc("POST /api/capacity/db/apply", apiAuth(adminOnly(apiDBCapacityApply)))
	mux.HandleFunc("POST /api/capacity/db/restart", apiAuth(adminOnly(apiDBCapacityRestart)))
	mux.HandleFunc("GET /api/php/extensions", apiAuth(adminOnly(apiPHPExtList)))
	mux.HandleFunc("POST /api/php/extensions", apiAuth(adminOnly(apiPHPExtInstall)))
	// 装一个新 PHP 版本：装系统包，只给管理员，并且受系统操作闸门管
	mux.HandleFunc("GET /api/php/install", apiAuth(adminOnly(apiPHPInstallGet)))
	mux.HandleFunc("POST /api/php/install", apiAuth(adminOnly(apiPHPInstallStart)))
	mux.HandleFunc("GET /api/sites", apiAuth(anyRole(apiSitesList)))
	mux.HandleFunc("POST /api/sites", apiAuth(adminOnly(apiSitesAdd)))
	// 粘贴网页建站：粘一整页 HTML，建站和上线一步做完
	mux.HandleFunc("POST /api/sites/paste", apiAuth(adminOnly(apiSitesPaste)))
	// 存量站一键改独立运行：真活（useradd、写池、reload php-fpm、改属主、重发配置）
	// 要几十秒，丢后台任务跑，接口只占坑。进度与结果走下面那个 GET。
	mux.HandleFunc("POST /api/sites/isolate-all", apiAuth(adminOnly(apiSitesIsolateAll)))
	mux.HandleFunc("GET /api/sites/isolate-all/job", apiAuth(adminOnly(apiSitesIsolateAllJob)))
	// 把 PHP 从网页服务器身份里拆出来（只做一次，机器级）：建 sw_shared、换共享池、
	// 把共用身份那些站的文件属主交给它。慢活在后台，接口只占坑。
	mux.HandleFunc("POST /api/sites/shared-identity", apiAuth(adminOnly(apiSitesSharedIdentity)))
	mux.HandleFunc("GET /api/sites/shared-identity/job", apiAuth(adminOnly(apiSitesSharedIdentityJob)))
	mux.HandleFunc("DELETE /api/sites/{id}", apiAuth(adminOnly(apiSitesDelete)))
	mux.HandleFunc("PUT /api/sites/{id}", apiAuth(adminOnly(apiSitesUpdate)))
	mux.HandleFunc("GET /api/sites/{id}/upstream", apiAuth(adminOnly(apiSiteUpstream)))
	mux.HandleFunc("POST /api/sites/{id}/cdn-mode", apiAuth(adminOnly(apiSiteCdnMode)))
	mux.HandleFunc("POST /api/sites/{id}/toggle", apiAuth(anyRole(apiSitesToggle)))
	// 台账有、目录没了：补一个空壳目录（只建壳，不动已有文件）
	mux.HandleFunc("POST /api/sites/{id}/repair-dir", apiAuth(adminOnly(apiSiteRepairDir)))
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
	// 手动导出：先看有哪些表、再挑表导一份 SQL（落面板备份目录或指定目录）
	mux.HandleFunc("GET /api/databases/{id}/tables", apiAuth(adminOnly(apiDBTables)))
	mux.HandleFunc("POST /api/databases/{id}/export", apiAuth(adminOnly(apiDBExport)))
	// 「删掉的库」：删之前自动留的备份，30 天内能捞回来。高危，只给管理员。
	mux.HandleFunc("GET /api/db-trash", apiAuth(adminOnly(apiDbTrashList)))
	mux.HandleFunc("POST /api/db-trash/{id}/restore", apiAuth(adminOnly(apiDbTrashRestore)))
	mux.HandleFunc("DELETE /api/db-trash/{id}", apiAuth(adminOnly(apiDbTrashPurge)))

	// 数据库定时备份：面板自己按分钟盯，到点 dump 一份，按保留份数删老的。
	mux.HandleFunc("GET /api/db-backups", apiAuth(adminOnly(apiDBBackupsList)))
	mux.HandleFunc("POST /api/db-backups", apiAuth(adminOnly(apiDBBackupsSave)))
	mux.HandleFunc("POST /api/db-backups/{id}", apiAuth(adminOnly(apiDBBackupsSave)))
	mux.HandleFunc("DELETE /api/db-backups/{id}", apiAuth(adminOnly(apiDBBackupsDelete)))
	mux.HandleFunc("POST /api/db-backups/{id}/run", apiAuth(adminOnly(apiDBBackupsRun)))
	mux.HandleFunc("GET /api/db-backups/{id}/files", apiAuth(adminOnly(apiDBBackupsFiles)))

	// API - 文件
	mux.HandleFunc("GET /api/files", apiAuth(filesGate(apiFilesList)))
	mux.HandleFunc("GET /api/files/read", apiAuth(filesGate(apiFilesRead)))
	mux.HandleFunc("POST /api/files/write", apiAuth(filesGate(apiFilesWrite)))
	mux.HandleFunc("POST /api/files/mkdir", apiAuth(filesGate(apiFilesMkdir)))
	mux.HandleFunc("POST /api/files/mkfile", apiAuth(filesGate(apiFilesMkfile)))
	mux.HandleFunc("POST /api/files/delete", apiAuth(filesGate(apiFilesDelete)))
	mux.HandleFunc("POST /api/files/rename", apiAuth(filesGate(apiFilesRename)))
	mux.HandleFunc("POST /api/files/upload", apiAuth(filesGate(apiFilesUpload)))
	mux.HandleFunc("POST /api/files/unzip", apiAuth(filesGate(apiFilesUnzip)))
	mux.HandleFunc("POST /api/files/lift", apiAuth(filesGate(apiFilesLift)))
	mux.HandleFunc("GET /api/files/download", apiAuth(filesGate(apiFilesDownload)))

	// API - 回收站
	mux.HandleFunc("GET /api/trash", apiAuth(adminOnly(apiTrashList)))
	mux.HandleFunc("POST /api/trash/empty", apiAuth(adminOnly(apiTrashEmpty)))
	mux.HandleFunc("POST /api/trash/orphans/purge", apiAuth(adminOnly(apiTrashPurgeOrphans)))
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
	mux.HandleFunc("GET /api/backups/export", apiAuth(adminOnly(apiBackupExport)))
	mux.HandleFunc("POST /api/backups/{id}/restore", apiAuth(adminOnly(apiBackupRestore)))
	mux.HandleFunc("POST /api/backups/{id}/check", apiAuth(adminOnly(apiBackupCheck)))
	mux.HandleFunc("POST /api/backups/cleanup", apiAuth(adminOnly(apiBackupCleanup)))
	// 备份加密：看状态、要迁移码、导迁移码、开关。迁移码=钥匙本体，都要再验一遍密码
	mux.HandleFunc("GET /api/backups/encryption", apiAuth(adminOnly(apiBackupEncryptionState)))
	mux.HandleFunc("POST /api/backups/encryption/code", apiAuth(adminOnly(apiBackupEncryptionCode)))
	mux.HandleFunc("POST /api/backups/encryption/import", apiAuth(adminOnly(apiBackupEncryptionImport)))
	mux.HandleFunc("POST /api/backups/encryption/toggle", apiAuth(adminOnly(apiBackupEncryptionToggle)))
	mux.HandleFunc("GET /api/backups/encryption/check", apiAuth(adminOnly(apiBackupEncryptionCheck)))
	mux.HandleFunc("DELETE /api/backups/{id}", apiAuth(adminOnly(apiBackupDelete)))
	// 备份存到别处（另一块盘 / 另一台服务器）
	mux.HandleFunc("GET /api/backup/mirror", apiAuth(adminOnly(apiBackupMirrorGet)))
	mux.HandleFunc("POST /api/backup/mirror", apiAuth(adminOnly(apiBackupMirrorSave)))
	mux.HandleFunc("POST /api/backup/mirror/test", apiAuth(adminOnly(apiBackupMirrorTest)))
	mux.HandleFunc("POST /api/backup/mirror/push", apiAuth(adminOnly(apiBackupMirrorPush)))
	mux.HandleFunc("GET /api/backup/mirror/s3/files", apiAuth(adminOnly(apiMirrorS3Files)))
	mux.HandleFunc("POST /api/backup/mirror/s3/pull", apiAuth(adminOnly(apiMirrorS3Pull)))
	// 存储占用总览：四处备份各占多少、盘还剩多少、按上限清一次
	mux.HandleFunc("GET /api/storage", apiAuth(adminOnly(apiStorageGet)))
	mux.HandleFunc("POST /api/storage/cap", apiAuth(adminOnly(apiStorageCapSave)))
	mux.HandleFunc("POST /api/storage/clean", apiAuth(adminOnly(apiStorageClean)))
	// 排障：谁把全局锁占久了（只留最近一批，重启清空）
	mux.HandleFunc("GET /api/diag/lock", apiAuth(adminOnly(apiLockStats)))
	// 网站里能放多大：按机器档位卡图片/音频，视频一律不收
	// 限额只读：站点管理员的文件页也要把"这一档收多大"写在页面上，所以放宽到登录即可
	mux.HandleFunc("GET /api/upload/limits", apiAuth(anyRole(apiUploadLimitsGet)))
	mux.HandleFunc("POST /api/upload/limits", apiAuth(adminOnly(apiUploadLimitsSave)))
	mux.HandleFunc("GET /api/traffic/summary", apiAuth(adminOnly(apiTrafficSummary)))

	// API - 诊断包
	mux.HandleFunc("GET /api/diagnose", apiAuth(adminOnly(apiDiagnoseList)))
	mux.HandleFunc("POST /api/diagnose", apiAuth(adminOnly(apiDiagnoseCreate)))
	mux.HandleFunc("GET /api/diagnose/job", apiAuth(adminOnly(apiDiagnoseJob)))
	mux.HandleFunc("GET /api/diagnose/download/{id}", apiAuth(adminOnly(apiDiagnoseDownload)))
	mux.HandleFunc("DELETE /api/diagnose/{id}", apiAuth(adminOnly(apiDiagnoseDelete)))

	// API - 计划任务
	mux.HandleFunc("GET /api/cron", apiAuth(adminOnly(apiCronList)))
	mux.HandleFunc("POST /api/cron", apiAuth(adminOnly(apiCronAdd)))
	mux.HandleFunc("DELETE /api/cron/{id}", apiAuth(adminOnly(apiCronDelete)))
	mux.HandleFunc("POST /api/cron/{id}/toggle", apiAuth(adminOnly(apiCronToggle)))
	mux.HandleFunc("POST /api/cron/{id}/run", apiAuth(adminOnly(apiCronRun)))
	mux.HandleFunc("GET /api/cron/orphans", apiAuth(adminOnly(apiCronOrphans)))
	mux.HandleFunc("POST /api/cron/orphans/purge", apiAuth(adminOnly(apiCronOrphansPurge)))

	// API - 防火墙
	mux.HandleFunc("GET /api/firewall", apiAuth(adminOnly(apiFirewallList)))
	mux.HandleFunc("GET /api/firewall/status", apiAuth(adminOnly(apiFirewallStatus)))
	mux.HandleFunc("GET /api/firewall/verify", apiAuth(adminOnly(apiFirewallVerify)))
	mux.HandleFunc("GET /api/firewall/persist", apiAuth(adminOnly(apiFirewallPersistGet)))
	mux.HandleFunc("POST /api/firewall/persist", apiAuth(adminOnly(apiFirewallPersistSet)))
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
	mux.HandleFunc("GET /api/ssl/dns/check", apiAuth(adminOnly(apiSSLDNSCheck)))
	mux.HandleFunc("GET /api/ssl/status", apiAuth(anyRole(apiSSLStatus)))
	// 申请证书时的域名候选池：把 nginx 里写着、DNS 又真指向本机的域名捞出来，
	// 省得用户对着一串空下拉框自己敲。只读，管理员才看得到站点归属。
	mux.HandleFunc("GET /api/ssl/domains", apiAuth(adminOnly(apiSSLDomains)))
	// 重装/换数据目录后，系统 nginx 里可能躺着上一版的站点配置（sanyi-*.conf）。
	// 它们是"建什么都建不了"的常见原因，得能查出来、能一键停用。
	mux.HandleFunc("GET /api/sites/orphans", apiAuth(adminOnly(apiSiteOrphans)))
	mux.HandleFunc("POST /api/sites/orphans/disable", apiAuth(adminOnly(apiSiteOrphansDisable)))
	mux.HandleFunc("GET /api/sites/orphans/dirs", apiAuth(adminOnly(apiSiteOrphanDirs)))
	mux.HandleFunc("POST /api/sites/orphans/dirs/purge", apiAuth(adminOnly(apiSiteOrphanDirsPurge)))
	mux.HandleFunc("GET /api/sites/orphans/isolation", apiAuth(adminOnly(apiSiteOrphanIsolation)))
	mux.HandleFunc("POST /api/sites/orphans/isolation/purge", apiAuth(adminOnly(apiSiteOrphanIsolationPurge)))
	mux.HandleFunc("POST /api/ssl/{id}/renew", apiAuth(anyRole(apiSSLRenew)))
	mux.HandleFunc("POST /api/ssl/{id}/sync-names", apiAuth(adminOnly(apiSSLSyncNames)))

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
	mux.HandleFunc("GET /api/docker/job", apiAuth(adminOnly(apiDockerJob)))

	// API - 应用商店
	mux.HandleFunc("GET /api/market/components", apiAuth(adminOnly(apiMarketComponents)))
	// 装软件改成后台跑了，这个接口给页面轮询进度用（装到哪一步、成没成）
	mux.HandleFunc("GET /api/market/job", apiAuth(adminOnly(apiMarketJob)))
	// 装 PHP 扩展也是后台跑，这个接口给页面轮询进度
	mux.HandleFunc("GET /api/php/extensions/job", apiAuth(adminOnly(apiPHPExtJob)))
	mux.HandleFunc("POST /api/market/install", apiAuth(adminOnly(apiMarketInstall)))
	mux.HandleFunc("POST /api/market/wordpress", apiAuth(adminOnly(apiMarketWordpress)))

	// API - 设置
	mux.HandleFunc("GET /api/settings", apiAuth(anyRole(apiSettingsGet)))
	// AI 接入口：一套设置（地址+钥匙+模型名）三种用法，不填也不影响别的功能
	mux.HandleFunc("GET /api/assistant/settings", apiAuth(adminOnly(apiAssistantGet)))
	mux.HandleFunc("POST /api/assistant/settings", apiAuth(adminOnly(apiAssistantSave)))
	mux.HandleFunc("POST /api/assistant/test", apiAuth(adminOnly(apiAssistantTest)))
	// 面板内 AI 对话：能自由打字，模型自己点只读工具去查（见 aichat.go）
	mux.HandleFunc("POST /api/ai/chat", apiAuth(adminOnly(apiAIChat)))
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
	// 自己的额度与用量：站点管理员、客户后台都要显示「还能放多少」。
	mux.HandleFunc("GET /api/quota", apiAuth(anyRole(apiQuotaMine)))
	mux.HandleFunc("GET /api/users", apiAuth(adminOnly(apiUsersList)))
	mux.HandleFunc("POST /api/users", apiAuth(adminOnly(apiUsersAdd)))
	mux.HandleFunc("PUT /api/users/{id}", apiAuth(adminOnly(apiUsersUpdate)))
	mux.HandleFunc("DELETE /api/users/{id}", apiAuth(adminOnly(apiUsersDelete)))
	mux.HandleFunc("POST /api/settings/multi_user", apiAuth(adminOnly(apiMultiUserToggle)))

	// 网站日志：只读。日志里带访客 IP 和请求地址，先只给管理员
	mux.HandleFunc("GET /api/logs", apiAuth(adminOnly(apiLogFiles)))
	mux.HandleFunc("GET /api/logs/read", apiAuth(adminOnly(apiLogRead)))
	mux.HandleFunc("GET /api/logs/download", apiAuth(adminOnly(apiLogDownload)))

	// 使用说明（给 AI）：不带参数给目录，带 topic 给那一节原文，带 q 搜关键词
	mux.HandleFunc("GET /api/help", apiAuth(adminOnly(apiHelp)))

	// 静态资源
	// 升级面板时 css/js 的文件名不变，浏览器要是死抱着旧缓存不放，界面就会花。
	// 这里让浏览器每次都回服务器问一句"变了吗"：没变回 304，几乎不耗流量。
	staticFS := http.StripPrefix("/static/", http.FileServer(http.Dir(StaticDir)))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		staticFS.ServeHTTP(w, r)
	})
	// 使用说明里的截图：跟说明书一起编在二进制里，不靠 web 目录，
	// 所以换机器、只换程序都不会看到一排裂图。
	// 有些浏览器（尤其直接打开接口地址、老内核、收藏栏）不看页面里的 <link rel="icon">，
	// 上来就请求 /favicon.ico。以前这里回 404，白记一条错；现在直接给同一个 svg。
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, filepath.Join(StaticDir, "img", "logo.svg"))
	})
	mux.HandleFunc("GET /static/help/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.StripPrefix("/static/help/", http.FileServer(http.FS(helpShots))).ServeHTTP(w, r)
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
	// jsonBodyGuard 排在 storeGuard 外面：坏请求不必先抢全局锁再被拒。
	return gzipText(securityHeaders(recordErrors(recoverPanic(apiVersionAlias(jsonBodyGuard(storeGuard(newServer())))))))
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
