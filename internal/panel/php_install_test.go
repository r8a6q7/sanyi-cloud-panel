package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
