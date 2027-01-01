package panel

// MCP 侧的 AI 发布：别让「AI 换个入口进来」就少一道检查。
// 这里盯三件事：工具都挂上了、传包走的是同一套检查、只读令牌和越站调用一律拒。

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// mcpCallAI 调一个 AI 相关工具，返回结构化结果和原始报文。
func mcpCallAI(t *testing.T, token, tool string, args map[string]any) (map[string]any, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := mcpPost(t, string(body), token)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	result, _ := out["result"].(map[string]any)
	if result == nil {
		t.Fatalf("没拿到 result：%s", rec.Body.String())
	}
	if isErr, _ := result["isError"].(bool); isErr {
		return map[string]any{"isError": true}, rec.Body.String()
	}
	data, _ := result["structuredContent"].(map[string]any)
	if data == nil {
		t.Fatalf("缺 structuredContent：%s", rec.Body.String())
	}
	return data, rec.Body.String()
}

// zip 文件的 Base64，模拟 AI 那头把包传上来
func zipB64(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestMCPListsAITools(t *testing.T) {
	guardStore(t, map[string]string{})
	tok := mcpToken(t, apiLevelRead, 0)
	rec := mcpPost(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, tok)
	var out struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	got := map[string]bool{}
	for _, tl := range out.Result.Tools {
		got[tl.Name] = true
	}
	for _, want := range []string{"ai_site_rules", "ai_check_package", "ai_publish", "ai_deploy_status", "ai_versions"} {
		if !got[want] {
			t.Fatalf("MCP 里少了工具 %s", want)
		}
	}
	// 确认发布这类操作压根不给工具，只能人在面板里点
	for _, never := range []string{"ai_confirm", "ai_cancel", "ai_settings"} {
		if got[never] {
			t.Fatalf("不该出现 %s：确认、取消只给人在面板里点", never)
		}
	}
}

// 传包检查 + 申请发布，一条链走通
func TestMCPCheckThenPublish(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	// aiTestEnv 会换数据目录，部署记录得跟着挪，否则落在旧路径上互相污染
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}

	tok := mcpToken(t, apiLevelWrite, 1)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>ai 做的</h1>"},
		{name: "style.css", body: "body{}"},
	})

	// 第一步：只检查
	data, raw := mcpCallAI(t, tok, "ai_check_package", map[string]any{
		"package_base64": zipB64(t, pkg),
	})
	if data["isError"] == true {
		t.Fatalf("检查不该失败：%s", raw)
	}
	if data["passed"] != true {
		t.Fatalf("正常包应通过：%s", raw)
	}
	if data["deployable"] != true {
		t.Fatalf("确认模式下通过就该能发：%s", raw)
	}
	checkID, _ := data["check_id"].(string)
	if checkID == "" {
		t.Fatalf("没给 check_id：%s", raw)
	}

	// 第二步：拿 check_id 去发，不用再传一遍包
	data, raw = mcpCallAI(t, tok, "ai_publish", map[string]any{
		"check_id": checkID, "request_id": "req-1",
	})
	if data["isError"] == true {
		t.Fatalf("发布不该报错：%s", raw)
	}
	if data["published"] != true {
		t.Fatalf("应该受理：%s", raw)
	}
	dep, _ := data["deployment"].(map[string]any)
	if dep == nil || dep["status"] != aiStWaitingConfirm {
		t.Fatalf("确认模式下应停在「等确认」：%s", raw)
	}
	// 网站目录这会儿必须还没动 —— 人没点确认之前不许换文件
	idx, err := os.ReadFile(site.RootPath + "/index.html")
	if err != nil || !strings.Contains(string(idx), "old") {
		t.Fatalf("人还没确认就把线上文件换了，绝对不行：%s", string(idx))
	}
}

// 一步到位：包和 request_id 一起给，检查通过就直接提交
func TestMCPPublishInOneShot(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelWrite, 1)
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>one shot</h1>"}})

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-2",
	})
	if data["published"] != true {
		t.Fatalf("应该一步受理成功：%s", raw)
	}
	if _, ok := data["check"].(map[string]any); !ok {
		t.Fatalf("一步到位也要把检查报告带回来：%s", raw)
	}

	// 同一个 request_id 再发一次：幂等，回原来那条，不许多插一条
	data, raw = mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-2",
	})
	if data["published"] != true {
		t.Fatalf("重试应该回原来那条：%s", raw)
	}
	first, _ := data["deployment"].(map[string]any)
	if first == nil || first["request_id"] != "req-2" {
		t.Fatalf("幂等回的不对：%s", raw)
	}
}

