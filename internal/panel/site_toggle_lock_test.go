package panel

// 第八刀：站点启停也移出全局写锁。
// 启用要重发配置 + nginx -t + reload + 等 400ms 验真，停用要摘配置 + 同样的 reload 验真，
// 以前整段占着全局写锁——停一个站，全站页面跟着等半秒。
// 拆法和建站删站一样：读锁抄一份 → 锁外动 nginx → 写锁复核没人动过再改状态位。

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func toggleReq(id string, role string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/sites/"+id+"/toggle", nil)
	req.SetPathValue("id", id)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req = withAdminSession(req)
	w := httptest.NewRecorder()
	apiSitesToggle(w, req)
	return w
}

// 停用：摘配置期间全局写锁必须是空的，状态位要真落到台账里。
func TestSiteToggleDisableDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/sites/9/toggle") {
		t.Fatal("站点启停应该由 handler 自己管锁（摘配置那半秒不能占着全局锁）")
	}
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	dir := filepath.Join(web, "togg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 9, Name: "togg", RootPath: dir, Port: 8089, Status: 1}}

	oldHook := runRootHook
	lockFree := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	w := toggleReq("9", "admin")
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("停用没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("摘配置期间全局写锁被占着，停一个站又会冻住全站")
	}
	if db.Sites[0].Status != 0 {
		t.Fatalf("台账状态没改成停用：%d", db.Sites[0].Status)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "启停站点" && strings.Contains(op.Detail, "停用") {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("改状态却没记操作日志")
	}
}

// 启用：发布期间锁必须是空的，状态位回到 1。
func TestSiteToggleEnableDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	dir := filepath.Join(web, "toge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 10, Name: "toge", RootPath: dir, Port: 8090, Status: 0}}

	oldHook := runRootHook
	lockFree := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	w := toggleReq("10", "admin")
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("启用没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("发布期间全局写锁被占着，启用一个站又会冻住全站")
	}
	if db.Sites[0].Status != 1 {
		t.Fatalf("台账状态没改成启用：%d", db.Sites[0].Status)
	}
}

// 动 nginx 这半秒里站被别处改过：不硬改状态，如实说，并按台账现状重发配置。
func TestSiteToggleKeepsLedgerWhenChanged(t *testing.T) {
	web := testSite(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	dir := filepath.Join(web, "togc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 11, Name: "togc", RootPath: dir, Port: 8091, Status: 1}}

	oldHook := runRootHook
	moved := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 替身里模拟"另一个请求正好在摘配置这半秒里改了同一个站"。
		// 用 TryLock：末尾复位兜底页那段是本协程自己拿着读锁，不能再抢写锁。
		if !moved && storeMu.TryLock() {
			db.Sites[0].Remark = "别处改过"
			moved = true
			storeMu.Unlock()
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	w := toggleReq("11", "admin")
	if !strings.Contains(w.Body.String(), `"code":1110`) {
		t.Fatalf("台账在这半秒被改过，应当回 1110，实际：%s", w.Body.String())
	}
	if db.Sites[0].Status != 1 {
		t.Fatalf("台账被硬改了：状态 %d", db.Sites[0].Status)
	}
	if db.Sites[0].Remark != "别处改过" {
		t.Fatalf("别处改的字段被覆盖了：%+v", db.Sites[0])
	}
	for _, op := range db.Ops {
		if op.Action == "启停站点" {
			t.Fatal("没改成就记了一条启停日志")
		}
	}
}

// 不存在的站：如实说，不写台账。
func TestSiteToggleMissingSite(t *testing.T) {
	testSite(t)
	w := toggleReq("404", "admin")
	if !strings.Contains(w.Body.String(), "站点不存在") {
		t.Fatalf("停用不存在的站回话不对：%s", w.Body.String())
	}
}
