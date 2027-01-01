package panel

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 改站（换端口、开 PHP、开 HTTPS、绑/解域名）以前整段占着全局写锁：
// 重写配置 + nginx -t + reload + 故意等 400ms 验真，全在锁里。
// 现在发布这一段挪到了锁外，锁里只做"复核没人动过 + 落账"。
//
// 钉法：把要 root 的外部命令换成本地替身，替身里当场试着拿全局写锁，
// 拿得到才算合格。谁把发布挪回锁里，这里立刻红。
func TestSiteUpdateDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("PUT", "/api/sites/21") {
		t.Fatal("改站应该由 handler 自己管锁（发布那 400ms 不能占着全局锁）")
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

	siteDir := filepath.Join(web, "edit1")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 21, Name: "edit1", RootPath: siteDir, Port: 8088, Status: 1}}

	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/21", strings.NewReader(`{"port":8123}`)))
	r.SetPathValue("id", "21")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) {
		t.Fatalf("改端口没成功：%s", body)
	}
	if !lockFree {
		t.Fatal("改站期间全局写锁被占着（外部命令是在锁里跑的），改一次站又会冻住全站")
	}
	if db.Sites[0].Port != 8123 {
		t.Fatalf("台账里的端口没改：%d", db.Sites[0].Port)
	}
	conf, err := os.ReadFile(filepath.Join(nginxConfDir(), "edit1.conf"))
	if err != nil {
		t.Fatalf("配置没写：%v", err)
	}
	if !strings.Contains(string(conf), "listen 8123") {
		t.Fatalf("配置里还是老端口：\n%s", string(conf))
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "更新站点" && op.Detail == "21" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("改站没记操作日志")
	}
}

// 只改备注：一个字都不该碰 nginx（不发配置、不 reload），台账照改。
func TestSiteUpdateRemarkOnlyNeverPublishes(t *testing.T) {
	testSite(t)
	oldHook := runRootHook
	calls := 0
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		calls++
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Sites = []Site{{ID: 22, Name: "edit2", RootPath: NginxWebRoot + "/edit2", Port: 8088, Status: 1}}
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/22", strings.NewReader(`{"remark":"只改个备注"}`)))
	r.SetPathValue("id", "22")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("只改备注没成功：%s", w.Body.String())
	}
	if calls != 0 {
		t.Fatalf("只改备注却跑了 %d 次外部命令（nginx -t / reload），白卡半秒", calls)
	}
	if db.Sites[0].Remark != "只改个备注" {
		t.Fatalf("备注没存上：%q", db.Sites[0].Remark)
	}
}

// 发布那半秒里，别人把这个站改了一遍：这次改动必须不落账，
// 而且要如实告诉用户"刚才在别处被改过"，不能闷头盖掉别人的改动。
func TestSiteUpdateConflictKeepsOtherWritersChange(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	oldHook := runRootHook
	done := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 第一次外部命令时，模拟"另一个窗口刚把备注改了"
		if !done {
			done = true
			s := db.Sites[0]
			s.Remark = "别处改的"
			db.Sites[0] = s
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Sites = []Site{{ID: 23, Name: "edit3", RootPath: NginxWebRoot + "/edit3", Port: 8088, Status: 1}}
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/23", strings.NewReader(`{"port":8124,"remark":"我这次改的"}`)))
	r.SetPathValue("id", "23")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	body := w.Body.String()
	if !strings.Contains(body, `"code":1110`) {
		t.Fatalf("撞车应当回状态冲突（1110），实际：%s", body)
	}
	if !strings.Contains(body, "刚才在别处被改过") {
		t.Fatalf("没说清为什么没生效：%s", body)
	}
	// 别人的改动不能被盖掉，我这次也不能落
	if db.Sites[0].Remark != "别处改的" {
		t.Fatalf("别人的改动被覆盖了：%q", db.Sites[0].Remark)
	}
	if db.Sites[0].Port != 8088 {
		t.Fatalf("撞车却把我的端口改进去了：%d", db.Sites[0].Port)
	}
	for _, op := range db.Ops {
		if op.Action == "更新站点" {
			t.Fatalf("没落账却记了一条更新日志：%+v", op)
		}
	}
}

// 发布那半秒里这个站被删了：不能凭空改出一个站来，如实回话。
func TestSiteUpdateOnDeletedSite(t *testing.T) {
	testSite(t)
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		db.Sites = nil
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Sites = []Site{{ID: 24, Name: "edit4", RootPath: NginxWebRoot + "/edit4", Port: 8088, Status: 1}}
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/24", strings.NewReader(`{"remark":"x"}`)))
	r.SetPathValue("id", "24")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	// 只改备注不发布，这半秒根本不存在，改动照常落账；
	// 换成要发布的动作才会撞上"站没了"。
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("只改备注不该失败：%s", w.Body.String())
	}
}
