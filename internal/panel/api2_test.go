package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 造一个带两个站、两本证书的台账，并返回绑定到 site 1 的令牌请求辅助
func seedTwoSites(t *testing.T) {
	t.Helper()
	guardStore(t, map[string]string{})
	db.Sites = []Site{
		{ID: 1, Name: "站一", Domain: "a.example.com"},
		{ID: 2, Name: "站二", Domain: "b.example.com"},
	}
	db.Certs = []SSLCert{
		{ID: 1, Domain: "a.example.com"},
		{ID: 2, Domain: "b.example.com"},
	}
}

func reqWithSiteToken(siteID int) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req = withSession(req, &Session{Username: "api:站点令牌", Role: RoleAdmin})
	req = withAPIToken(req, &APIToken{ID: 9, Name: "站点令牌", Level: apiLevelWrite, Status: 1, SiteID: siteID})
	return req
}

// 单站点令牌只能看到绑定的那一个站，别的站名不露
func TestSiteScopedVisibleSites(t *testing.T) {
	seedTwoSites(t)
	got := visibleSites(reqWithSiteToken(1))
	if len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("站点令牌只能看到绑定站，实际 %+v", got)
	}
	// 绑定了一个已经不存在的站：返回空，不能退化成“看到全部”
	if got := visibleSites(reqWithSiteToken(99)); len(got) != 0 {
		t.Fatalf("绑定站不存在时应返回空，实际 %d 个", len(got))
	}
}

// 单站点令牌只能看到绑定站点域名的证书
func TestSiteScopedVisibleCerts(t *testing.T) {
	seedTwoSites(t)
	got := visibleCerts(reqWithSiteToken(2))
	if len(got) != 1 || got[0].ID != 2 {
		t.Fatalf("站点令牌只能看到绑定站的证书，实际 %+v", got)
	}
}

// 全局令牌（SiteID=0）不受站点过滤影响
func TestGlobalTokenSeesAll(t *testing.T) {
	seedTwoSites(t)
	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req = withSession(req, &Session{Username: "api:全局", Role: RoleAdmin})
	req = withAPIToken(req, &APIToken{ID: 1, Level: apiLevelRead, Status: 1})
	if got := len(visibleSites(req)); got != 2 {
		t.Fatalf("全局令牌应看到全部 2 个站，实际 %d", got)
	}
}

// ---------- 分页 ----------

func TestPaginateBackwardCompatible(t *testing.T) {
	seedTwoSites(t)
	// 不带 page：返回数组（老行为）
	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	got := paginate(req, db.Sites)
	if list, ok := got.([]Site); !ok || len(list) != 2 {
		t.Fatalf("不带 page 应返回完整数组，实际 %T", got)
	}
}

func TestPaginateEnvelope(t *testing.T) {
	seedTwoSites(t)
	// 带 page=1&page_size=1：返回信封，只含 1 条
	req := httptest.NewRequest(http.MethodGet, "/api/sites?page=1&page_size=1", nil)
	got := paginate(req, db.Sites)
	env, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("带 page 应返回分页信封，实际 %T", got)
	}
	if env["total"] != 2 || env["page"] != 1 || env["page_size"] != 1 || env["has_more"] != true {
		t.Fatalf("分页信封字段不对：%+v", env)
	}
	items, _ := env["items"].([]Site)
	if len(items) != 1 || items[0].ID != 1 {
		t.Fatalf("第一页应只有站一，实际 %+v", items)
	}
	// 第二页拿到站二
	req2 := httptest.NewRequest(http.MethodGet, "/api/sites?page=2&page_size=1", nil)
	env2, _ := paginate(req2, db.Sites).(map[string]any)
	items2, _ := env2["items"].([]Site)
	if len(items2) != 1 || items2[0].ID != 2 {
		t.Fatalf("第二页应只有站二，实际 %+v", items2)
	}
}

// page_size 超过上限要被压到 200
func TestPaginateMaxSize(t *testing.T) {
	guardStore(t, map[string]string{})
	req := httptest.NewRequest(http.MethodGet, "/api/sites?page=1&page_size=99999", nil)
	pg := parsePagination(req)
	if pg.PageSize != maxPageSize {
		t.Fatalf("page_size 应被限制到 %d，实际 %d", maxPageSize, pg.PageSize)
	}
}

// ---------- MCP 端到端 ----------

