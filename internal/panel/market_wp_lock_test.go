package panel

// 第七刀：把最后两条建站路从全局写锁里挪出来——
// 「常用软件」页的一键 WordPress，和「新机向导」一条龙里的建站。
// 两条原本都走 provisionSite：建目录、写配置、nginx -t、reload、等 400ms 验真，
// 全在全局写锁里跑，一次点击就是全站页面等半秒。
//
// 这里钉四件事：
// 1) 这两条路的发布段是在锁外跑的（锁外能拿到全局写锁）；
// 2) 一键 WordPress 建完要真进台账、真记操作日志；
// 3) 重名、域名被占要拦住，不能建出第二个同名站；
// 4) 一条龙的「地址归一」发配置也在锁外，且这半秒台账被改过就不落账。

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 一键 WordPress：发布期间全局写锁必须是空的。
func TestMarketWordpressDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/market/wordpress") {
		t.Fatal("一键 WordPress 应该由 handler 自己管锁（发布那半秒不能占着全局锁）")
	}

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	// 后台装 WordPress 换成空跑：测试里不能真去建库、apt、下包
	oldStart := wpDeployStart
	started := false
	wpDeployStart = func(id int, name, domain, user string) { started = true }
	t.Cleanup(func() { wpDeployStart = oldStart })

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

	req := withAdmin(httptest.NewRequest("POST", "/api/market/wordpress",
		strings.NewReader(`{"name":"wpsite"}`)))
	w := httptest.NewRecorder()
	apiMarketWordpress(w, req)

	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) {
		t.Fatalf("一键 WordPress 没建起来：%s", body)
	}
	if !lockFree {
		t.Fatal("发布期间全局写锁被占着（外部命令是在锁里跑的），点一次又会冻住全站")
	}
	if !started {
		t.Fatal("站建好了却没起装 WordPress 的任务")
	}
	found := false
	for _, s := range db.Sites {
		if s.Name == "wpsite" {
			found = true
			if s.Remark != "WordPress" {
				t.Fatalf("台账备注应当是 WordPress，实际是 %q", s.Remark)
			}
			if s.Port <= 0 {
				t.Fatalf("台账端口没写：%d", s.Port)
			}
		}
	}
	if !found {
		t.Fatal("建完没记进台账")
	}
	if _, err := os.Stat(filepath.Join(web, "wpsite")); err != nil {
		t.Fatalf("网站目录没建出来：%v", err)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "新增站点" && op.Detail == "wpsite" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("一键 WordPress 没记操作日志")
	}
}

// 同名再点一次必须被拒，台账里不能出现两个同名站。
func TestMarketWordpressRejectsDuplicate(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldStart := wpDeployStart
	wpDeployStart = func(id int, name, domain, user string) {}
	t.Cleanup(func() { wpDeployStart = oldStart })
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	for i := 0; i < 2; i++ {
		req := withAdmin(httptest.NewRequest("POST", "/api/market/wordpress",
			strings.NewReader(`{"name":"wpsame"}`)))
		w := httptest.NewRecorder()
		apiMarketWordpress(w, req)
		if i == 0 && !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("第一次没建成：%s", w.Body.String())
		}
		if i == 1 && !strings.Contains(w.Body.String(), `"code":1`) {
			t.Fatalf("同名竟然建成了第二个：%s", w.Body.String())
		}
	}
	n := 0
	for _, s := range db.Sites {
		if s.Name == "wpsame" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("台账里有 %d 个 wpsame，应当只有 1 个", n)
	}
}

// 域名已经绑在别的站上：不许再建，否则两个站抢同一个 server_name。
func TestMarketWordpressRejectsTakenDomain(t *testing.T) {
	testSite(t)
	db.Sites = []Site{{ID: 1, Name: "old", Domain: "taken.example.com", Port: 8081, Status: 1}}

	req := withAdmin(httptest.NewRequest("POST", "/api/market/wordpress",
		strings.NewReader(`{"name":"wptake","domain":"taken.example.com"}`)))
	w := httptest.NewRecorder()
	apiMarketWordpress(w, req)
	if !strings.Contains(w.Body.String(), `"code":1`) {
		t.Fatalf("域名被占居然还建成了：%s", w.Body.String())
	}
	if len(db.Sites) != 1 {
		t.Fatalf("台账里多出了站：%d 个", len(db.Sites))
	}
}