// 带 PHP 的包：检查就挂了，绝不能提交发布
func TestMCPPublishRejectsServerCode(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelWrite, 1)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "wp.php", body: "<?php system($_GET['c']); ?>"},
	})

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-3",
	})
	if data["published"] != false {
		t.Fatalf("带 PHP 的包不该被受理：%s", raw)
	}
	chk, _ := data["check"].(map[string]any)
	if chk == nil || chk["passed"] != false {
		t.Fatalf("应该回一份没通过的报告：%s", raw)
	}
	if v, _ := chk["violations"].([]any); len(v) == 0 {
		t.Fatalf("得说清楚哪儿不对：%s", raw)
	}
	if _, busy := aiDeploys.activeForSite(1); busy {
		t.Fatal("检查没过还占了发布位")
	}
}

// 只读令牌不能传包、不能发布
func TestMCPReadTokenCannotPublish(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{"request_id": "x"})
	if data["isError"] != true {
		t.Fatalf("只读令牌不该能发布：%s", raw)
	}
	if !strings.Contains(raw, "权限不够") {
		t.Fatalf("拒绝的理由要说清楚：%s", raw)
	}
}

// 单站令牌：报别的站的名字，直接拒
func TestMCPRejectsCrossSite(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	a := aiTestSite(t, 1, "s1")
	b := aiTestSite(t, 2, "s2")
	db.Sites = []Site{a, b}
	db.AIDeploy = []AIDeploySetting{
		{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1},
		{SiteID: 2, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1},
	}
	tok := mcpToken(t, apiLevelWrite, 1)
	data, raw := mcpCallAI(t, tok, "ai_site_rules", map[string]any{"site": "s2"})
	if data["isError"] != true {
		t.Fatalf("单站令牌不该看到 s2：%s", raw)
	}
	// 不填站点名就默认自己绑的那个
	data, raw = mcpCallAI(t, tok, "ai_site_rules", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("不填站点应默认绑定的站：%s", raw)
	}
	info, _ := data["site"].(map[string]any)
	if info == nil || info["name"] != "s1" {
		t.Fatalf("应返回 s1 的规则：%s", raw)
	}
}

// 规则里要如实说清几件事：能不能发、走哪些地址、MCP 有哪些工具
func TestMCPRulesPayloadKeys(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 3}}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "ai_site_rules", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("查规则不该失败：%s", raw)
	}
	if data["can_publish"] != true {
		t.Fatalf("开着确认模式应该能发：%s", raw)
	}
	if tools, _ := data["mcp_tools"].([]any); len(tools) != 5 {
		t.Fatalf("mcp_tools 应列 5 个：%s", raw)
	}
	ep, _ := data["endpoints"].(map[string]any)
	if ep == nil || ep["human_only"] == nil {
		t.Fatalf("要说清楚哪些只能人干：%s", raw)
	}
}

// 空站点：能退回的版本是空的，现在跑的是空的，别报错
func TestMCPVersionsEmpty(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "ai_versions", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("查版本不该失败：%s", raw)
	}
	if items, _ := data["items"].([]any); len(items) != 0 {
		t.Fatalf("新站不该有历史版本：%s", raw)
	}
}

// 这一条是拿血换的：/mcp 原来被 storeGuard 套着全局写锁，AI 工具内部又 RLock 一遍，
// 同一把锁重入，整个面板当场冻住，连线都进不来，只能杀进程重启。
// 测试必须从中间件那一层往下打，绕过去测 handler 是测不出来的。
func TestMCPUnderStoreGuardDoesNotDeadlock(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelDeploy, 1)

	h := storeGuard(recoverPanic(securityHeaders(mcpAuth(handleMCP))))
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ai_site_rules","arguments":{}}}`

	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("应该正常返回，实际 %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("MCP 调 AI 工具把整个面板卡住了：storeGuard 的全局锁和工具内部的锁重入")
	}
}

// 部署令牌（不是 write 级）也要能发网页：这串令牌本来就是给 AI 用的
func TestMCPDeployTokenCanPublish(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelDeploy, 1)
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>deploy token</h1>"}})

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-deploy-tok",
	})
	if data["isError"] == true || data["published"] != true {
		t.Fatalf("发网页的令牌应该能发：%s", raw)
	}
	// 但普通写工具（建备份）不在这串令牌的范围里
	data, raw = mcpCallAI(t, tok, "create_backup", map[string]any{})
	if data["isError"] != true {
		t.Fatalf("发网页的令牌不该能建备份：%s", raw)
	}
}
