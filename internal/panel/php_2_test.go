package panel

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===== 原 php_install_test.go =====
// apt-cache search --names-only php-fpm 的真实输出长这样（Ubuntu 22.04 + ondrej 源）。
// 只认 phpX.Y-fpm 这种带版本的；php-fpm 那个不带版本的虚包不能算成"某个版本"。
func TestParseAptFPMCandidates(t *testing.T) {
	out := `php8.1-fpm - server-side, HTML-embedded scripting language (FPM-CGI binary)
php8.2-fpm - server-side, HTML-embedded scripting language (FPM-CGI binary)
php8.3-fpm - server-side, HTML-embedded scripting language (FPM-CGI binary)
php-fpm - server-side, HTML-embedded scripting language (FPM-CGI binary)
php-fpm8.4 - transitional package
php5.6-fpm - ancient
libapache2-mod-php8.2 - server-side

`
	got := parseAptFPMCandidates(out)
	want := []string{"8.1", "8.2", "8.3"}
	if len(got) != len(want) {
		t.Fatalf("拿到 %v，想要 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个是 %q，想要 %q（全部：%v）", i, got[i], want[i], got)
		}
	}

	// 空输出、乱输出都不能炸，也不能编出东西来
	for _, s := range []string{"", "   ", "没装 apt", "php-fpm"} {
		if v := parseAptFPMCandidates(s); len(v) != 0 {
			t.Fatalf("输入 %q 不该有结果，给了 %v", s, v)
		}
	}

	// 同一个版本重复出现只留一次
	dup := "php8.3-fpm - a\nphp8.3-fpm - b\n"
	if v := parseAptFPMCandidates(dup); len(v) != 1 {
		t.Fatalf("重复的要合并，给了 %v", v)
	}

	// 早就不维护的老版本不往页面上摆：装了就是上线一个随时被打穿的站
	old := "php5.6-fpm - ancient\nphp7.4-fpm - old but usable\n"
	if v := parseAptFPMCandidates(old); len(v) != 1 || v[0] != "7.4" {
		t.Fatalf("只该留 7.4，给了 %v", v)
	}
}

func TestPHPInstallableVersion(t *testing.T) {
	cases := map[string]bool{
		"8.3": true, "7.4": true, "7.0": true, "10.0": true,
		"5.6": false, "4.4": false, "11.0": false,
		"8": false, "abc": false, "": false, "8.x": false,
	}
	for v, want := range cases {
		if got := phpInstallableVersion(v); got != want {
			t.Fatalf("phpInstallableVersion(%q) = %v，想要 %v", v, got, want)
		}
	}
}

// dnf list --available php*-php-fpm php-fpm 的真实输出：remi 那种带版本号，
// 系统源那个不带。两种都得认出来。
func TestParseRpmFPMCandidates(t *testing.T) {
	out := `Last metadata expiration check: 0:12:33 ago on Fri 19 Dec 2026.
Available Packages
php82-php-fpm.x86_64                 8.2.27-1.el9.remi                  remi
php83-php-fpm.x86_64                 8.3.15-1.el9.remi                  remi
php-fpm.x86_64                       8.3.37-1.oc9                       AppStream
`
	vers, plain := parseRpmFPMCandidates(out)
	if !plain {
		t.Fatal("里头有不带版本的 php-fpm，plain 得是 true")
	}
	if len(vers) != 2 || vers[0] != "8.2" || vers[1] != "8.3" {
		t.Fatalf("版本提错了：%v", vers)
	}

	// 只有 remi 的包，没有系统源那个
	onlyRemi, plain2 := parseRpmFPMCandidates("php81-php-fpm.x86_64 8.1.31-1.el9.remi remi\n")
	if plain2 {
		t.Fatal("没有不带版本的包，plain 不该是 true")
	}
	if len(onlyRemi) != 1 || onlyRemi[0] != "8.1" {
		t.Fatalf("只认 remi 那行时提错了：%v", onlyRemi)
	}

	// 空输出：啥也没有，也不许猜
	vers3, plain3 := parseRpmFPMCandidates("")
	if len(vers3) != 0 || plain3 {
		t.Fatalf("空输出该是空的，给了 %v / %v", vers3, plain3)
	}

	// remi 的 el9 后缀包不能被误判成"不带版本"
	vers4, plain4 := parseRpmFPMCandidates("php84-php-fpm.el9.x86_64 8.4.2-1.el9.remi remi\n")
	if plain4 {
		t.Fatalf("php84-php-fpm.el9 不该被当成不带版本的包：%v", vers4)
	}
}

