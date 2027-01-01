package panel

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 mcp_diag_test.go =====
// 拿一个空闲端口，避免跟 CI 上别的东西撞
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// 在指定端口起一个只会回固定内容的站点，模拟"网站在跑"
func fakeSiteServer(t *testing.T, port int, body string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	l, err := net.Listen("tcp", "127.0.0.1:"+itoa(port))
	if err != nil {
		t.Skipf("端口 %d 起不来，跳过：%v", port, err)
	}
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
}

func TestMCPDiagToolsAreListedAndReadOnly(t *testing.T) {
	guardStore(t, map[string]string{})
	tok := mcpToken(t, apiLevelRead, 0)

	rec := mcpPost(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, tok)
	for _, want := range []string{"system_health", "site_probe", "site_files"} {
		if !strings.Contains(rec.Body.String(), `"`+want+`"`) {
			t.Fatalf("工具列表里没有 %s", want)
		}
	}
	// 这三个是只读的：write 必须为 false，否则 read 级令牌一调就被拒
	for i := range mcpTools {
		switch mcpTools[i].name {
		case "system_health", "site_probe", "site_files":
			if mcpTools[i].write {
				t.Fatalf("%s 被标成写工具了，只读令牌会直接被挡在门外", mcpTools[i].name)
			}
			if !mcpTools[i].ownLock {
				t.Fatalf("%s 得自己管锁：外层套一把、里面 mcpSite 再 RLock，写者一等就是死锁", mcpTools[i].name)
			}
		}
	}
}

func TestMCPDiagSystemHealthReadable(t *testing.T) {
	guardStore(t, map[string]string{})
	tok := mcpToken(t, apiLevelRead, 0)
	data, raw := mcpCallAI(t, tok, "system_health", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("只读令牌该能看机器状态：%s", raw)
	}
	for _, k := range []string{"panel_version", "cpu", "memory_pct", "disk_pct", "uptime"} {
		if _, ok := data[k]; !ok {
			t.Fatalf("少了 %s：%s", k, raw)
		}
	}
}

func TestMCPDiagSiteFilesLists(t *testing.T) {
	aiTestEnv(t)
	site := aiTestSite(t, 1, "s1")
	if err := os.MkdirAll(filepath.Join(site.RootPath, "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(site.RootPath, "css", "a.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	guardStore(t, map[string]string{})
	db.Sites = []Site{site}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "site_files", map[string]any{"site": "s1"})
	if data["isError"] == true {
		t.Fatalf("该列出来：%s", raw)
	}
	if !strings.Contains(raw, `"index.html"`) || !strings.Contains(raw, `"css"`) {
		t.Fatalf("根目录两项都得有：%s", raw)
	}

	// 子目录能进去
	data2, raw2 := mcpCallAI(t, tok, "site_files", map[string]any{"site": "s1", "path": "css"})
	if data2["isError"] == true {
		t.Fatalf("进 css 目录该成功：%s", raw2)
	}
	if !strings.Contains(raw2, `"a.css"`) {
		t.Fatalf("css 目录里的文件没列出来：%s", raw2)
	}
}

func TestMCPDiagSiteFilesCannotEscape(t *testing.T) {
	aiTestEnv(t)
	site := aiTestSite(t, 1, "s1")
	guardStore(t, map[string]string{})
	db.Sites = []Site{site}
	tok := mcpToken(t, apiLevelRead, 1)

	// 上一级：字符串这层就拦
	data, raw := mcpCallAI(t, tok, "site_files", map[string]any{"site": "s1", "path": "../../etc"})
	if data["isError"] != true {
		t.Fatalf(".. 必须拒：%s", raw)
	}

	// 软链指向外面：要拦
	outside := filepath.Join(filepath.Dir(NginxWebRoot), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(site.RootPath, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("这系统不让建软链，跳过：%v", err)
	}
	data2, raw2 := mcpCallAI(t, tok, "site_files", map[string]any{"site": "s1", "path": "escape"})
	if data2["isError"] != true {
		t.Fatalf("软链指到站外必须拒：%s", raw2)
	}
	if strings.Contains(raw2, "secret.txt") {
		t.Fatalf("把外面目录的内容漏出来了：%s", raw2)
	}
}

func TestMCPDiagSiteFilesScopedTokenCannotSeeOtherSite(t *testing.T) {
	aiTestEnv(t)
	s1 := aiTestSite(t, 1, "s1")
	s2 := aiTestSite(t, 2, "s2")
	guardStore(t, map[string]string{})
	db.Sites = []Site{s1, s2}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "site_files", map[string]any{"site": "s2"})
	if data["isError"] != true {
		t.Fatalf("单站令牌不该能看 s2：%s", raw)
	}
}

func TestMCPDiagSiteProbeAliveAndDead(t *testing.T) {
	aiTestEnv(t)
	site := aiTestSite(t, 1, "s1")
	guardStore(t, map[string]string{})

	// 活着：起个假站
	port := freePort(t)
	site.Port = port
	fakeSiteServer(t, port, "<h1>你好</h1>")
	db.Sites = []Site{site}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "site_probe", map[string]any{"site": "s1"})
	if data["isError"] == true {
		t.Fatalf("探活不该报工具错误：%s", raw)
	}
	if data["reachable"] != true {
		t.Fatalf("服务在跑，该是 reachable：%s", raw)
	}
	if data["verdict"] != "正常打开" {
		t.Fatalf("200 该判正常打开：%s", raw)
	}

	// 死了：换一个没人听的端口
	site.Port = freePort(t)
	db.Sites = []Site{site}
	data2, raw2 := mcpCallAI(t, tok, "site_probe", map[string]any{"site": "s1"})
	if data2["isError"] == true {
		// 探不通是业务结果，不是工具报错；报错的话 AI 那边会以为工具坏了
		t.Fatalf("探不通不该当工具错误：%s", raw2)
	}
	if data2["reachable"] != false {
		t.Fatalf("没人听的端口该是 reachable=false：%s", raw2)
	}
	msg, _ := data2["error"].(string)
	if !strings.Contains(msg, "没有网站在跑") {
		t.Fatalf("错误说法该是人话（不要 dial tcp 原文）：%s", msg)
	}
}

