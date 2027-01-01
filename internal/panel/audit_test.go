package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func todayStr() string { return time.Now().Format("2006-01-02") }

// auditData 拆 {"code":0,"data":{...}} 这层信封，直接给测试看里面。
func auditData(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("接口报错了 code=%d msg=%s", env.Code, env.Msg)
	}
	if err := json.Unmarshal(env.Data, v); err != nil {
		t.Fatalf("data 解不开：%s", string(env.Data))
	}
}

func TestLogAuditRing(t *testing.T) {
	guardStore(t, map[string]string{})
	for i := 0; i < maxAuditRows+5; i++ {
		db.logAudit(AuditEntry{Source: "api", Actor: "api:测试", Path: fmt.Sprintf("/api/x/%d", i)})
	}
	if len(db.Audits) != maxAuditRows {
		t.Fatalf("审计账要卡在上限 %d 条，实际 %d", maxAuditRows, len(db.Audits))
	}
	last := db.Audits[len(db.Audits)-1]
	if last.Path != fmt.Sprintf("/api/x/%d", maxAuditRows+4) {
		t.Errorf("最新的应该留在最后，实际 %q", last.Path)
	}
	if last.At == "" {
		t.Error("时间没自动补上")
	}
	if last.ID <= db.Audits[0].ID {
		t.Error("ID 要跟着往上走")
	}
}

func TestLogAuditKillsSpoofedID(t *testing.T) {
	guardStore(t, map[string]string{})
	// 调用方传进来的 ID 一律不认，不然能靠伪造自增号把账搅乱
	db.logAudit(AuditEntry{ID: 999999, Path: "/api/x"})
	if db.Audits[0].ID == 999999 {
		t.Error("外部传的 ID 不该被采信")
	}
}

func TestBumpTokenDaily(t *testing.T) {
	tok := &APIToken{}
	today := todayStr()
	bumpTokenDaily(tok, today)
	bumpTokenDaily(tok, today)
	if tok.Daily[today] != 2 {
		t.Fatalf("今天应该记 2 次，实际 %d", tok.Daily[today])
	}
	// 攒一堆过期的日子，下一次进来要自动清掉
	old := time.Now().AddDate(0, 0, -60).Format("2006-01-02")
	for i := 0; i < auditKeepDays+3; i++ {
		tok.Daily[time.Now().AddDate(0, 0, -(i+31)).Format("2006-01-02")] = 1
	}
	tok.Daily[old] = 1
	bumpTokenDaily(tok, today)
	if _, ok := tok.Daily[old]; ok {
		t.Error("60 天前的日子该被清掉，留着就是无限涨")
	}
	if tok.Daily[today] != 3 {
		t.Errorf("今天应该是 3 次，实际 %d", tok.Daily[today])
	}
	// 只清过期，不能把今天一起清掉
	if len(tok.Daily) == 0 {
		t.Error("清过头了")
	}
}

func TestTokenTenantLabel(t *testing.T) {
	guardStore(t, map[string]string{})
	db.Customers = []Customer{{ID: 3, Name: "张三"}, {ID: 4, Name: "李四"}}
	db.Sites = []Site{
		{ID: 1, Name: "站一", CustomerID: 3},
		{ID: 2, Name: "站二"},
	}
	cases := []struct {
		tok  *APIToken
		want string
	}{
		{&APIToken{SiteID: 1}, "张三"},
		{&APIToken{SiteID: 2}, "站点：站二"},
		{&APIToken{SiteID: 99}, "站点（已删）"},
		{&APIToken{}, "整机"},
		{nil, ""},
	}
	for _, c := range cases {
		if got := tokenTenantLabel(c.tok); got != c.want {
			t.Errorf("租户算错了：想 %q，实际 %q", c.want, got)
		}
	}
	// 客户名空着的时候不能返回空字符串当租户，否则账全糊在一起
	db.Customers[0].Name = ""
	if got := tokenTenantLabel(&APIToken{SiteID: 1}); got != "站点：站一" {
		t.Errorf("客户没名字要退回站点名，实际 %q", got)
	}
}

func resetRate() {
	apiRateMu.Lock()
	apiRateTable = map[int]*apiRateWindow{}
	apiRateMu.Unlock()
}

func TestAPIAuthAuditsSuccess(t *testing.T) {
	plain, _ := seedToken(t, apiLevelRead, "")
	resetRate()
	db.Audits = nil
	h := apiAuth(func(w http.ResponseWriter, r *http.Request) { okJSON(w, nil, "ok") })

	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req.Header.Set("X-API-Token", plain)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != 200 {
		t.Fatalf("应该放行，状态码 %d", rec.Code)
	}
	if len(db.Audits) != 1 {
		t.Fatalf("这次调用应该有 1 条账，实际 %d", len(db.Audits))
	}
	e := db.Audits[0]
	if e.Actor != "api:查询机器人" || e.Method != "GET" || e.Path != "/api/sites" {
		t.Errorf("账记歪了：%+v", e)
	}
	if e.Status != 200 || e.Tenant != "整机" || e.Source != "api" {
		t.Errorf("状态/租户/来源不对：%+v", e)
	}
	if e.IP == "" {
		t.Error("IP 应该记上，出事第一句话就是问从哪来的")
	}
}