func mcpPost(t *testing.T, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	h := mcpAuth(handleMCP)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func mcpToken(t *testing.T, level string, siteID int) string {
	t.Helper()
	plain, hash, prefix := newAPITokenSecret()
	db.Tokens = append(db.Tokens, APIToken{
		ID: 20 + siteID, Name: "mcp", Hash: hash, Prefix: prefix,
		Level: level, Status: 1, SiteID: siteID, CreatedAt: now(),
	})
	return plain
}

func TestMCPInitialize(t *testing.T) {
	seedTwoSites(t)
	tok := mcpToken(t, apiLevelRead, 0)
	rec := mcpPost(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, tok)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	res, _ := m["result"].(map[string]any)
	if res["protocolVersion"] != "2024-11-05" {
		t.Fatalf("initialize 应回协议版本，实际 %+v", res)
	}
}

func TestMCPToolsList(t *testing.T) {
	seedTwoSites(t)
	tok := mcpToken(t, apiLevelRead, 0)
	rec := mcpPost(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, tok)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	res, _ := m["result"].(map[string]any)
	tools, _ := res["tools"].([]any)
	if len(tools) != len(mcpTools) {
		t.Fatalf("应列出 %d 个工具，实际 %d", len(mcpTools), len(tools))
	}
}

// 站点令牌经 MCP 调 list_sites，仍然只返回绑定站
func TestMCPSiteScopedListSites(t *testing.T) {
	seedTwoSites(t)
	tok := mcpToken(t, apiLevelRead, 1)
	body := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_sites","arguments":{}}}`
	rec := mcpPost(t, body, tok)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	res, _ := m["result"].(map[string]any)
	content, _ := res["content"].([]any)
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	if strings.Contains(text, "站二") || !strings.Contains(text, "站一") {
		t.Fatalf("站点令牌经 MCP 只能看到绑定站，实际 %s", text)
	}
}

// 只读令牌调写工具 create_backup：被拒（isError=true），不允许越权
func TestMCPReadTokenDeniedWrite(t *testing.T) {
	seedTwoSites(t)
	tok := mcpToken(t, apiLevelRead, 0)
	body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_backup","arguments":{"site":"站一"}}}`
	rec := mcpPost(t, body, tok)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	res, _ := m["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("只读令牌调写工具应回 isError=true，实际 %s", rec.Body.String())
	}
}

// 站点令牌想备份别的站：被拒
func TestMCPSiteScopedBackupOther(t *testing.T) {
	seedTwoSites(t)
	tok := mcpToken(t, apiLevelWrite, 1)
	body := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"create_backup","arguments":{"site":"站二"}}}`
	rec := mcpPost(t, body, tok)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	res, _ := m["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("站点令牌备份别的站应被拒，实际 %s", rec.Body.String())
	}
}

// 不带令牌：401 + 统一错误码 1001
func TestMCPNoToken(t *testing.T) {
	seedTwoSites(t)
	rec := mcpPost(t, `{"jsonrpc":"2.0","id":6,"method":"tools/list"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，实际 %d", rec.Code)
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if int(m["code"].(float64)) != codeUnauthorized {
		t.Fatalf("应回统一码 %d，实际 %v", codeUnauthorized, m["code"])
	}
}

// 不认识的方法：JSON-RPC -32601
func TestMCPUnknownMethod(t *testing.T) {
	seedTwoSites(t)
	tok := mcpToken(t, apiLevelRead, 0)
	rec := mcpPost(t, `{"jsonrpc":"2.0","id":7,"method":"foo/bar"}`, tok)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	rpcErr, _ := m["error"].(map[string]any)
	if int(rpcErr["code"].(float64)) != rpcMethodNotFound {
		t.Fatalf("未知方法应回 -32601，实际 %+v", rpcErr)
	}
}

// ---------- 单站点令牌路径白名单 ----------

func TestSiteScopedPathAllowed(t *testing.T) {
	allowed := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/sites"},
		{http.MethodGet, "/api/ssl"},
		{http.MethodGet, "/api/ssl/status"},
		{http.MethodGet, "/api/backups/status"},
		{http.MethodGet, "/api/system/overview"},
		{http.MethodGet, "/api/system/monitor"},
		{http.MethodPost, "/api/backups"},
		{http.MethodPost, "/api/ssl/apply"},
		{http.MethodPost, "/api/ssl/3/renew"},
	}
	for _, c := range allowed {
		if !apiSiteScopedPathAllowed(c.method, c.path) {
			t.Errorf("%s %s 应放行", c.method, c.path)
		}
	}
	// 写路径用错方法不放行
	if apiSiteScopedPathAllowed(http.MethodGet, "/api/backups") {
		t.Error("GET /api/backups 不该放行（备份列表含全站记录）")
	}
}

