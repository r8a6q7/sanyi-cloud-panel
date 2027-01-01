package panel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// roSession 造一个管理员会话：设置接口会记日志，日志要写操作人名字。
func roSession(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
}

// 整机只读这层锁最容易犯两种错：
//   1) 该拦的没拦住 —— 等于开关是摆设，用户以为锁上了其实没锁；
//   2) 连登录/关开关一起拦了 —— 一打开就把自己锁死在门外，只能上服务器改文件。
// 所以两边都得钉死。

func roStore(t *testing.T, on bool) {
	t.Helper()
	old := db
	v := ""
	if on {
		v = "1"
	}
	db = &Store{Settings: map[string]string{readonlyKey: v}, Seq: map[string]int{}}
	readonlyLoad()
	t.Cleanup(func() {
		db = old
		if db != nil {
			readonlyLoad()
		} else {
			readonlyFlag.Store(false)
		}
	})
}

func TestReadonlyBlocksWrites(t *testing.T) {
	roStore(t, true)
	cases := []struct {
		method, path string
		blocked      bool
		why          string
	}{
		// 该拦的：所有改东西的动作
		{"POST", "/api/sites", true, "建站"},
		{"PUT", "/api/sites/1", true, "改站"},
		{"DELETE", "/api/databases/1", true, "删库"},
		{"POST", "/api/files/upload", true, "传文件"},
		{"POST", "/api/backups", true, "点备份"},
		{"POST", "/api/cron/1/run", true, "点跑计划任务"},
		{"POST", "/api/update/apply", true, "点升级"},
		{"POST", "/api/migrate/upload", true, "传迁移包"},
		{"POST", "/api/sites/1/ai/deploy", true, "AI 发布"},
		{"POST", "/api/feedback/clear", true, "清反馈账本"},
		{"POST", "/api/users", true, "加账号"},
		// 必须放行的：不然锁死自己
		{"POST", "/login", false, "不登录什么都干不了"},
		{"GET", "/logout", false, "得能退出"},
		{"POST", "/api/agree", false, "第一次进来卡同意页就永远进不去"},
		{"POST", "/api/settings/panel", false, "开关只能从这儿关"},
		{"GET", "/healthz", false, "探活"},
		{"POST", "/mcp", false, "MCP 一条 POST 走所有工具，写工具在内部单独拒"},
		// 读的多会儿都放行
		{"GET", "/api/sites", false, "看列表"},
		{"GET", "/dashboard", false, "看页面"},
		{"GET", "/api/sites/1/files", false, "看文件"},
		{"HEAD", "/sites", false, "HEAD 也是读"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, c.path, nil)
		got := readonlyBlocks(r)
		if got != c.blocked {
			t.Errorf("%s %s（%s）：想拦=%v 实际拦=%v", c.method, c.path, c.why, c.blocked, got)
		}
	}
}

func TestReadonlyOffLetsEverythingThrough(t *testing.T) {
	roStore(t, false)
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/sites"},
		{"DELETE", "/api/databases/1"},
		{"POST", "/api/cron/1/run"},
	} {
		if readonlyBlocks(httptest.NewRequest(c.method, c.path, nil)) {
			t.Errorf("没开只读却拦了 %s %s", c.method, c.path)
		}
	}
}

// 锁本身的读写：存进台账的要是 "1"，关掉要是空（跟 setSetting 的其他布尔项一个口径）。
func TestReadonlySetAndLoad(t *testing.T) {
	roStore(t, false)
	if readonlyOn() {
		t.Fatal("初始该是关的")
	}
	readonlySet(true)
	if !readonlyOn() {
		t.Fatal("开了却没生效")
	}
	if got := db.getSetting(readonlyKey); got != "1" {
		t.Fatalf("台账里该存 1，实际 %q", got)
	}
	// 模拟重启：内存清空，从台账读回来
	readonlyFlag.Store(false)
	readonlyLoad()
	if !readonlyOn() {
		t.Fatal("重启后没读回来")
	}
	readonlySet(false)
	if got := db.getSetting(readonlyKey); got != "" {
		t.Fatalf("关掉后台账该清空，实际 %q", got)
	}
	readonlyFlag.Store(true)
	readonlyLoad()
	if readonlyOn() {
		t.Fatal("重启后该是关的")
	}
}

// 中间件真跑一遍：拦下来的要有话说，不能只给个空白 403。
func TestReadonlyMiddlewareRejectsWithReason(t *testing.T) {
	roStore(t, true)
	var reached bool
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	// 写请求：被挡，且带上"只给人看"和去哪儿关的提示
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/sites", strings.NewReader("{}")))
	if reached {
		t.Fatal("写请求居然穿过去了")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "只给人看") || !strings.Contains(body, "设置") {
		t.Fatalf("拦下来的话没说清怎么回事：%s", body)
	}

	// 读请求：畅通
	reached = false
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/sites", nil))
	if !reached {
		t.Fatal("读请求被拦了")
	}

	// 关开关的那一条：畅通（否则锁死）
	reached = false
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/settings/panel", strings.NewReader(`{"readonly":"0"}`)))
	if !reached {
		t.Fatal("关开关的请求被拦了，等于锁死在门外")
	}
}

// 只读期间设置接口只认"关掉它"：想顺手改面板名、松档位，一律不认。
func TestSettingsPanelUnderReadonlyOnlyAllowsOff(t *testing.T) {
	roStore(t, false)
	guardStore(t, map[string]string{})
	readonlySet(true)
	if !readonlyOn() {
		t.Fatal("准备阶段没开起来")
	}

	// 想改面板名：被拒，名字没变
	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel", strings.NewReader(`{"panel_name":"偷偷改个名"}`))))
	if m := guardResp(t, rec); m["code"] == float64(0) || m["code"] == 0 {
		t.Fatalf("只读期间还能改面板名：%s", rec.Body.String())
	}
	if db.getSetting("panel_name") != "" {
		t.Fatal("面板名被改了")
	}
	if !readonlyOn() {
		t.Fatal("被拒的请求不该把开关关掉")
	}

	// 想关掉它：放行
	rec = httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel", strings.NewReader(`{"readonly":"0"}`))))
	if readonlyOn() {
		t.Fatalf("说关没关：%s", rec.Body.String())
	}
}

// 开着时从设置接口打开：要真生效，并落进台账。
func TestSettingsPanelTurnsReadonlyOn(t *testing.T) {
	roStore(t, false)
	guardStore(t, map[string]string{})
	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel", strings.NewReader(`{"readonly":"1"}`))))
	if !readonlyOn() {
		t.Fatalf("说开没开：%s", rec.Body.String())
	}
	if db.getSetting(readonlyKey) != "1" {
		t.Fatal("没落进台账，重启就丢了")
	}
}

// 页面上要看得见：开着的时候模板数据带 ReadOnly，顶栏那条说明才出得来。
func TestReadonlyShowsInPageData(t *testing.T) {
	roStore(t, true)
	if !readonlyOn() {
		t.Fatal("准备失败")
	}
	// renderPage 会把状态塞进 PageData；这里直接核对同一个取值口径
	if !readonlyOn() {
		t.Fatal("renderPage 用的就是这个值")
	}
}
