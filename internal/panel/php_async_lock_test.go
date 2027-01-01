package panel

// 第 20 项第二刀：装 PHP 扩展改后台跑、改 PHP 设置移出全局写锁。
//
// 装扩展要跑 apt/dnf，几分钟，以前整段在全局写锁里；改设置要写 php.ini、reload、
// 再等 1.2 秒看进程活没活，以前也整段在写锁里——改一次配置全站等两秒。

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// clearBGJob 只清字段，不整体赋值（结构里带着自己的锁）。
func clearBGJob(j *bgJobState) {
	j.mu.Lock()
	j.running = false
	j.key = ""
	j.name = ""
	j.stage = ""
	j.final = ""
	j.fail = ""
	j.ok = false
	j.started = ""
	j.finishedAt = ""
	j.mu.Unlock()
}

// waitBGIdle 等后台任务收尾，别让它在测试清理之后还去动台账。
func waitBGIdle(t *testing.T, j *bgJobState) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if j.runningKey() == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("后台任务一直没收尾")
}

func phpExtInstallReq(ver, name string) *httptest.ResponseRecorder {
	body := `{"version":"` + ver + `","name":"` + name + `"}`
	req := httptest.NewRequest("POST", "/api/php/extensions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req = withAdminSession(req)
	w := httptest.NewRecorder()
	apiPHPExtInstall(w, req)
	return w
}

// 装扩展跑在后台：装包那几分钟里全局写锁必须是空的。
func TestPHPExtInstallRunsOffGlobalLock(t *testing.T) {
	testSite(t)
	clearBGJob(phpExtJob)
	t.Cleanup(func() { clearBGJob(phpExtJob) })

	// 用自己的扩展清单，免得依赖系统上装没装
	oldCatalog := phpExtCatalog
	phpExtCatalog = []phpExtPkg{{Name: "fakeext", Label: "假扩展", Deb: "php%s-fakeext", Rpm: "php-fakeext"}}
	t.Cleanup(func() { phpExtCatalog = oldCatalog })

	pkgKnownOverride["fakeext"] = true
	t.Cleanup(func() { delete(pkgKnownOverride, "fakeext") })

	oldRun := phpExtInstallRun
	lockFree := false
	done := make(chan struct{})
	phpExtInstallRun = func(ver string, ext phpExtPkg, pkg string, stage func(string)) error {
		defer close(done)
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		if stage != nil {
			stage("正在装 " + pkg)
		}
		phpExtJob.setFinal("「" + ext.Name + "」装好了，已经生效")
		return nil
	}
	t.Cleanup(func() { phpExtInstallRun = oldRun })

	start := time.Now()
	w := phpExtInstallReq("8.3", "fakeext")
	spent := time.Since(start)
	if spent > 400*time.Millisecond {
		t.Fatalf("接口不该等装包，实际等了 %v", spent)
	}
	var resp struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != 0 || resp.Data["started"] != true {
		t.Fatalf("点安装应当立刻回「开始装了」：%s", w.Body.String())
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	if !lockFree {
		t.Fatal("装扩展的时候占着全局写锁，全站又会冻住")
	}
	waitBGIdle(t, phpExtJob)
	if got := phpExtJob.snapshot(); got["ok"] != true || got["stage"] != "「fakeext」装好了，已经生效" {
		t.Fatalf("收尾状态不对：%v", got)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "装PHP扩展" && strings.Contains(op.Detail, "fakeext") {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("装完了却记操作日志")
	}
}

// 已经在装一个扩展了，第二个要说清在装谁，别两路 apt 撞死。
func TestPHPExtInstallRejectsSecond(t *testing.T) {
	testSite(t)
	clearBGJob(phpExtJob)
	t.Cleanup(func() { clearBGJob(phpExtJob) })

	oldCatalog := phpExtCatalog
	phpExtCatalog = []phpExtPkg{
		{Name: "fakeext1", Label: "假扩展一", Deb: "php%s-fakeext1", Rpm: "php-fakeext1"},
		{Name: "fakeext2", Label: "假扩展二", Deb: "php%s-fakeext2", Rpm: "php-fakeext2"},
	}
	t.Cleanup(func() { phpExtCatalog = oldCatalog })

	pkgKnownOverride["fakeext1"] = true
	pkgKnownOverride["fakeext2"] = true
	t.Cleanup(func() { delete(pkgKnownOverride, "fakeext1"); delete(pkgKnownOverride, "fakeext2") })

	oldRun := phpExtInstallRun
	release := make(chan struct{})
	phpExtInstallRun = func(ver string, ext phpExtPkg, pkg string, stage func(string)) error {
		<-release
		return nil
	}
	t.Cleanup(func() { phpExtInstallRun = oldRun })

	if w := phpExtInstallReq("8.3", "fakeext1"); !strings.Contains(w.Body.String(), `"started":true`) {
		t.Fatalf("第一个该开跑：%s", w.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && phpExtJob.runningKey() == "" {
		time.Sleep(10 * time.Millisecond)
	}
	if w := phpExtInstallReq("8.3", "fakeext2"); !strings.Contains(w.Body.String(), "正在装另一个扩展") {
		t.Fatalf("第二个该被拦：%s", w.Body.String())
	}
	close(release)
	waitBGIdle(t, phpExtJob)
}

// 源里没有这个包：当场拒，不硬装，也绝不进后台任务。
func TestPHPExtInstallRejectsMissingPackage(t *testing.T) {
	testSite(t)
	clearBGJob(phpExtJob)
	t.Cleanup(func() { clearBGJob(phpExtJob) })

	oldCatalog := phpExtCatalog
	phpExtCatalog = []phpExtPkg{{Name: "noext", Label: "源里没有的", Deb: "php%s-noext", Rpm: "php-noext"}}
	t.Cleanup(func() { phpExtCatalog = oldCatalog })

	pkgKnownOverride["noext"] = false
	t.Cleanup(func() { delete(pkgKnownOverride, "noext") })

	w := phpExtInstallReq("8.3", "noext")
	if !strings.Contains(w.Body.String(), "软件源里没有") {
		t.Fatalf("源里没有这个包时该当场拒：%s", w.Body.String())
	}
	if phpExtJob.runningKey() != "" {
		t.Fatal("被拒的请求不该占住后台任务")
	}
}

// 改 PHP 设置：写配置 + reload + 等 1.2 秒看进程，这一串不能占着全局写锁。
func TestPHPSettingsDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/php/settings") {
		t.Fatal("改 PHP 设置应该自己管锁（reload 那一秒不能冻全站）")
	}
	// 造一份 php.ini 和进程池，让 handler 真去写文件
	iniDir := web + "/etc"
	ini := iniDir + "/php.ini"
	pool := iniDir + "/pool.conf"
	if err := os.MkdirAll(iniDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTextFile(ini, "memory_limit = 128M\nupload_max_filesize = 2M\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeTextFile(pool, "pm = dynamic\npm.max_children = 5\npm.start_servers = 2\npm.min_spare_servers = 1\npm.max_spare_servers = 3\n"); err != nil {
		t.Fatal(err)
	}

	phpIniPathOverride["8.3"] = ini
	phpFpmPoolOverride["8.3"] = pool
	t.Cleanup(func() { delete(phpIniPathOverride, "8.3"); delete(phpFpmPoolOverride, "8.3") })

	phpServiceOverride["8.3"] = "php-fpm-test"
	phpAliveOverride["php-fpm-test"] = true
	t.Cleanup(func() { delete(phpServiceOverride, "8.3"); delete(phpAliveOverride, "php-fpm-test") })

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

	body := `{"version":"8.3","items":{"memory_limit":"256M"}}`
	req := httptest.NewRequest("POST", "/api/php/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	w := httptest.NewRecorder()
	apiPHPSettingsSave(w, withAdminSession(req))

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("改设置没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("写配置/reload 期间占着全局写锁，全站又要等两秒")
	}
	if got, err := readTextFile(ini); err != nil || !strings.Contains(got, "memory_limit = 256M") {
		t.Fatalf("php.ini 没真改：%q err=%v", got, err)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "改PHP设置" && strings.Contains(op.Detail, "memory_limit=256M") {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("改完没记操作日志")
	}
}

// 两个请求同时改 PHP 设置：必须排在同一把专用锁上，
// 否则两个请求会同时写同一个 php.ini、同时 reload——手一慢就把配置写花。
func TestPHPSettingsSerialized(t *testing.T) {
	web := testSite(t)
	iniDir := web + "/etc2"
	if err := os.MkdirAll(iniDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ini := iniDir + "/php.ini"
	pool := iniDir + "/pool.conf"
	if err := writeTextFile(ini, "memory_limit = 128M\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeTextFile(pool, "pm = dynamic\npm.max_children = 5\n"); err != nil {
		t.Fatal(err)
	}

	phpIniPathOverride["8.3"] = ini
	phpFpmPoolOverride["8.3"] = pool
	t.Cleanup(func() { delete(phpIniPathOverride, "8.3"); delete(phpFpmPoolOverride, "8.3") })

	phpServiceOverride["8.3"] = "php-fpm-test"
	phpAliveOverride["php-fpm-test"] = true
	t.Cleanup(func() { delete(phpServiceOverride, "8.3"); delete(phpAliveOverride, "php-fpm-test") })

	// 在"reload"这一步探一下：两个 handler 的关键段有没有叠在一起
	oldHook := runRootHook
	inside := 0
	overlap := false
	var mu sync.Mutex
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		mu.Lock()
		inside++
		if inside > 1 {
			overlap = true
		}
		mu.Unlock()
		time.Sleep(120 * time.Millisecond)
		mu.Lock()
		inside--
		mu.Unlock()
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	var wg sync.WaitGroup
	for _, val := range []string{"256M", "512M"} {
		wg.Add(1)
		go func(v string) {
			defer wg.Done()
			body := `{"version":"8.3","items":{"memory_limit":"` + v + `"}}`
			req := httptest.NewRequest("POST", "/api/php/settings", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			apiPHPSettingsSave(rec, withAdminSession(req))
			if !strings.Contains(rec.Body.String(), `"code":0`) {
				t.Errorf("并发改设置有一个失败了：%s", rec.Body.String())
			}
		}(val)
	}
	wg.Wait()
	if overlap {
		t.Fatal("两个改 PHP 设置的请求同时进了改配置那一段，会互相覆盖、互相踩 reload")
	}
	got, err := readTextFile(ini)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "memory_limit = 256M") && !strings.Contains(got, "memory_limit = 512M") {
		t.Fatalf("并发改完 php.ini 内容不对：%q", got)
	}
}
