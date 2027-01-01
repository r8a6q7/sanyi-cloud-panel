package panel

// MCP 只读诊断那三个工具的测试。
//
// 重点不在"能不能返回数据"，在三件不该发生的事：
//  1. 只给只读令牌也能用（不然 AI 什么都没干就卡在权限上）
//  2. 看不出去（.. / 软链 / 别人的站）
//  3. 探站不能变成对内网打请求的扫描器

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
