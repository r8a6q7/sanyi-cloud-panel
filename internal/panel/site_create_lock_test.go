package panel

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 建站这条以前整段占着全局写锁：写配置、nginx -t、reload，再等 400ms 确认真起来了，
// 测试机实测占锁 453ms（其中 nginx -t 只有 7ms、reload 19ms）。这 450ms 里一个字节
// 台账都不碰，却把全站页面卡在后面等。
//
// 这条测试的钉法：把 runRoot（所有要 root 的外部命令都走它）换成本地替身，
// 替身里当场试着拿全局写锁——拿得到才说明"外部命令是在锁外跑的"。
// 谁要是把建站挪回全局锁里，这里立刻红。
func TestSiteCreateDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/sites") {
		t.Fatal("建站应该由 handler 自己管锁（发布那 450ms 不能占着全局锁）")
	}

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldHook := runRootHook
	lockFree := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 这一下是"外面正好有人要拿锁"的替身：能拿到 = 建站没占着锁
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	w := httptest.NewRecorder()
	createSite(w, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
		map[string]any{"name": "lockfree", "port": 8091}, "")

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("建站没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("发布期间全局写锁被占着（外部命令是在锁里跑的），建站又会冻住全站")
	}
	// 站得真进台账、目录真建出来
	found := false
	for _, s := range db.Sites {
		if s.Name == "lockfree" {
			found = true
		}
	}
	if !found {
		t.Fatal("建完没记进台账")
	}
	if _, err := os.Stat(filepath.Join(web, "lockfree")); err != nil {
		t.Fatalf("网站目录没建出来：%v", err)
	}
	// 记操作日志（这一段是它在写锁里自己记的）
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "新增站点" && op.Detail == "lockfree" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("建站没记操作日志")
	}
}

// 建完站以后，同名再建一次必须被拒，而且不能多出一个站。
func TestSiteCreateRejectsDuplicateAfterBuild(t *testing.T) {
	testSite(t)

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	first := httptest.NewRecorder()
	createSite(first, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
		map[string]any{"name": "dup", "port": 8082}, "")
	if !strings.Contains(first.Body.String(), `"code":0`) {
		t.Fatalf("第一次建站没成功：%s", first.Body.String())
	}

	second := httptest.NewRecorder()
	createSite(second, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
		map[string]any{"name": "dup", "port": 8083}, "")
	if !strings.Contains(second.Body.String(), `"code":1`) {
		t.Fatalf("同名站居然建成了第二个：%s", second.Body.String())
	}
	n := 0
	for _, s := range db.Sites {
		if s.Name == "dup" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("台账里有 %d 个 dup，应当只有 1 个", n)
	}
}

// 记台账这一步必须在全局写锁里：db.next 和 append 都在改内存。
// 这条用"拿不到写锁时不许静默写台账"来钉——先占住锁，另开一个 goroutine 建站，
// 它必须停在拿锁那一步，等锁放开才继续。
func TestSiteCreateWaitsForLockToRecord(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	storeMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w := httptest.NewRecorder()
		createSite(w, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
			map[string]any{"name": "waitrec", "port": 8084}, "")
	}()

	// 锁还攥在手里，这时台账里不该出现这个站
	select {
	case <-done:
		storeMu.Unlock()
		t.Fatal("全局写锁还在别人手里，建站就把台账写了")
	case <-time.After(300 * time.Millisecond):
	}
	if len(db.Sites) != 0 {
		storeMu.Unlock()
		t.Fatalf("锁还没放，台账已经有 %d 个站", len(db.Sites))
	}
	storeMu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("锁放开后建站还是没完成")
	}
	if len(db.Sites) != 1 {
		t.Fatalf("锁放开后应当记进 1 个站，现在是 %d 个", len(db.Sites))
	}
}

// 删站以前也整段占着全局写锁：摘配置 + nginx -t + reload + 等 400ms 验真，
// 测试机实测占锁 435ms。站一删，全站页面跟着等。
// 现在摘配置在锁外，锁里只剩"目录挪回收站 + 删台账 + 吊销令牌"。
func TestSiteDeleteDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("DELETE", "/api/sites/9") {
		t.Fatal("删站应该由 handler 自己管锁（摘配置那 400ms 不能占着全局锁）")
	}

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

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

	siteDir := filepath.Join(web, "gone")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 9, Name: "gone", RootPath: siteDir, Port: 8089, Status: 1}}

	req := withAdmin(httptest.NewRequest("DELETE", "/api/sites/9", nil))
	req.SetPathValue("id", "9")
	w := httptest.NewRecorder()
	apiSitesDelete(w, req)

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("删站没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("删站期间全局写锁被占着（外部命令是在锁里跑的），删一个站又会冻住全站")
	}
	if len(db.Sites) != 0 {
		t.Fatalf("台账里还留着 %d 个站", len(db.Sites))
	}
	if _, err := os.Stat(siteDir); !os.IsNotExist(err) {
		t.Fatal("网站目录没挪走")
	}
	// 回收站里得能找回来，且带着站点设置（不然还原只有一个空目录）
	found := false
	for _, it := range db.Trash {
		if it.OriginalPath == siteDir {
			found = true
		}
	}
	if !found {
		t.Fatal("回收站里没这条记录，用户永远还原不回来")
	}
}

// 删不存在的站：如实说，不写台账、不记删除日志。
func TestSiteDeleteMissingSite(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	req := withAdmin(httptest.NewRequest("DELETE", "/api/sites/404", nil))
	req.SetPathValue("id", "404")
	w := httptest.NewRecorder()
	apiSitesDelete(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `"code":1`) || !strings.Contains(body, "站点不存在") {
		t.Fatalf("删不存在的站回话不对：%s", body)
	}
	for _, op := range db.Ops {
		if op.Action == "删除站点" {
			t.Fatalf("没删成却记了一条删除日志：%+v", op)
		}
	}
}
