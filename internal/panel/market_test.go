package panel

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===== 原 market_wp_lock_test.go =====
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
	id, why, _ := onboardBuildSite(d, "admin")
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
	if _, why, _ := onboardBuildSite(d, "admin"); why == "" {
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

// ===== 原 market_job_test.go =====
func installReq(key string) *httptest.ResponseRecorder {
	body := `{"key":"` + key + `"}`
	req := httptest.NewRequest("POST", "/api/market/install", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req = withAdminSession(req)
	w := httptest.NewRecorder()
	apiMarketInstall(w, req)
	return w
}

// 用一个不装任何东西的假组件来测：真组件会去 apt。
func withFakeComp(t *testing.T, key string) {
	t.Helper()
	marketComps = append(marketComps, marketComp{
		Key: key, Name: "假组件", Bin: "definitely-not-a-real-bin-xyz",
		AptPkgs: []string{"x"}, AptSvc: "x",
	})
	t.Cleanup(func() {
		for i := range marketComps {
			if marketComps[i].Key == key {
				marketComps = append(marketComps[:i], marketComps[i+1:]...)
				break
			}
		}
	})
}

// clearMarketJob 只清字段，不整体赋值——marketJobState 里带着自己的锁，
// 整体赋值会把正被占着的锁换成一把新的，后面 Unlock 直接 panic。
func clearMarketJob() {
	marketJob.mu.Lock()
	marketJob.running = false
	marketJob.key = ""
	marketJob.name = ""
	marketJob.stage = ""
	marketJob.fail = ""
	marketJob.ok = false
	marketJob.started = ""
	marketJob.finishedAt = ""
	marketJob.mu.Unlock()
}

// waitJobIdle 等后台任务收尾，别让它在测试清理之后还去动台账。
func waitJobIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if marketJob.runningKey() == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("后台任务一直没收尾")
}

func resetMarketJob(t *testing.T) {
	t.Helper()
	clearMarketJob()
	t.Cleanup(clearMarketJob)
}

// 安装跑在后台：apt 那几分钟里全局写锁必须是空的，页面不能被冻住。
func TestMarketInstallRunsOffGlobalLock(t *testing.T) {
	testSite(t)
	withFakeComp(t, "fake1")
	resetMarketJob(t)

	oldRun := marketInstallRun
	lockFree := false
	var sawStage func(string)
	done := make(chan struct{})
	marketInstallRun = func(key string, stage func(string)) error {
		defer close(done)
		sawStage = stage
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		if stage != nil {
			stage("正在装系统包（这一步最慢）")
		}
		return nil
	}
	t.Cleanup(func() { marketInstallRun = oldRun })

	start := time.Now()
	w := installReq("fake1")
	spent := time.Since(start)
	var resp struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回话不是 JSON：%s", w.Body.String())
	}
	if resp.Code != 0 || resp.Data["started"] != true {
		t.Fatalf("点安装应当立刻回「开始装了」：%s", w.Body.String())
	}
	if spent > 300*time.Millisecond {
		t.Fatalf("接口不该等安装，实际等了 %v", spent)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	if !lockFree {
		t.Fatal("装的活跑的时候占着全局写锁，全站又会冻住")
	}
	if sawStage == nil {
		t.Fatal("没把进度回调传下去，页面看不到装到哪一步")
	}

	// 装完：状态是成功，台账里有一条
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		marketJob.mu.Lock()
		running, ok, fail := marketJob.running, marketJob.ok, marketJob.fail
		marketJob.mu.Unlock()
		if !running {
			if !ok || fail != "" {
				t.Fatalf("该报成功，实际 ok=%v fail=%q", ok, fail)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "应用商店安装" && strings.Contains(op.Detail, "fake1") {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("装完了却没记操作日志")
	}
}

// 装失败：页面必须拿到失败原因，不能只留一句"稍等"。
func TestMarketInstallFailureShowsReason(t *testing.T) {
	testSite(t)
	withFakeComp(t, "fake2")
	resetMarketJob(t)

	oldRun := marketInstallRun
	marketInstallRun = func(key string, stage func(string)) error {
		return fmt.Errorf("装 假组件 失败：没网")
	}
	t.Cleanup(func() { marketInstallRun = oldRun })

	if w := installReq("fake2"); !strings.Contains(w.Body.String(), `"started":true`) {
		t.Fatalf("点安装没回成功：%s", w.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		marketJob.mu.Lock()
		running, fail := marketJob.running, marketJob.fail
		marketJob.mu.Unlock()
		if !running && fail != "" {
			if !strings.Contains(fail, "没网") {
				t.Fatalf("失败原因没带出来：%q", fail)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("失败状态一直没落下来，页面会永远转圈")
}

// 已经在装一个了，别让人连点两个（apt 会互相锁死）。
func TestMarketInstallRejectsSecondOne(t *testing.T) {
	testSite(t)
	withFakeComp(t, "fake3a")
	withFakeComp(t, "fake3b")
	resetMarketJob(t)

	oldRun := marketInstallRun
	release := make(chan struct{})
	var once sync.Once
	marketInstallRun = func(key string, stage func(string)) error {
		once.Do(func() {})
		<-release
		return nil
	}
	t.Cleanup(func() { marketInstallRun = oldRun })

	if w := installReq("fake3a"); !strings.Contains(w.Body.String(), `"started":true`) {
		t.Fatalf("第一个该开跑：%s", w.Body.String())
	}
	// 等它真进到后台
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && marketJob.runningKey() == "" {
		time.Sleep(10 * time.Millisecond)
	}
	w := installReq("fake3b")
	if !strings.Contains(w.Body.String(), "正在装另一个组件") {
		t.Fatalf("第二个该被拦住并说清在装谁，实际：%s", w.Body.String())
	}
	close(release)
	waitJobIdle(t)
}

// 轮询接口要把进度原样交出来。
func TestMarketJobSnapshot(t *testing.T) {
	testSite(t)
	resetMarketJob(t)
	marketJob.begin("php", "PHP")
	marketJob.setStage("正在装系统包")
	req := httptest.NewRequest("GET", "/api/market/job", nil)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	w := httptest.NewRecorder()
	apiMarketJob(w, withAdminSession(req))
	body := w.Body.String()
	for _, want := range []string{`"running":true`, `"key":"php"`, "正在装系统包", `"name":"PHP"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("轮询回话少了 %s：%s", want, body)
		}
	}
}

// 认不出的组件、已经装好的，都当场回绝，不进后台任务。
func TestMarketInstallRejectsBadInput(t *testing.T) {
	testSite(t)
	resetMarketJob(t)
	if w := installReq("no-such-comp"); !strings.Contains(w.Body.String(), "没有这个组件") {
		t.Fatalf("假组件该当场拒：%s", w.Body.String())
	}
	if marketJob.runningKey() != "" {
		t.Fatal("被拒的请求不该占住后台任务")
	}
	// 已装好：拿系统里一定有的命令当 Bin
	marketComps = append(marketComps, marketComp{Key: "fake4", Name: "已装的", Bin: "sh"})
	t.Cleanup(func() {
		for i := range marketComps {
			if marketComps[i].Key == "fake4" {
				marketComps = append(marketComps[:i], marketComps[i+1:]...)
				break
			}
		}
	})
	if w := installReq("fake4"); !strings.Contains(w.Body.String(), "已经装好了") {
		t.Fatalf("已装好的该当场拒：%s", w.Body.String())
	}
}