// 一条龙的建站这一步：发布期间全局写锁必须是空的。
func TestOnboardBuildSiteDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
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

	d := siteDraft{
		name: "ob1", domain: "ob1.example.com",
		root: filepath.Join(web, "ob1"), port: 80,
	}
	id, why := onboardBuildSite(d, "admin")
	if why != "" {
		t.Fatalf("一条龙建站没成功：%s", why)
	}
	if id <= 0 {
		t.Fatalf("返回的站点 id 不对：%d", id)
	}
	if !lockFree {
		t.Fatal("发布期间全局写锁被占着，一条龙建站又会冻住全站")
	}
	if len(db.Sites) != 1 || db.Sites[0].Name != "ob1" || db.Sites[0].Domain != "ob1.example.com" {
		t.Fatalf("台账没记对：%+v", db.Sites)
	}
	if _, err := os.Stat(filepath.Join(web, "ob1")); err != nil {
		t.Fatalf("网站目录没建出来：%v", err)
	}
	// 同名再来一次：拦住，不能再建一个
	if _, why := onboardBuildSite(d, "admin"); why == "" {
		t.Fatal("同名站居然又建了一次")
	}
	if len(db.Sites) != 1 {
		t.Fatalf("台账里有 %d 个站，应当只有 1 个", len(db.Sites))
	}
}

// 一条龙的「地址归一」：发布在锁外，锁里只记两个开关。
func TestOnboardApplyRedirectDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	// 演示模式会跳过发布（连 nginx 都不碰），这里要的是真发布路径
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })
	siteDir := filepath.Join(web, "rn")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 7, Name: "rn", Domain: "rn.example.com", RootPath: siteDir, Port: 80, Status: 1}}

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

	if err := onboardApplyRedirect(7, 2, "admin"); err != nil {
		t.Fatalf("地址归一没成功：%v", err)
	}
	if !lockFree {
		t.Fatal("发配置期间全局写锁被占着，一条龙这一步又会冻住全站")
	}
	if db.Sites[0].ForceHTTPS != 1 || db.Sites[0].PreferWWW != 2 {
		t.Fatalf("台账开关没落：%+v", db.Sites[0])
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "开强制https与地址归一" && op.Detail == "rn" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("改了跳转却没记操作日志")
	}
}

// 发配置这半秒里台账被别处改过：不许硬写，如实说没落账，并按台账现状重发一次配置。
func TestOnboardApplyRedirectKeepsLedgerWhenChanged(t *testing.T) {
	web := testSite(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })
	siteDir := filepath.Join(web, "rc")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 8, Name: "rc", Domain: "rc.example.com", RootPath: siteDir, Port: 80, Status: 1}}

	oldHook := runRootHook
	touched := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 替身里模拟"另一个请求正好改了同一个站"
		if !touched && bin == "cp" {
			touched = true
			storeMu.Lock()
			db.Sites[0].Remark = "别处改过"
			storeMu.Unlock()
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	err := onboardApplyRedirect(8, 1, "admin")
	if err == nil {
		t.Fatal("台账在这半秒被改过，居然还说成功了")
	}
	if !strings.Contains(err.Error(), "别处被改过") {
		t.Fatalf("失败原因说得不清楚：%v", err)
	}
	if db.Sites[0].ForceHTTPS != 0 || db.Sites[0].PreferWWW != 0 {
		t.Fatalf("台账被硬改了：%+v", db.Sites[0])
	}
	if db.Sites[0].Remark != "别处改过" {
		t.Fatalf("别处改的字段被覆盖了：%+v", db.Sites[0])
	}
	for _, op := range db.Ops {
		if op.Action == "开强制https与地址归一" {
			t.Fatal("没落账却记了一条改跳转的日志")
		}
	}
}
