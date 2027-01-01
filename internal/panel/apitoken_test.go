package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 令牌本身的性质：前缀、hash 对得上、每次都不一样、前缀能认出来。
func TestNewAPITokenSecret(t *testing.T) {
	p1, h1, pre1 := newAPITokenSecret()
	p2, h2, _ := newAPITokenSecret()
	if !strings.HasPrefix(p1, apiTokenPrefix) {
		t.Errorf("令牌应该有 %s 前缀，实际 %s", apiTokenPrefix, p1)
	}
	if hashSecret(p1) != h1 {
		t.Error("hash 和明文对不上")
	}
	if len(pre1) != 14 || !strings.HasPrefix(p1, pre1) {
		t.Errorf("前缀应该是令牌前 14 位，实际 %q", pre1)
	}
	if p1 == p2 || h1 == h2 {
		t.Error("两次生成的令牌不能一样")
	}
}

func seedToken(t *testing.T, level string, expires string) (plain string, id int) {
	t.Helper()
	plain, hash, prefix := newAPITokenSecret()
	guardStore(t, map[string]string{})
	db.Tokens = []APIToken{{
		ID: 7, Name: "查询机器人", Hash: hash, Prefix: prefix,
		Level: level, ExpiresAt: expires, Status: 1, CreatedAt: now(),
	}}
	return plain, 7
}

func TestFindTokenBySecret(t *testing.T) {
	plain, _ := seedToken(t, apiLevelRead, "")
	if tok := findTokenBySecret(plain); tok == nil || tok.ID != 7 {
		t.Fatal("正确的令牌应该能找到")
	}
	if findTokenBySecret("sanyi_wrongwrongwrong") != nil {
		t.Error("瞎编的令牌不能通过")
	}
	if findTokenBySecret("") != nil {
		t.Error("空令牌不能通过")
	}
	// 吊销后立刻失效
	db.Tokens[0].Status = 0
	if findTokenBySecret(plain) != nil {
		t.Error("吊销的令牌还能用，等于吊销没用")
	}
}

func TestApiTokenExpired(t *testing.T) {
	cases := []struct {
		exp  string
		want bool
	}{
		{"", false},
		{now()[:10], false},   // 今天到期，今天还能用
		{"2020-01-01", true},  // 早就过期
		{"2999-12-31", false}, // 还没到
	}
	for _, c := range cases {
		tok := &APIToken{ExpiresAt: c.exp}
		if got := apiTokenExpired(tok); got != c.want {
			t.Errorf("过期时间 %q 判断错了，期望 %v 实际 %v", c.exp, c.want, got)
		}
	}
}

// 写接口白名单：只放四个，别的（尤其是删站、恢复备份）一个都不能漏。
func TestApiTokenWriteAllowed(t *testing.T) {
	allowed := []string{"/api/backups", "/api/ssl/apply", "/api/ssl/12/renew", "/api/diagnose"}
	for _, p := range allowed {
		if !apiTokenWriteAllowed(http.MethodPost, p) {
			t.Errorf("%s 应该允许", p)
		}
	}
	denied := []string{
		"/api/sites", "/api/sites/3", "/api/databases", "/api/market/install",
		"/api/users", "/api/firewall", "/api/settings/panel",
		"/api/backups/3/restore", // 恢复会覆盖站点文件，属于高危
		"/api/files/write", "/api/cron",
	}
	for _, p := range denied {
		if apiTokenWriteAllowed(http.MethodPost, p) {
			t.Errorf("%s 不该允许 API 调用", p)
		}
	}
	// 用非 POST 方法也不能钻进来
	if apiTokenWriteAllowed(http.MethodPut, "/api/backups") {
		t.Error("PUT 不该走白名单")
	}
}

func TestApiTokenPathBlocked(t *testing.T) {
	for _, p := range []string{"/api/users", "/api/users/3", "/api/tokens", "/api/tokens/1/revoke",
		"/api/files", "/api/files/read", "/api/files/download", "/api/diagnose/download/1"} {
		if !apiTokenPathBlocked(p) {
			t.Errorf("%s 要对令牌封死", p)
		}
	}
	for _, p := range []string{"/api/sites", "/api/databases", "/api/settings", "/api/diagnose"} {
		if apiTokenPathBlocked(p) {
			t.Errorf("%s 不该被封", p)
		}
	}
}