func TestAPIAuthAuditsDenied(t *testing.T) {
	plain, _ := seedToken(t, apiLevelRead, "")
	resetRate()
	db.Audits = nil
	h := apiAuth(func(w http.ResponseWriter, r *http.Request) { okJSON(w, nil, "ok") })

	// 只读令牌想写：403 要留痕
	req := httptest.NewRequest(http.MethodPost, "/api/sites", nil)
	req.Header.Set("X-API-Token", plain)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("只读令牌不该能建站，状态码 %d", rec.Code)
	}
	if len(db.Audits) != 1 || db.Audits[0].Status != 403 {
		t.Fatalf("被拒的调用也要记，实际 %+v", db.Audits)
	}
	if db.Audits[0].Note == "" {
		t.Error("拒绝原因要写清楚，光一个 403 看不出来为什么")
	}

	// 无效令牌：401 记一条，身份标成"无效令牌"
	db.Audits = nil
	req = httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req.Header.Set("X-API-Token", "sanyi_wrongwrongwrong")
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("废令牌应该 401，实际 %d", rec.Code)
	}
	if len(db.Audits) != 1 || db.Audits[0].Actor != "无效令牌" || db.Audits[0].Status != 401 {
		t.Fatalf("废令牌撞门最该留痕，实际 %+v", db.Audits)
	}
}

func TestAPIAuthAuditsNothingWithoutToken(t *testing.T) {
	guardStore(t, map[string]string{})
	resetRate()
	h := apiAuth(func(w http.ResponseWriter, r *http.Request) { okJSON(w, nil, "ok") })
	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	h(httptest.NewRecorder(), req)
	if len(db.Audits) != 0 {
		t.Errorf("连令牌都没带的请求是扫描器噪音，不该记账，实际 %d 条", len(db.Audits))
	}
}

func TestAuditListFilters(t *testing.T) {
	guardStore(t, map[string]string{})
	db.logAudit(AuditEntry{Source: "api", Actor: "api:A", Tenant: "张三", Path: "/api/1"})
	db.logAudit(AuditEntry{Source: "api", Actor: "api:B", Tenant: "李四", Path: "/api/2"})
	db.logAudit(AuditEntry{Source: "api", Actor: "api:A", Tenant: "张三", Path: "/api/3"})

	// 不带参数：最新在前
	rec := httptest.NewRecorder()
	apiAuditList(rec, httptest.NewRequest(http.MethodGet, "/api/audit", nil))
	var out struct {
		Items []AuditEntry `json:"items"`
		Total int          `json:"total"`
	}
	auditData(t, rec, &out)
	if out.Total != 3 || len(out.Items) != 3 {
		t.Fatalf("应该 3 条，实际 %+v", out)
	}
	if out.Items[0].Path != "/api/3" {
		t.Errorf("最新的排第一，实际 %q", out.Items[0].Path)
	}

	// 按租户筛
	rec = httptest.NewRecorder()
	apiAuditList(rec, httptest.NewRequest(http.MethodGet, "/api/audit?tenant=%E5%BC%A0%E4%B8%89", nil))
	auditData(t, rec, &out)
	if out.Total != 2 {
		t.Errorf("张三应该 2 条，实际 %d", out.Total)
	}

	// 按谁筛（模糊）
	rec = httptest.NewRecorder()
	apiAuditList(rec, httptest.NewRequest(http.MethodGet, "/api/audit?actor=B", nil))
	auditData(t, rec, &out)
	if out.Total != 1 || out.Items[0].Path != "/api/2" {
		t.Errorf("按令牌名筛错了：%+v", out)
	}

	// 分页
	rec = httptest.NewRecorder()
	apiAuditList(rec, httptest.NewRequest(http.MethodGet, "/api/audit?page=2&page_size=2", nil))
	var page struct {
		Items   []AuditEntry `json:"items"`
		Total   int          `json:"total"`
		HasMore bool         `json:"has_more"`
	}
	auditData(t, rec, &page)
	if page.Total != 3 || len(page.Items) != 1 || page.HasMore {
		t.Errorf("第 2 页应该只剩 1 条且没有下一页：%+v", page)
	}
}