func TestParseRpmVersionField(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Name         : php-fpm\nVersion      : 8.3.37\nRelease      : 1.oc9\n", "8.3"},
		{"version : 7.4.33-1.el7", "7.4"},
		{"  Version         : 8.1.2-1", "8.1"},
		{"Release      : 1.oc9", ""},
		{"", ""},
		{"Version      : 3.0", ""}, // 主版本 3 不在 PHP 范围内
		{"Version      : abc.def", ""},
		{"Version      : 8", ""}, // 只有一个数，认不出
	}
	for _, c := range cases {
		if got := parseRpmVersionField(c.in); got != c.want {
			t.Fatalf("parseRpmVersionField(%q) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

func TestPHPInstallPkgList(t *testing.T) {
	// Debian 系：包名一定带版本
	apt := phpInstallPkgList("8.2", pmApt, true)
	mustHave(t, apt, "php8.2-fpm")
	mustHave(t, apt, "php8.2-cli")
	mustHave(t, apt, "php8.2-mysql")
	mustHave(t, apt, "php8.2-gd")
	mustNotHave(t, apt, "php8.3-fpm")

	// remi：php83-php-*，zip 那个扩展叫 php-pecl-zip
	rpmPre := phpInstallPkgList("8.3", pmDnf, true)
	mustHave(t, rpmPre, "php83-php-fpm")
	mustHave(t, rpmPre, "php83-php-mysqlnd")
	mustHave(t, rpmPre, "php83-php-pecl-zip")
	mustNotHave(t, rpmPre, "php-fpm")

	// 系统源：不带版本
	rpmPlain := phpInstallPkgList("8.3", pmDnf, false)
	mustHave(t, rpmPlain, "php-fpm")
	mustHave(t, rpmPlain, "php-cli")
	mustHave(t, rpmPlain, "php-mysqlnd")
	mustHave(t, rpmPlain, "php-pecl-zip")
	mustNotHave(t, rpmPlain, "php83-php-fpm")
}

func TestPHPServiceName(t *testing.T) {
	cases := []struct {
		ver      string
		pm       pkgManager
		prefixed bool
		want     string
	}{
		{"8.3", pmApt, true, "php8.3-fpm"},
		{"8.2", pmDnf, true, "php82-php-fpm"},
		{"8.3", pmDnf, false, "php-fpm"},
		{"8.3", pmYum, false, "php-fpm"},
	}
	for _, c := range cases {
		if got := phpServiceName(c.ver, c.pm, c.prefixed); got != c.want {
			t.Fatalf("phpServiceName(%s,%s,%v) = %q，想要 %q", c.ver, c.pm, c.prefixed, got, c.want)
		}
	}
}

// remi 装的版本 socket 在 /var/opt/remi/php83/run/php-fpm/www.sock，
// 路径里的 83 得还原成 8.3，否则面板认不出这个版本，建站选不到它。
func TestRemiSockVersion(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/var/opt/remi/php83/run/php-fpm/www.sock", "8.3"},
		{"/var/opt/remi/php82/run/php-fpm/www.sock", "8.2"},
		{"/var/opt/remi/php81/root/etc/php.ini", "8.1"},
		{"/var/opt/remi/php74/run/php-fpm/www.sock", "7.4"},
		{"/run/php/php8.3-fpm.sock", ""},
		{"", ""},
		{"/var/opt/remi/php9/run/php-fpm/www.sock", ""},  // 位数不对
		{"/var/opt/remi/php30/run/php-fpm/www.sock", ""}, // 3.0 不在范围
	}
	for _, c := range cases {
		if got := remiSockVersion(c.in); got != c.want {
			t.Fatalf("remiSockVersion(%q) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

func TestHumanDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0 秒"},
		{45 * time.Second, "45 秒"},
		{75 * time.Second, "1 分 15 秒"},
		{120 * time.Second, "2 分 0 秒"},
		{3700 * time.Second, "1 小时 1 分"},
	}
	for _, c := range cases {
		if got := humanDuration(c.d); got != c.want {
			t.Fatalf("humanDuration(%v) = %q，想要 %q", c.d, got, c.want)
		}
	}
}

func TestNewPHPInstallSteps(t *testing.T) {
	steps := newPHPInstallSteps()
	if len(steps) != 4 {
		t.Fatalf("应该是 4 步，给了 %d", len(steps))
	}
	for i, s := range steps {
		if s.State != stepWait {
			t.Fatalf("第 %d 步刚开始该是等，给了 %q", i+1, s.State)
		}
		if s.Title == "" {
			t.Fatalf("第 %d 步没标题，页面会露出空格子", i+1)
		}
	}
}

// 正跑着的时候不许再开一轮（两路 apt 会互相锁死）
func TestPHPInstallJobBeginBusy(t *testing.T) {
	j := &phpInstallJob{}
	t.Cleanup(func() {})

	if !j.begin("8.2", []string{"php8.2-fpm"}) {
		t.Fatal("第一次 begin 应该成")
	}
	if j.begin("8.3", nil) {
		t.Fatal("正在跑的时候第二次 begin 必须被挡住")
	}

	j.mu.Lock()
	ver := j.version
	running := j.running
	stepState := j.steps[0].State
	j.mu.Unlock()

	if ver != "8.2" || !running {
		t.Fatalf("被挡住之后状态不该被改：ver=%q running=%v", ver, running)
	}
	if stepState != stepRun {
		t.Fatalf("开始时第 1 步该在跑，给了 %q", stepState)
	}

	j.finish(true, "", "/run/php/php8.2-fpm.sock")
	j.mu.Lock()
	ok, sock, running2 := j.ok, j.socket, j.running
	allOK := true
	for _, s := range j.steps {
		if s.State != stepOK {
			allOK = false
		}
	}
	j.mu.Unlock()

	if ok != 1 {
		t.Fatalf("成功后 ok 该是 1，给了 %d", ok)
	}
	if sock != "/run/php/php8.2-fpm.sock" {
		t.Fatalf("socket 没记下来：%q", sock)
	}
	if running2 {
		t.Fatal("跑完了 running 该是 false")
	}
	if !allOK {
		t.Fatal("成功了剩下的步骤都该收成 ok")
	}
}

// 失败时必须把真实原因带到步骤上，页面不能只显示一个"失败"
func TestPHPInstallJobFail(t *testing.T) {
	j := &phpInstallJob{}
	j.begin("8.2", nil)
	j.setStep(2, "装包")
	j.finish(false, "E: Unable to locate package php8.2-fpm", "")

	j.mu.Lock()
	ok, fail, stage := j.ok, j.fail, j.stage
	var failed bool
	var note string
	for _, s := range j.steps {
		if s.State == stepFail {
			failed = true
			note = s.Note
		}
		if s.State == stepRun {
			t.Fatalf("失败了不该还有步骤在转：%+v", s)
		}
	}
	j.mu.Unlock()

	if ok != -1 {
		t.Fatalf("失败后 ok 该是 -1，给了 %d", ok)
	}
	if fail == "" || stage != "没装成" {
		t.Fatalf("失败原因/状态没记：fail=%q stage=%q", fail, stage)
	}
	if !failed || note == "" {
		t.Fatal("得有一个步骤被标成失败，并且带上原因")
	}
}

// 装到一半面板重启：读回来不能装作还在跑，要标成"中断了、再点一次会接着装"
func TestLoadPHPInstallInterrupted(t *testing.T) {
	oldDir := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldDir }()

	// 把这个全局任务清干净，测完再还回去，别影响同包别的测试
	old := phpInstall
	phpInstall = &phpInstallJob{}
	defer func() { phpInstall = old }()

	f := phpInstallFile{
		TaskID:    "tk1",
		Running:   true,
		Version:   "8.2",
		Stage:     "下载安装",
		Step:      2,
		Steps:     newPHPInstallSteps(),
		OK:        0,
		StartedAt: "2026-12-19 19:00:00",
	}
	f.Steps[0].State = stepOK
	f.Steps[1].State = stepRun

	buf, _ := json.Marshal(f)
	if err := os.WriteFile(filepath.Join(DataDir, phpInstallFileName), buf, 0o600); err != nil {
		t.Fatal(err)
	}

	loadPHPInstall()

	phpInstall.mu.Lock()
	running, ok, fail, ver := phpInstall.running, phpInstall.ok, phpInstall.fail, phpInstall.version
	step2 := phpInstall.steps[1]
	phpInstall.mu.Unlock()

	if running {
		t.Fatal("上次没跑完，读回来不能还显示在跑")
	}
	if ok != -1 {
		t.Fatalf("中断了该标 -1，给了 %d", ok)
	}
	if fail == "" || !contains(fail, "重启") {
		t.Fatalf("得说清是重启中断的，给了 %q", fail)
	}
	if ver != "8.2" {
		t.Fatalf("版本丢了：%q", ver)
	}
	if step2.State != stepFail || step2.Note == "" {
		t.Fatalf("正在跑的那一步该标成失败并说明原因：%+v", step2)
	}

	// 文件坏了也要能起来（不能因为一个坏文件面板起不来）
	os.WriteFile(filepath.Join(DataDir, phpInstallFileName), []byte("{坏"), 0o600)
	phpInstall = &phpInstallJob{}
	loadPHPInstall()
	phpInstall.mu.Lock()
	if phpInstall.running || phpInstall.version != "" {
		phpInstall.mu.Unlock()
		t.Fatal("坏文件不该读出一堆乱七八糟的状态")
	}
	phpInstall.mu.Unlock()
}

// 面板被重启、装包那个子进程其实把活干完了：读状态时该自动补成"成了"，
// 不能一直挂着"这次没装成"，跟候选卡上的"在用"打架。
func TestPHPInstallReconcile(t *testing.T) {
	j := &phpInstallJob{}
	j.begin("8.3", []string{"php8.3-fpm"})
	j.setStep(2, "下载安装")
	j.finish(false, "面板重启，这一步中断了", "")

	// 新版本还没 socket：不许凭空改
	if j.reconcile(func(string) string { return "" }) {
		t.Fatal("socket 都没出现，不该改成成功")
	}
	if j.ok != -1 {
		t.Fatalf("没 socket 时 ok 该留着 -1，给了 %d", j.ok)
	}

	// socket 在了：补登记成成功，之前没做完的步骤全转成 ok 并写明白为什么
	j.mu.Lock()
	before := make([]string, len(j.steps))
	for i, st := range j.steps {
		before[i] = st.State
	}
	j.mu.Unlock()
	got := ""
	if !j.reconcile(func(v string) string { got = v; return "/run/php/php8.3-fpm.sock" }) {
		t.Fatal("socket 已在，该补成成功")
	}
	if got != "8.3" {
		t.Fatalf("探 socket 用的版本不对：%q", got)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running || j.ok != 1 || j.fail != "" || j.stage != "装好了" {
		t.Fatalf("收尾不对：running=%v ok=%d fail=%q stage=%q", j.running, j.ok, j.fail, j.stage)
	}
	if j.socket != "/run/php/php8.3-fpm.sock" {
		t.Fatalf("socket 没记上：%q", j.socket)
	}
	for i, s := range j.steps {
		if s.State != stepOK {
			t.Fatalf("补登记后每步都该是 ok：%+v", s)
		}
		if before[i] != stepOK && !contains(s.Note, "socket 已经在") {
			t.Fatalf("补出来的步骤得写清原因，别留空：%+v", s)
		}
	}
}

// 正在跑的那轮不许被 reconcile 碰（否则两路改状态，进度会跳）
func TestPHPInstallReconcileSkipRunning(t *testing.T) {
	j := &phpInstallJob{}
	j.begin("8.2", nil)
	if j.reconcile(func(string) string { return "/run/php/php8.2-fpm.sock" }) {
		t.Fatal("正在跑的一轮不该被改")
	}
	j.mu.Lock()
	running := j.running
	j.mu.Unlock()
	if !running {
		t.Fatal("跑着的一轮被弄停了")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func mustHave(t *testing.T, list []string, want string) {
	t.Helper()
	for _, s := range list {
		if s == want {
			return
		}
	}
	t.Fatalf("包清单里缺 %q：%v", want, list)
}

func mustNotHave(t *testing.T, list []string, bad string) {
	t.Helper()
	for _, s := range list {
		if s == bad {
			t.Fatalf("包清单里不该有 %q：%v", bad, list)
		}
	}
}

// ===== 原 php_async_lock_test.go =====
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

// ===== 原 php_ext_test.go =====
// Debian 的包名必须带版本号。只写 php-gd 会去装系统默认那个 PHP 的 gd，
// 跟机器上跑着的 8.3 对不上，装完 php -m 里照样没有。
func TestExtPkgNamesDeb(t *testing.T) {
	ext, _ := phpExtByName("gd")
	got := extPkgNames(ext, "8.3", false)
	if len(got) != 1 || got[0] != "php8.3-gd" {
		t.Fatalf("Debian 包名应只有 php8.3-gd，实际 %v", got)
	}
	if strings.Contains(got[0], "%s") {
		t.Fatalf("包名里还留着占位符，用户会看到 %v 这种鬼东西", got[0])
	}
}

// RHEL 系同一扩展可能有两个包名（系统源 php-gd / remi 源 php83-php-gd），都要试。
func TestExtPkgNamesRPM(t *testing.T) {
	cases := map[string][]string{
		"gd":     {"php-gd", "php83-php-gd"},
		"mysqli": {"php-mysqlnd", "php83-php-mysqlnd"},
		"redis":  {"php-pecl-redis", "php83-php-pecl-redis"},
	}
	for name, want := range cases {
		ext, ok := phpExtByName(name)
		if !ok {
			t.Fatalf("清单里没有 %s", name)
		}
		got := extPkgNames(ext, "8.3", true)
		if len(got) != len(want) {
			t.Fatalf("%s 候选数不对：%v", name, got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s 第 %d 个候选：期望 %s，实际 %s", name, i, want[i], got[i])
			}
		}
	}
}

// php -m 里加速器叫「Zend OPcache」，用户嘴里叫 opcache。
// 不归一的话，已经装着的会被报成没装，用户点了"装"还得挨一顿失败。
func TestExtNormalize(t *testing.T) {
	cases := map[string]string{
		"Zend OPcache": "opcache",
		"opcache":      "opcache",
		" OPCACHE ":    "opcache",
		"Zend OpCache": "opcache",
		"gd":           "gd",
		"MYsqli":       "mysqli",
	}
	for in, want := range cases {
		if got := extNormalize(in); got != want {
			t.Errorf("extNormalize(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 只认名单里的扩展。不在名单里的一律拒绝——不然这就是个"随便装包"的口子。
func TestPhpExtByNameWhitelist(t *testing.T) {
	for _, ok := range []string{"gd", "mysqli", "zip", "mbstring", "curl", "xml", "intl", "bcmath", "soap", "opcache", "redis"} {
		if _, found := phpExtByName(ok); !found {
			t.Errorf("%s 应该在名单里", ok)
		}
	}
	for _, bad := range []string{"exec", "system", "", "gd; rm -rf /", "PHP-GD", "imagick", "swoole"} {
		if _, found := phpExtByName(bad); found {
			t.Errorf("%q 不该在名单里", bad)
		}
	}
}

// 源里有/没有的判定：这是"绝不硬装"那道闸，判错的后果是在用户机器上装不该装的东西。
func TestPkgKnown(t *testing.T) {
	old := runRootHook
	t.Cleanup(func() { runRootHook = old })

	// dnf 认得的包
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin == "dnf" && len(args) >= 2 && args[0] == "info" {
			if args[len(args)-1] == "php-gd" {
				return "Name         : php-gd\nVersion      : 8.3.37\n", 0, nil
			}
			return "Error: No matching Packages to list\n", 0, nil // dnf 找不到时退出码也可能是 0
		}
		return "", 0, nil
	}
	if pkg, ok := pkgKnown(pmDnf, []string{"php-none", "php-gd"}); !ok || pkg != "php-gd" {
		t.Fatalf("应该认出 php-gd，实际 %q %v", pkg, ok)
	}
	if _, ok := pkgKnown(pmDnf, []string{"php-none"}); ok {
		t.Fatal("源里没有的包被当成有了——这会把装包命令直接放到用户机器上跑")
	}

	// apt 认得的包
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin == "apt-cache" && args[0] == "show" {
			if args[1] == "php8.3-gd" {
				return "Package: php8.3-gd\nVersion: 8.3.6\n", 0, nil
			}
			return "", 100, nil
		}
		return "", 1, nil
	}
	if pkg, ok := pkgKnown(pmApt, []string{"php8.3-gd"}); !ok || pkg != "php8.3-gd" {
		t.Fatalf("apt 应该认出 php8.3-gd，实际 %q %v", pkg, ok)
	}
	if _, ok := pkgKnown(pmApt, []string{"php8.3-redis"}); ok {
		t.Fatal("apt 源里没有的包被当成有了")
	}
}

// php -m 的输出解析：小节标题要跳过，带空格的名字要留着。
func TestPHPModulesParsing(t *testing.T) {
	// 直接喂一段 php -m 的典型输出给解析逻辑
	raw := `[PHP Modules]
Core
gd
Zend OPcache
[Zend Modules]
Zend OPcache
`
	got := parsePHPModules(raw)
	if len(got) == 0 {
		t.Fatal("一个都没解析出来")
	}
	names := map[string]bool{}
	for _, e := range got {
		names[extNormalize(e.Name)] = true
	}
	if !names["gd"] {
		t.Error("gd 丢了")
	}
	if !names["opcache"] {
		t.Error("Zend OPcache 被当成带空格的名字丢掉了")
	}
	for n := range names {
		if strings.Contains(n, "[") {
			t.Errorf("小节标题混进来了：%s", n)
		}
	}
}

// 装包失败时给用户的提示要短、要点到根上，不能把几十行日志全甩出来。
func TestInstallHint(t *testing.T) {
	if got := installHint(pmApt, "php8.3-gd"); got != "apt-get update && apt-get install -y php8.3-gd" {
		t.Fatalf("Debian 提示不对：%s", got)
	}
	if got := installHint(pmDnf, "php-gd"); got != "dnf install -y php-gd" {
		t.Fatalf("dnf 提示不对：%s", got)
	}
	if got := installHint(pmYum, "php-gd"); got != "yum install -y php-gd" {
		t.Fatalf("yum 提示不对：%s", got)
	}
}

// ===== 原 php_settings_test.go =====
// php.ini 出厂时几乎每一行都是注释，用户真正改了才有非注释行。
// 这一组用例盯的就是"别把注释当生效值"。
func TestIniValue(t *testing.T) {
	raw := `; upload_max_filesize = 2M
upload_max_filesize = 64M
memory_limit = 256M   ; 老张改的
date.timezone = "Asia/Shanghai"
display_errors = Off
`
	cases := map[string]string{
		"upload_max_filesize": "64M",  // 只看非注释那行
		"memory_limit":        "256M", // 行尾注释要切掉
		"date.timezone":       "Asia/Shanghai",
		"display_errors":      "Off",
		"post_max_size":       "", // 压根没写 → 空
	}
	for k, want := range cases {
		if got := iniValue(raw, k); got != want {
			t.Errorf("iniValue(%q) = %q, 期望 %q", k, got, want)
		}
	}
}

// 同一个键写两遍，后面的生效——这是 PHP 解析 ini 的规矩，不能只取第一条。
func TestIniValueLastWins(t *testing.T) {
	raw := "memory_limit = 128M\nmemory_limit = 512M\n"
	if got := iniValue(raw, "memory_limit"); got != "512M" {
		t.Fatalf("应取最后一条 512M，实际 %q", got)
	}
}

// 键名大小写不敏感（php.ini 里就是这么写的）。
func TestIniValueCaseInsensitiveKey(t *testing.T) {
	raw := "Memory_Limit = 128M\n"
	if got := iniValue(raw, "memory_limit"); got != "128M" {
		t.Fatalf("键名应大小写不敏感，实际 %q", got)
	}
}

func TestSetIniValueReplaces(t *testing.T) {
	raw := "; memory_limit = 128M\nmemory_limit = 128M\n"
	got := setIniValue(raw, "memory_limit", "512M")
	if iniValue(got, "memory_limit") != "512M" {
		t.Fatalf("改完读回来不对：%s", got)
	}
	// 注释那行不能被吃掉，用户可能还要看原来的值
	if !strings.Contains(got, "; memory_limit = 128M") {
		t.Fatalf("注释行被改掉了：%s", got)
	}
	// 不能越改越多行
	if countLines(got) != countLines(raw) {
		t.Fatalf("行数变了：%d → %d", countLines(raw), countLines(got))
	}
}

func TestSetIniValueAppends(t *testing.T) {
	raw := "; 全是注释的出厂配置\n;post_max_size = 8M\n"
	got := setIniValue(raw, "post_max_size", "64M")
	if iniValue(got, "post_max_size") != "64M" {
		t.Fatalf("追加后读不到：%s", got)
	}
	// 出厂注释保留
	if !strings.Contains(got, ";post_max_size = 8M") {
		t.Fatalf("注释被动了：%s", got)
	}
}

// 连改两次不能每次都往末尾堆一行，否则用户改十次文件末尾就十行重复。
func TestSetIniValueIdempotent(t *testing.T) {
	raw := "memory_limit = 128M\n"
	once := setIniValue(raw, "memory_limit", "256M")
	twice := setIniValue(once, "memory_limit", "256M")
	if once != twice {
		t.Fatalf("重复保存结果不稳定：\n%q\n%q", once, twice)
	}
}

func TestSetIniValueRoundTrip(t *testing.T) {
	raw := "; upload_max_filesize = 2M\nupload_max_filesize = 2M\npost_max_size = 8M\n"
	out := setIniValue(raw, "upload_max_filesize", "128M")
	out = setIniValue(out, "post_max_size", "128M")
	out = setIniValue(out, "memory_limit", "512M")
	if iniValue(out, "upload_max_filesize") != "128M" ||
		iniValue(out, "post_max_size") != "128M" ||
		iniValue(out, "memory_limit") != "512M" {
		t.Fatalf("三项都得改到：%s", out)
	}
}

func TestCheckIniValue(t *testing.T) {
	ok := []struct{ typ, v string }{
		{"size", "64M"}, {"size", "512M"}, {"size", "1G"}, {"size", "-1"},
		{"seconds", "300"}, {"seconds", "-1"}, {"number", "3000"}, {"number", "0"},
		{"onoff", "On"}, {"onoff", "Off"}, {"onoff", "1"},
		{"timezone", "Asia/Shanghai"}, {"timezone", "UTC"},
		{"pm", "dynamic"}, {"pm", "static"}, {"pm", "ondemand"},
	}
	for _, c := range ok {
		if why := checkIniValue(c.typ, c.v); why != "" {
			t.Errorf("本该通过却拦下了：%s=%s → %s", c.typ, c.v, why)
		}
	}
	bad := []struct{ typ, v string }{
		{"size", "64MB"}, {"size", "64 M"}, {"size", "abc"}, {"size", ""},
		{"seconds", "5s"}, {"seconds", "-5"}, {"seconds", ""},
		{"onoff", "yes"}, {"onoff", "开"},
		{"timezone", "北京"}, {"timezone", "Asia / Shanghai"}, {"timezone", ""},
		{"pm", "auto"},
		{"unknown", "x"},
	}
	for _, c := range bad {
		if why := checkIniValue(c.typ, c.v); why == "" {
			t.Errorf("本该拦住却放过去了：%s=%s", c.typ, c.v)
		}
	}
}

// 进程池文件的真实样子（Debian 的 www.conf 段），注释行千万不能动。
func TestSetIniValueOnFpmPool(t *testing.T) {
	raw := `[www]
;pm = dynamic
;pm.max_children = 5
pm.max_children = 5
pm.start_servers = 2
`
	out := setIniValue(raw, "pm.max_children", "20")
	if iniValue(out, "pm.max_children") != "20" {
		t.Fatalf("进程数没改到：%s", out)
	}
	if !strings.Contains(out, ";pm.max_children = 5") {
		t.Fatalf("注释行被动了：%s", out)
	}
	if !strings.Contains(out, ";pm = dynamic") {
		t.Fatalf("无关的注释行被动了：%s", out)
	}
}

func countLines(s string) int { return strings.Count(s, "\n") + 1 }
