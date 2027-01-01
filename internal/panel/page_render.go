package panel

import (
	"fmt"
	"html"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
)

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
