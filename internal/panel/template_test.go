package panel

import (
	"html/template"
	"net/http/httptest"
	"strings"
	"testing"
)

// 模板是懒编译的：只有第一次渲染某页时才会发现语法错误，
// 而且是在 handler 里 panic，用户看到的是 500。
// 这里提前把每一页都编译一遍，让问题在测试里就炸出来，而不是等用户点开才发现。
func TestAllPageTemplatesParse(t *testing.T) {
	// 先确认真的读到了文件：读不到时 Parse("") 也会"成功"，
	// 那样这个测试就是自欺欺人，什么都没验证。
	if _, err := readTemplate("base"); err != nil {
		t.Fatalf("读不到模板文件，TemplateDir=%s，这个测试等于没跑：%v", TemplateDir, err)
	}

	pages := []string{
		"dashboard", "sites", "databases", "files", "trash", "backup",
		"cron", "firewall", "ssl", "apps", "docker", "settings",
		"hosting", "php",
		"login", "404", "500",
	}
	for _, p := range pages {
		p := p
		t.Run(p, func(t *testing.T) {
			if _, err := getPageTemplate(p); err != nil {
				t.Fatalf("模板 %s 编译不过：%v", p, err)
			}
		})
	}
}

// 同一套模板要按身份渲染出两种界面。
// 这不只是「好不好看」：把管理员的按钮摆给站点管理员看，他点了只会报错，
// 更糟的是让人误以为"我能干这个"。
func TestSitesPageDiffersByRole(t *testing.T) {
	base := PageData{PanelName: "X", PanelVersion: "1", CurrentUsername: "u", Avatar: "U", Active: "sites"}

	adminData := base
	adminData.IsAdmin = true
	adminData.RoleName = "管理员"
	w1 := httptest.NewRecorder()
	renderPage(w1, "sites", adminData)
	adminHTML := w1.Body.String()

	siteData := base
	siteData.IsAdmin = false
	siteData.RoleName = "站点管理员"
	w2 := httptest.NewRecorder()
	renderPage(w2, "sites", siteData)
	siteHTML := w2.Body.String()

	if !strings.Contains(adminHTML, "我要建一个网站") {
		t.Error("管理员页面应出现建站入口")
	}
	if !strings.Contains(adminHTML, "<th>归谁管 · 到期</th>") {
		t.Error("管理员页面应出现「归谁管 · 到期」列")
	}
	if strings.Contains(siteHTML, "我要建一个网站") {
		t.Error("站点管理员页面不该出现建站入口")
	}
	if strings.Contains(siteHTML, "<th>归谁管 · 到期</th>") {
		t.Error("站点管理员页面不该出现「归谁管 · 到期」列")
	}
	if !strings.Contains(siteHTML, "这里是你负责的网站") {
		t.Error("站点管理员应看到对应自己身份的说明")
	}
	if strings.Contains(siteHTML, `href="/databases"`) {
		t.Error("站点管理员的侧边栏不该出现数据库入口")
	}
	if !strings.Contains(adminHTML, `href="/databases"`) {
		t.Error("管理员侧边栏应保留数据库入口")
	}
}

// 站点管理员能进的那几页（首页、我的网站、加密锁、设置），
// 里面凡是只有管理员能用的块，必须整块不渲染。
// 藏按钮只是一半：前端千万别去调需要管理员权限的接口，
// 否则他一进页面就挨一串"你没权限"的红字。
func TestAdminOnlyBlocksHiddenForSiteRole(t *testing.T) {
	mk := func(admin bool) PageData {
		return PageData{PanelName: "X", PanelVersion: "1", CurrentUsername: "u", Avatar: "U", IsAdmin: admin,
			RoleName: map[bool]string{true: "管理员", false: "站点管理员"}[admin]}
	}
	render := func(page string, admin bool) string {
		pd := mk(admin)
		pd.Active = page
		w := httptest.NewRecorder()
		renderPage(w, page, pd)
		return w.Body.String()
	}

	cases := []struct{ page, marker, why string }{
		{"dashboard", "<h3>现在状态怎么样</h3>", "自检卡片（要读系统层）"},
		{"dashboard", "最费资源的 15 个程序", "进程列表（别人的事）"},
		{"settings", "<h3>面板也走 HTTPS</h3>", "面板 HTTPS（改监听地址）"},
		{"settings", "<h3>操作日志</h3>", "操作日志（全站记录）"},
		{"settings", `id="user-rows"`, "账号表格"},
		{"ssl", `onclick="openApply()"`, "申请证书入口"},
	}
	for _, c := range cases {
		if strings.Contains(render(c.page, false), c.marker) {
			t.Errorf("%s 页对站点管理员不该出现「%s」（%s）", c.page, c.marker, c.why)
		}
		if !strings.Contains(render(c.page, true), c.marker) {
			t.Errorf("%s 页对管理员应出现「%s」", c.page, c.marker)
		}
	}

	// 站点管理员该看到的东西还在
	if !strings.Contains(render("settings", false), "修改密码") {
		t.Error("站点管理员要能改自己的密码")
	}
}

// 站点管理员进页面后，前端不能去调管理员接口（否则一进去就弹红字）。
func TestSiteRoleDoesNotCallAdminAPIs(t *testing.T) {
	pd := PageData{PanelName: "X", PanelVersion: "1", CurrentUsername: "u", Avatar: "U", IsAdmin: false, Active: "dashboard"}
	w := httptest.NewRecorder()
	renderPage(w, "dashboard", pd)
	html := w.Body.String()

	// 代码里可以有这行，但必须被 IS_ADMIN 挡住——这里只校验守卫常量确实注入了 false
	if !strings.Contains(html, "IS_ADMIN = false") {
		t.Fatal("仪表盘没给前端注入身份常量，守卫会失效")
	}

	w2 := httptest.NewRecorder()
	pd.Active = "settings"
	renderPage(w2, "settings", pd)
	if !strings.Contains(w2.Body.String(), "IS_ADMIN = false") {
		t.Fatal("设置页没给前端注入身份常量")
	}
}

// TestMissingTemplateGivesClearPage：模板文件缺了，别再回一片空白的 200。
// 以前这种时候用户在浏览器里看到的是全白、状态码却是 200，
// 谁也看不出是"只换了程序、没同步 web 目录"。现在要回 500 并写清缺哪个文件。
func TestMissingTemplateGivesClearPage(t *testing.T) {
	oldDir := TemplateDir
	TemplateDir = t.TempDir() // 空目录：一个模板文件都没有
	tmplMu.Lock()
	oldTmpls := pageTmpls
	pageTmpls = map[string]*template.Template{}
	tmplMu.Unlock()
	defer func() {
		TemplateDir = oldDir
		tmplMu.Lock()
		pageTmpls = oldTmpls
		tmplMu.Unlock()
	}()

	w := httptest.NewRecorder()
	renderPage(w, "login", PageData{})

	if w.Code != 500 {
		t.Fatalf("模板缺了应该回 500，实际是 %d（页面内容：%q）", w.Code, strings.TrimSpace(w.Body.String()))
	}
	body := w.Body.String()
	if !strings.Contains(body, "页面文件不全") {
		t.Fatalf("提示页里没写清是页面文件不全：%s", body)
	}
	if !strings.Contains(body, "login.html") {
		t.Fatalf("提示页里没点出缺的是哪个文件：%s", body)
	}
	if strings.TrimSpace(body) == "" {
		t.Fatal("回的是一张空白页，跟以前一样")
	}
}