func TestTokenUsageSummary(t *testing.T) {
	guardStore(t, map[string]string{})
	db.Customers = []Customer{{ID: 3, Name: "张三"}}
	db.Sites = []Site{{ID: 1, Name: "站一", CustomerID: 3}}
	today := todayStr()
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	longAgo := time.Now().AddDate(0, 0, -20).Format("2006-01-02")
	db.Tokens = []APIToken{
		{ID: 1, Name: "整机钥匙", Prefix: "sanyi_aaaa", Level: apiLevelRead, Status: 1, Calls: 100,
			Daily: map[string]int{today: 3, yesterday: 1}},
		{ID: 2, Name: "张三的钥匙", Prefix: "sanyi_bbbb", Level: apiLevelRead, Status: 1, SiteID: 1,
			Daily: map[string]int{today: 5, longAgo: 40}},
	}

	rec := httptest.NewRecorder()
	apiTokenUsage(rec, httptest.NewRequest(http.MethodGet, "/api/tokens/usage?days=7", nil))
	var out struct {
		Days   int `json:"days"`
		Tokens []struct {
			ID     int            `json:"id"`
			Tenant string         `json:"tenant"`
			Calls  int            `json:"calls"`
			Today  int            `json:"today"`
			Window int            `json:"window"`
			Daily  map[string]int `json:"daily"`
		} `json:"tokens"`
		Tenants []struct {
			Tenant string `json:"tenant"`
			Window int    `json:"window"`
			Today  int    `json:"today"`
		} `json:"tenants"`
		Daily []struct {
			Date  string `json:"date"`
			Total int    `json:"total"`
		} `json:"daily"`
	}
	auditData(t, rec, &out)
	if out.Days != 7 || len(out.Tokens) != 2 {
		t.Fatalf("窗口/令牌数不对：%+v", out)
	}
	// 窗口内用得多的排前面
	if out.Tokens[0].ID != 2 {
		t.Errorf("5 次该排在 4 次前面，实际第一个是 %d", out.Tokens[0].ID)
	}
	if out.Tokens[0].Tenant != "张三" || out.Tokens[0].Window != 5 {
		t.Errorf("令牌账算错：%+v", out.Tokens[0])
	}
	// 20 天前的 40 次不算进 7 天窗口，但终身累计还在
	if out.Tokens[0].Today != 5 {
		t.Errorf("今天的数不对：%+v", out.Tokens[0])
	}
	if _, ok := out.Tokens[0].Daily[longAgo]; ok {
		t.Error("窗口外的日子不该出现在按天明细里")
	}
	// 租户合计：张三 5 次、整机 4 次
	if len(out.Tenants) != 2 || out.Tenants[0].Tenant != "张三" || out.Tenants[0].Window != 5 {
		t.Errorf("租户汇总不对：%+v", out.Tenants)
	}
	// 逐日曲线补齐 7 天，不留空洞
	if len(out.Daily) != 7 {
		t.Fatalf("逐日应该有 7 天，实际 %d", len(out.Daily))
	}
	if out.Daily[6].Date != today || out.Daily[6].Total != 8 {
		t.Errorf("今天合计应该 8 次，实际 %+v", out.Daily[6])
	}
}

func TestAuditNoStoreNoPanic(t *testing.T) {
	// 面板还没加载台账时（比如刚启动、store.json 坏了走空台账）
	// 记账不能把请求打死
	old := db
	db = nil
	defer func() { db = old }()
	recordAPICall(httptest.NewRequest(http.MethodGet, "/api/x", nil), 1, 200, 0, "")
}

// 路径写错的时候要回一句人话，不能让客户端收到 302 跳登录页
// ——那种情况下对方会以为钥匙坏了，其实是接口名打错了。
func TestUnknownAPIPathReturns404JSON(t *testing.T) {
	guardStore(t, map[string]string{})
	h := buildHandler()
	req := httptest.NewRequest(http.MethodGet, "/api/definitely-not-here", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知接口应该 404，实际 %d，body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "没这个接口") {
		t.Errorf("得告诉人家哪儿错了，实际 %s", rec.Body.String())
	}
	// 带 v1 的写错路径也一样
	req = httptest.NewRequest(http.MethodGet, "/api/v1/nope", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("/api/v1 下的未知接口也该 404，实际 %d", rec.Code)
	}
	// 真实接口不能被兜底抢走
	req = httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("openapi.json 被兜底抢了，实际 %d", rec.Code)
	}
}

// 只给 page_size 不给 page 时，要按第 1 页切，不能把整本账一次吐出来
func TestAuditListPageSizeOnly(t *testing.T) {
	guardStore(t, map[string]string{})
	for i := 0; i < 30; i++ {
		db.logAudit(AuditEntry{Source: "api", Actor: "api:A", Path: "/api/x"})
	}
	rec := httptest.NewRecorder()
	apiAuditList(rec, httptest.NewRequest(http.MethodGet, "/api/audit?page_size=5", nil))
	var out struct {
		Items   []AuditEntry `json:"items"`
		Total   int          `json:"total"`
		HasMore bool         `json:"has_more"`
	}
	auditData(t, rec, &out)
	if len(out.Items) != 5 || out.Total != 30 || !out.HasMore {
		t.Fatalf("要 5 条就该只给 5 条，实际 %d 条 total=%d has_more=%v", len(out.Items), out.Total, out.HasMore)
	}
}
