package panel

// 每个"自己管锁"的路径，都必须真的被 storeGuard 放过去。
//
// 2026-12-20 在测试机上冻了一次面板：给 Docker 三个接口只加进了 pathSelfLocked
// （只打标记、不豁免），storeGuard 里仍照常拿了全局写锁。handler 随后去
// sysGuardGate 里补读锁——同一个 goroutine 拿着写锁要读锁，当场自锁，
// 整个面板连 /api/sites 都不回，只能重启。
//
// 这条测试就是把那条路走一遍：真 storeGuard → 探"外面有没有拿着锁"。
// 只要哪天两处判断不同步，这里立刻红。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// 一张清单：所有"handler 自己管锁"的路径（method + 实际路径）。
// 新加豁免的接口要往这里补一行——它同时钉住 storeGuard 和 pathSelfLocked 不脱节。
var selfLockedPaths = []struct {
	method string
	path   string
}{
	{"POST", "/login"},
	{"POST", "/api/cron/1/run"},
	{"POST", "/api/update/apply"},
	{"GET", "/api/sites/1/upstream"},
	{"POST", "/api/alerts/scan"},
	{"POST", "/api/sites/orphans/disable"},
	{"POST", "/api/ai/chat"},
	{"POST", "/api/migrate/scan"},
	{"POST", "/api/migrate/upload"},
	{"GET", "/api/update/check"},
	{"POST", "/api/sites/paste"},
	{"POST", "/api/sites/1/ai/checks"},
	{"POST", "/api/sites/1/ai/publish"},
	{"POST", "/mcp"},
	{"POST", "/api/files/upload"},
	{"POST", "/api/files/unzip"},
	{"POST", "/api/settings/password"},
	{"POST", "/api/sites"},
	{"DELETE", "/api/sites/1"},
	{"PUT", "/api/sites/1"},
	{"POST", "/api/market/wordpress"},
	{"POST", "/api/sites/1/toggle"},
	{"POST", "/api/sites/1/repair-dir"},
	{"POST", "/api/trash/empty"},
	{"POST", "/api/trash/orphans/purge"},
	{"POST", "/api/trash/1/purge"},
	{"DELETE", "/api/db-trash/1"},
	{"DELETE", "/api/databases/1"},
	{"GET", "/api/sites/orphans/dirs"},
	{"POST", "/api/sites/orphans/dirs/purge"},
	{"GET", "/api/apps/orphans"},
	{"POST", "/api/apps/orphans/purge"},
	{"GET", "/api/sites/orphans/isolation"},
	{"POST", "/api/sites/orphans/isolation/purge"},
	{"GET", "/api/cron/orphans"},
	{"POST", "/api/cron/orphans/purge"},
	{"POST", "/api/sites/isolate-all"},
	{"POST", "/api/sites/shared-identity"},
	{"POST", "/api/php/extensions"},
	{"POST", "/api/php/settings"},
	{"POST", "/api/docker/install"},
	{"POST", "/api/docker/daemon"},
	{"POST", "/api/docker/abc123/start"},
	{"GET", "/api/docker"},
}

// 清单本身得对得上 pathSelfLocked：写错一行等于测试白跑。
func TestSelfLockedPathListMatchesCode(t *testing.T) {
	for _, c := range selfLockedPaths {
		if !pathSelfLocked(c.method, c.path) {
			t.Fatalf("%s %s 应该算自管锁，pathSelfLocked 却说不是", c.method, c.path)
		}
	}
}

// 走真 storeGuard：外面不许拿着锁，handler 里再加读锁也不能卡住。
func TestSelfLockedPathsAreNotLockedByGuard(t *testing.T) {
	testSite(t)

	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 外面要真拿着锁，这里 TryLock 就拿不到——那就是"写锁套读锁"的前奏
		if !storeMu.TryLock() {
			t.Errorf("%s %s：storeGuard 还拿着全局锁，handler 里再拿读锁就是自锁", r.Method, r.URL.Path)
			return
		}
		storeMu.Unlock()

		// sysGuardGate 对自管锁请求会自己补读锁，这一步以前就是把面板冻死的地方
		done := make(chan string, 1)
		go func() {
			done <- sysGuardModeFor(r)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Errorf("%s %s：读那把锁卡住了（自锁）", r.Method, r.URL.Path)
		}
		okJSON(w, nil, "ok")
	}))

	for _, c := range selfLockedPaths {
		req := testReq(c.method, c.path, "{}")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		func() {
			defer func() { _ = recover() }()
			h.ServeHTTP(w, req)
		}()
	}
}

// 反面：普通写接口必须照旧被 storeGuard 拿写锁罩住（别把豁免放得太宽）。
func TestNormalWritePathStillLocked(t *testing.T) {
	testSite(t)
	got := make(chan bool, 1)
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 外面已经拿了写锁，TryLock 必然拿不到
		if storeMu.TryLock() {
			storeMu.Unlock()
			got <- false
			return
		}
		got <- true
		okJSON(w, nil, "ok")
	}))
	h.ServeHTTP(httptest.NewRecorder(), testReq("POST", "/api/firewall/apply", "{}"))
	select {
	case locked := <-got:
		if !locked {
			t.Fatal("普通写接口外面没拿锁：全局锁等于被拆了")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("普通写接口卡住了")
	}
}

// 反面教材钉死：不自管锁的 handler 里，一个 storeMu.Lock() 都不许有。
//
// 2026-12-22 实际发生：给 GET /api/php/settings 加了一句 storeMu.Lock() 去复制
// 站点表。这条 GET 不在 pathSelfLocked 里，storeGuard 早就替它拿着读锁了——
// 读锁没放就伸手要写锁，是自锁。表现不是报错，是整站 503「面板正忙」，
// /login 也一起进不来，日志里全是"等全局读锁超时 15 秒"。
//
// 所以这里直接看源码：这条 handler 里出现 storeMu.Lock 就算红。
func TestNonSelfLockedHandlerDoesNotTakeWriteLock(t *testing.T) {
	raw, err := os.ReadFile("php_settings.go")
	if err != nil {
		t.Fatalf("读不到 php_settings.go：%v", err)
	}
	src := string(raw)
	start := strings.Index(src, "func apiPHPSettings(w http.ResponseWriter")
	if start < 0 {
		t.Fatal("找不到 apiPHPSettings")
	}
	rest := src[start+1:]
	if end := strings.Index(rest, "\nfunc "); end >= 0 {
		rest = rest[:end]
	}
	// 只认调用形态，注释里提到它不算
	for i, line := range strings.Split(rest, "\n") {
		code := line
		if p := strings.Index(code, "//"); p >= 0 {
			code = code[:p]
		}
		if strings.Contains(code, "storeMu.Lock()") {
			t.Fatalf("apiPHPSettings 第 %d 行又去拿写锁了：这条 GET 外面已被 storeGuard 用读锁罩住，"+
				"再要写锁就是自锁，整站会卡成 503", i+1)
		}
	}
}