func TestMCPDiagSiteProbeWontFetchForeignURL(t *testing.T) {
	aiTestEnv(t)
	site := aiTestSite(t, 1, "s1")
	port := freePort(t)
	site.Port = port
	// 这个站老实回内容，但参数里塞个外部地址，不能真去访问外面
	fakeSiteServer(t, port, "<h1>本机</h1>")
	guardStore(t, map[string]string{})
	db.Sites = []Site{site}
	tok := mcpToken(t, apiLevelRead, 1)

	// 塞完整网址：直接拒（不是悄悄拼成怪路径继续走）
	data, raw := mcpCallAI(t, tok, "site_probe", map[string]any{
		"site": "s1", "path": "http://example.com/",
	})
	if data["isError"] != true {
		t.Fatalf("填网址该被拒，不能拿去访问外面：%s", raw)
	}

	// 顺带确认：正常路径拼出来的地址固定是 127.0.0.1，跟域名无关
	data2, raw2 := mcpCallAI(t, tok, "site_probe", map[string]any{"site": "s1"})
	if data2["isError"] == true {
		t.Fatalf("正常探测不该失败：%s", raw2)
	}
	u, _ := data2["url"].(string)
	if !strings.HasPrefix(u, "http://127.0.0.1:") {
		t.Fatalf("探测地址必须由面板自己拼成 127.0.0.1：%s", u)
	}
}

// ===== 原 mcp_write_test.go =====
func mcpTokenReq(t *testing.T, tok *APIToken) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/mcp", nil)
	r = withSession(r, &Session{Username: "api:" + tok.Name, Role: RoleAdmin})
	r = withAPIToken(r, tok)
	return httptest.NewRecorder()
}

func mcpRunTool(t *testing.T, name string, tok *APIToken, args map[string]any) (any, error) {
	t.Helper()
	w := mcpTokenReq(t, tok)
	r := httptest.NewRequest("POST", "/mcp", nil)
	r = withSession(r, &Session{Username: "api:" + tok.Name, Role: RoleAdmin})
	r = withAPIToken(r, tok)
	_ = w
	for i := range mcpTools {
		if mcpTools[i].name == name {
			return mcpTools[i].run(r, args)
		}
	}
	t.Fatalf("没有这个工具：%s", name)
	return nil, nil
}

func mcpToolByName(t *testing.T, name string) *mcpTool {
	t.Helper()
	for i := range mcpTools {
		if mcpTools[i].name == name {
			return &mcpTools[i]
		}
	}
	t.Fatalf("没有这个工具：%s", name)
	return nil
}

// 单站令牌不准建站：它本来只够着一个站，建新站等于越界。
func TestMCPCreateSiteDeniedForSiteToken(t *testing.T) {
	withTestDB(t, func() {
		tok := &APIToken{ID: 1, Name: "只给一个站", Level: apiLevelWrite, SiteID: 7}
		_, err := mcpRunTool(t, "create_site", tok, map[string]any{"name": "newsite"})
		if err == nil || !strings.Contains(err.Error(), "只管一个站") {
			t.Fatalf("单站令牌建站应当被拒，实际：%v", err)
		}
	})
}

// 三个写工具都必须标成 write，否则只读令牌也能改东西。
func TestMCPWriteToolsTaggedWrite(t *testing.T) {
	for _, name := range []string{"create_site", "update_site", "toggle_site"} {
		tool := mcpToolByName(t, name)
		if !tool.write {
			t.Fatalf("%s 没标成写工具，只读令牌就能用它", name)
		}
		if !tool.ownLock {
			t.Fatalf("%s 必须自己管锁：它复用的 handler 内部本来就拿锁，外面再套一把就是自锁", name)
		}
	}
}