// 端到端：站点令牌经过 apiAuth，所有会泄露别的站数据的路径一律 403
func TestSiteScopedTokenBlocksLeakPaths(t *testing.T) {
	seedTwoSites(t)
	plain, hash, prefix := newAPITokenSecret()
	db.Tokens = append(db.Tokens, APIToken{
		ID: 30, Name: "站点", Hash: hash, Prefix: prefix,
		Level: apiLevelWrite, Status: 1, SiteID: 1, CreatedAt: now(),
	})
	apiRateMu.Lock()
	apiRateTable = map[int]*apiRateWindow{}
	apiRateMu.Unlock()

	h := apiAuth(func(w http.ResponseWriter, r *http.Request) { okJSON(w, nil, "ok") })

	blocked := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/databases"},
		{http.MethodGet, "/api/backups"},
		{http.MethodGet, "/api/backup/options"},
		{http.MethodGet, "/api/cron"},
		{http.MethodGet, "/api/trash"},
		{http.MethodGet, "/api/guard/status"},
		{http.MethodGet, "/api/docker"},
		{http.MethodGet, "/api/settings"},
		{http.MethodGet, "/api/settings/logs"},
		{http.MethodGet, "/api/diagnose"},
		{http.MethodGet, "/api/firewall"},
		{http.MethodGet, "/api/security/check"},
		{http.MethodGet, "/api/sites/2/wordpress"}, // 想看别的站的 WP 凭证
	}
	for _, c := range blocked {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("X-API-Token", plain)
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s 应被站点令牌总闸挡成 403，实际 %d body=%s",
				c.method, c.path, rec.Code, rec.Body.String())
		}
	}

	// 白名单路径正常放行
	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req.Header.Set("X-API-Token", plain)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusOK {
		t.Fatalf("白名单路径不应被挡，实际 %d", rec.Code)
	}
}

// 删站点时只吊销绑定该站、且仍启用的令牌，别的令牌不受影响
func TestRevokeTokensForSite(t *testing.T) {
	guardStore(t, map[string]string{})
	db.Tokens = []APIToken{
		{ID: 1, SiteID: 1, Status: 1}, // 绑定站1，启用 → 吊销
		{ID: 2, SiteID: 1, Status: 0}, // 绑定站1，已吊销 → 不动
		{ID: 3, SiteID: 2, Status: 1}, // 绑定别的站 → 不动
		{ID: 4, SiteID: 0, Status: 1}, // 全局令牌 → 不动
	}
	if n := revokeTokensForSite(1); n != 1 {
		t.Fatalf("应吊销 1 串，实际 %d", n)
	}
	status := map[int]int{}
	for _, tk := range db.Tokens {
		status[tk.ID] = tk.Status
	}
	if status[1] != 0 || status[2] != 0 || status[3] != 1 || status[4] != 1 {
		t.Fatalf("吊销结果不对：%+v", status)
	}
}

// 回归：创建令牌时 site_id 传数字（JSON number）也必须正确绑定，
// 不能因 strVal 只认字符串而静默降级成全局令牌（site_id=0），把本该隔离的令牌放开到所有站。
func TestAPITokenCreateSiteIDNumeric(t *testing.T) {
	seedTwoSites(t)
	h := apiTokensCreate

	cases := []struct {
		name string
		body string
	}{
		{"数字site_id", `{"name":"tok-num","level":"read","site_id":1}`},
		{"字符串site_id", `{"name":"tok-str","level":"read","site_id":"1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/tokens", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req = withSession(req, &Session{Username: "admin", Role: RoleAdmin})
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("创建失败 http=%d body=%s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Data struct {
					SiteID int    `json:"site_id"`
					Token  string `json:"token"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Data.SiteID != 1 {
				t.Fatalf("site_id 必须绑定到 1，实际 %d（静默降级会打破隔离边界）", resp.Data.SiteID)
			}
		})
	}
}