func TestApiRateAllow(t *testing.T) {
	apiRateMu.Lock()
	apiRateTable = map[int]*apiRateWindow{}
	apiRateMu.Unlock()
	n := 0
	for i := 0; i < apiRatePerMin; i++ {
		if apiRateAllow(1) {
			n++
		}
	}
	if n != apiRatePerMin {
		t.Fatalf("一分钟内应该放过 %d 次，实际 %d", apiRatePerMin, n)
	}
	if apiRateAllow(1) {
		t.Error("超了每分钟上限还放行，限流等于没有")
	}
	if !apiRateAllow(2) {
		t.Error("限流要按令牌各算各的，不能一个令牌把别人拖下水")
	}
}

// 令牌会话必须被下游认成"管理员"，否则查列表会返回空、写操作会被 adminOnly 挡住。
func TestAPIUserIsRecognized(t *testing.T) {
	guardStore(t, map[string]string{})
	db.Sites = []Site{{ID: 1, Name: "a"}, {ID: 2, Name: "b", OwnerID: 5}}

	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req = withSession(req, &Session{UID: 0, Username: "api:查询机器人", Role: RoleAdmin})

	u := currentUser(req)
	if u == nil {
		t.Fatal("令牌会话应该被认出来，不能返回 nil")
	}
	if u.Role != RoleAdmin {
		t.Errorf("令牌会话按管理员处理，实际角色 %q", u.Role)
	}
	if got := len(visibleSites(req)); got != 2 {
		t.Errorf("令牌要能看到全部站点，实际只看到 %d 个", got)
	}

	// 普通 UID 对不上号的会话（比如伪造或删号残留）还是不能放行
	req2 := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req2 = withSession(req2, &Session{UID: 999, Username: "张三", Role: RoleAdmin})
	if currentUser(req2) != nil {
		t.Error("台账里没这个 UID，不该认成有效用户")
	}
}
func TestAPIAuthWithToken(t *testing.T) {
	readPlain, _ := seedToken(t, apiLevelRead, "")
	apiRateMu.Lock()
	apiRateTable = map[int]*apiRateWindow{}
	apiRateMu.Unlock()

	reached := false
	h := apiAuth(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		s := sessionOf(r)
		if s == nil || s.Username != "api:查询机器人" {
			t.Errorf("身份应该记成 api:令牌名，实际 %+v", s)
		}
		okJSON(w, nil, "ok")
	})

	// 只读令牌查列表：过
	req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	req.Header.Set("X-API-Token", readPlain)
	rec := httptest.NewRecorder()
	h(rec, req)
	if !reached || rec.Code != 200 {
		t.Fatalf("只读令牌查列表应该通过，状态码 %d，body %s", rec.Code, rec.Body.String())
	}

	// 只读令牌建站：403
	reached = false
	req = httptest.NewRequest(http.MethodPost, "/api/sites", nil)
	req.Header.Set("X-API-Token", readPlain)
	rec = httptest.NewRecorder()
	h(rec, req)
	if reached || rec.Code != http.StatusForbidden {
		t.Fatalf("只读令牌不该能建站，状态码 %d", rec.Code)
	}

	// 没令牌：401
	req = httptest.NewRequest(http.MethodGet, "/api/sites", nil)
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("没登录也没令牌应该 401，实际 %d", rec.Code)
	}
}

// 可写令牌也摸不到高危接口，也看不见账号列表。
func TestAPIAuthWriteTokenLimits(t *testing.T) {
	writePlain, _ := seedToken(t, apiLevelWrite, "")
	apiRateMu.Lock()
	apiRateTable = map[int]*apiRateWindow{}
	apiRateMu.Unlock()

	h := apiAuth(func(w http.ResponseWriter, r *http.Request) { okJSON(w, nil, "ok") })

	// 白名单内：放行
	req := httptest.NewRequest(http.MethodPost, "/api/ssl/apply", nil)
	req.Header.Set("Authorization", "Bearer "+writePlain)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != 200 {
		t.Fatalf("可写令牌调证书申请应该通，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 白名单外：403
	req = httptest.NewRequest(http.MethodDelete, "/api/sites/3", nil)
	req.Header.Set("Authorization", "Bearer "+writePlain)
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("删站这种高危操作必须挡住，实际 %d", rec.Code)
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if msg, _ := m["msg"].(string); !strings.Contains(msg, "面板") {
		t.Errorf("拒绝文案要说清得人去面板点，实际：%s", msg)
	}

	// 账号列表：连读都不给
	req = httptest.NewRequest(http.MethodGet, "/api/users", nil)
	req.Header.Set("Authorization", "Bearer "+writePlain)
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("账号列表不能给令牌看，实际 %d", rec.Code)
	}
}