// 改备注这类"不碰 nginx"的改动，走 MCP 也得真的落到台账上。
func TestMCPUpdateSiteRemark(t *testing.T) {
	withTestDB(t, func() {
		db.Settings["multi_user_enabled"] = "1"
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(11, 1, "mysite")
		db.Sites = []Site{s}

		tok := &APIToken{ID: 2, Name: "写作", Level: apiLevelWrite}
		out, err := mcpRunTool(t, "update_site", tok, map[string]any{"name": "mysite", "remark": "AI 改的备注"})
		if err != nil {
			t.Fatalf("改备注失败：%v", err)
		}
		if m, ok := out.(map[string]any); !ok || m["message"] == "" {
			t.Fatalf("回话里没有说明：%#v", out)
		}
		if db.Sites[0].Remark != "AI 改的备注" {
			t.Fatalf("台账里没改上：%q", db.Sites[0].Remark)
		}
	})
}

// 站点不存在时报错要说清是哪个站，别含糊。
func TestMCPUpdateSiteUnknownName(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		tok := &APIToken{ID: 3, Name: "写作", Level: apiLevelWrite}
		_, err := mcpRunTool(t, "update_site", tok, map[string]any{"name": "nosuch", "remark": "x"})
		if err == nil || !strings.Contains(err.Error(), "nosuch") {
			t.Fatalf("找不到站要把名字说出来，实际：%v", err)
		}
		if _, err := mcpRunTool(t, "update_site", tok, map[string]any{"id": 999, "remark": "x"}); err == nil {
			t.Fatal("不存在的 id 应当报错")
		}
	})
}

// 启停是翻转语义，工具层必须先看现状：已经在目标状态就别翻。
// 这条要是错了，AI 一句"确保它开着"会把正在跑的站停掉。
func TestMCPToggleIsIdempotent(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(21, 1, "alive")
		s.Status = 1
		db.Sites = []Site{s}
		tok := &APIToken{ID: 4, Name: "写作", Level: apiLevelWrite}

		out, err := mcpRunTool(t, "toggle_site", tok, map[string]any{"name": "alive", "enabled": true})
		if err != nil {
			t.Fatalf("本来就是开着的，应当直接回话而不是报错：%v", err)
		}
		m, _ := out.(map[string]any)
		if m == nil || !strings.Contains(strVal(m, "message"), "本来就是开着的") {
			t.Fatalf("回话没说清没动：%#v", out)
		}
		if db.Sites[0].Status != 1 {
			t.Fatal("已经在目标状态，状态却被翻了")
		}
		if _, err := mcpRunTool(t, "toggle_site", tok, map[string]any{"name": "alive"}); err == nil {
			t.Fatal("enabled 没传应当报错，不能默认翻一下")
		}
	})
}

// 单站点令牌只能碰自己那个站。
//
// 这一条是真机上抓出来的：REST 那边单站令牌被 apiAuth 的路径白名单挡在
// PUT /api/sites/{id} 外面，但 MCP 是把请求直接喂给 handler 的，绕过了那道白名单——
// 于是"只管 A 站"的钥匙真把 B 站改了。守卫必须补在工具层。
func TestMCPWriteToolsRespectSiteTokenScope(t *testing.T) {
	withTestDB(t, func() {
		db.Settings["multi_user_enabled"] = "1"
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		mine := mkSite(31, 1, "mine")
		other := mkSite(32, 1, "other")
		db.Sites = []Site{mine, other}

		tok := &APIToken{ID: 5, Name: "只管 mine", Level: apiLevelWrite, SiteID: 31}
		if _, err := mcpRunTool(t, "update_site", tok, map[string]any{"id": 32, "remark": "越界"}); err == nil {
			t.Fatal("单站令牌改到了别人的站")
		} else if !strings.Contains(err.Error(), "mine") {
			t.Fatalf("报错要说清它只管哪个站，实际：%v", err)
		}
		if db.Sites[1].Remark == "越界" {
			t.Fatal("别人的站被真改了")
		}
		if _, err := mcpRunTool(t, "toggle_site", tok, map[string]any{"id": 32, "enabled": false}); err == nil {
			t.Fatal("单站令牌停掉了别人的站")
		}
		if _, err := mcpRunTool(t, "update_site", tok, map[string]any{"id": 31, "remark": "自己站"}); err != nil {
			t.Fatalf("改自己站应当允许：%v", err)
		}
		if db.Sites[0].Remark != "自己站" {
			t.Fatalf("自己站没改上：%q", db.Sites[0].Remark)
		}
	})
}

// ===== 原 mcp_site_tools_test.go =====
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
