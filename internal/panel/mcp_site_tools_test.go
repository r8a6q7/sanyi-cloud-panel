package panel

import (
	"net/http"
	"strings"
	"testing"
)

// MCP 中间档：给站换 PHP、换端口。这两样改错了站就打不开，
// 所以测试盯的是"该拦的一条都别放过、改成功的一定真落账"。

func mcpSiteEnv(t *testing.T) {
	t.Helper()
	testSite(t)
	db.Sites = []Site{
		{ID: 1, Name: "blog", Domain: "", RootPath: "/tmp/x", Port: 8080, Status: 1},
		{ID: 2, Name: "shop", Domain: "shop.example.com", RootPath: "/tmp/y", Port: 80, Status: 1},
	}
	oldPub := mcpPublishSite
	mcpPublishSite = func(s Site) error { return nil }
	t.Cleanup(func() { mcpPublishSite = oldPub })
	oldPort := mcpPortUsable
	mcpPortUsable = func(int) string { return "" }
	t.Cleanup(func() { mcpPortUsable = oldPort })
	oldPHP := mcpPHPUsable
	mcpPHPUsable = func(string) string { return "" }
	t.Cleanup(func() { mcpPHPUsable = oldPHP })
}

func TestSitePHPMutate(t *testing.T) {
	s := Site{Name: "a", Port: 80}
	if err := sitePHPMutate(&s, false, "8.3"); err != nil {
		t.Fatalf("关 PHP 不该报错：%v", err)
	}
	if s.PHPEnabled != 0 || s.PHPVersion != "" {
		t.Errorf("关掉以后版本没清干净：%+v", s)
	}

	if err := sitePHPMutate(&s, true, ""); err == nil {
		t.Fatal("开了 PHP 却没给版本，居然放过去了")
	}

	mcpPHPUsable = func(v string) string {
		if v == "9.9" {
			return "本机没有 PHP 9.9 的 FPM socket"
		}
		return ""
	}
	if err := sitePHPMutate(&s, true, "9.9"); err == nil || !strings.Contains(err.Error(), "9.9") {
		t.Errorf("版本不可用要拦下来并点名：%v", err)
	}
	if err := sitePHPMutate(&s, true, "8.3"); err != nil {
		t.Fatalf("正常版本被拦了：%v", err)
	}
	if s.PHPEnabled != 1 || s.PHPVersion != "8.3" {
		t.Errorf("没改到该改的地方：%+v", s)
	}
}

func TestSitePortMutate(t *testing.T) {
	s := Site{Name: "a", Port: 8080}
	if err := sitePortMutate(&s, 0); err == nil {
		t.Error("0 端口放过去了")
	}
	if err := sitePortMutate(&s, 70000); err == nil {
		t.Error("70000 放过去了")
	}
	if err := sitePortMutate(&s, 8080); err == nil {
		t.Error("改成一样的端口也报成功")
	}

	mcpPortUsable = func(p int) string {
		if p == 22 {
			return "22 是 SSH 端口"
		}
		return ""
	}
	if err := sitePortMutate(&s, 22); err == nil || !strings.Contains(err.Error(), "SSH") {
		t.Errorf("占用检查没起作用：%v", err)
	}
	if err := sitePortMutate(&s, 8081); err != nil {
		t.Fatalf("正常端口被拦了：%v", err)
	}
	if s.Port != 8081 {
		t.Errorf("端口没改上：%d", s.Port)
	}
}

// 整笔流程：改成了要落账、要记日志；发布失败要整笔不改（不能留半截状态）。
func TestMCPApplySiteChangeSavesAndLogs(t *testing.T) {
	mcpSiteEnv(t)
	r := testReq("POST", "/mcp", "")

	out, err := mcpApplySiteChange(r, "blog", func(s *Site) error { return sitePortMutate(s, 8081) }, "MCP 改站点端口")
	if err != nil {
		t.Fatalf("改端口失败：%v", err)
	}
	if out["port"] != 8081 {
		t.Errorf("返回值里端口不对：%+v", out)
	}
	if db.Sites[0].Port != 8081 {
		t.Errorf("台账没落上：%+v", db.Sites[0])
	}
	found := false
	for _, op := range db.Ops {
		if strings.Contains(op.Action, "MCP") {
			found = true
		}
	}
	if !found {
		t.Error("没留操作日志：谁改的、改了哪个站都查不到")
	}
}

func TestMCPApplySiteChangePublishFailKeepsOriginal(t *testing.T) {
	mcpSiteEnv(t)
	mcpPublishSite = func(s Site) error { return errStr("nginx -t 没过") }
	r := testReq("POST", "/mcp", "")

	if _, err := mcpApplySiteChange(r, "blog", func(s *Site) error { return sitePortMutate(s, 8081) }, "MCP 改站点端口"); err == nil {
		t.Fatal("发布失败了还报成功")
	}
	if db.Sites[0].Port != 8080 {
		t.Errorf("发布失败却把台账改了：%+v", db.Sites[0])
	}
}

// 工具必须登记成"写工具"：只读令牌不能碰；而且得在 tools/list 里看得见。
func TestMCPSiteToolsRegistered(t *testing.T) {
	var names []string
	for _, tl := range mcpTools {
		if strings.HasPrefix(tl.name, "set_site_") || tl.name == "list_php_versions" {
			names = append(names, tl.name)
			if tl.name != "list_php_versions" && !tl.write {
				t.Errorf("%s 是改站点的工具，必须标成写工具（否则只读令牌也能用）", tl.name)
			}
			if tl.name != "list_php_versions" && !tl.ownLock {
				t.Errorf("%s 漏了 ownLock：外层会再套一把锁，同锁重入就是面板冻住", tl.name)
			}
		}
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"set_site_php", "set_site_port", "list_php_versions"} {
		if !strings.Contains(joined, want) {
			t.Errorf("工具表里没挂上 %s", want)
		}
	}
}

// 不给站名时别回"找不到站点 ，"——那句空白等于什么也没说，AI 只会原样再试一遍。
func TestGetSiteEmptyNameSaysWhatToFill(t *testing.T) {
	testSite(t)
	var run func(*http.Request, map[string]any) (any, error)
	for i := range mcpTools {
		if mcpTools[i].name == "get_site" {
			run = mcpTools[i].run
		}
	}
	if run == nil {
		t.Fatal("get_site 这个工具不见了")
	}
	_, err := run(testReq("POST", "/mcp", ""), map[string]any{})
	if err == nil {
		t.Fatal("空名字居然查成功了")
	}
	if !strings.Contains(err.Error(), "name") {
		t.Errorf("得说清要填哪个参数：%q", err.Error())
	}
}
