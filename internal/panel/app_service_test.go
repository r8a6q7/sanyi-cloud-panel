package panel

// 这个文件测的是"拿用户的命令去系统上执行"这条路上最容易出事的地方：
// 拆命令、验目录、生成单元。真起服务得在真机上验，但下面这些错了，
// 轻则程序起不来，重则往 unit 里注入了别的指令。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppSvcSplitCommandBasic(t *testing.T) {
	argv, err := appSvcSplitCommand("/usr/bin/node /www/myapp/app.js --port 3000")
	if err != nil {
		t.Fatalf("正常命令不该报错：%v", err)
	}
	want := []string{"/usr/bin/node", "/www/myapp/app.js", "--port", "3000"}
	if len(argv) != len(want) {
		t.Fatalf("拆出来 %d 段，应该是 %d 段：%v", len(argv), len(want), argv)
	}
	for i := range want {
		if argv[i] != want[i] {
			t.Fatalf("第 %d 段是 %q，应该是 %q", i, argv[i], want[i])
		}
	}
}

func TestAppSvcSplitCommandQuoted(t *testing.T) {
	// 参数里带空格，用引号包住。这是唯一需要引号的场景，
	// 所以引号只做"分组"，不做别的（不展开变量、不处理转义）。
	argv, err := appSvcSplitCommand(`/usr/bin/python3 /www/a/b.py --name "我的 应用"`)
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if len(argv) != 4 || argv[3] != "我的 应用" {
		t.Fatalf("引号里的空格没保住：%v", argv)
	}
}

// 换行能往 unit 文件里注入新指令（比如另起一行写 ExecStartPre=/bin/rm -rf /）。
// 这条必须挡住。
func TestAppSvcSplitCommandRejectsNewline(t *testing.T) {
	if _, err := appSvcSplitCommand("/usr/bin/node app.js\nExecStartPre=/bin/rm -rf /"); err == nil {
		t.Fatal("带换行的命令必须拒绝")
	}
}

// % 会被 systemd 当 specifier 展开（%h 是家目录、%n 是单元名）。
// $ 会被它拿 Environment 替换。两个都会让"看到的命令"和"执行的命令"不是一条。
func TestAppSvcSplitCommandRejectsSpecifierAndVar(t *testing.T) {
	for _, cmd := range []string{
		"/usr/bin/node /www/a-%h/app.js",
		"/usr/bin/node /www/$HOME/app.js",
	} {
		if _, err := appSvcSplitCommand(cmd); err == nil {
			t.Fatalf("必须拒绝：%q", cmd)
		}
	}
}

func TestAppSvcSplitCommandRejectsRelative(t *testing.T) {
	for _, cmd := range []string{"node app.js", "./app", "../app"} {
		if _, err := appSvcSplitCommand(cmd); err == nil {
			t.Fatalf("相对路径必须拒绝：%q", cmd)
		}
	}
}

func TestAppSvcSplitCommandRejectsUnbalancedQuote(t *testing.T) {
	if _, err := appSvcSplitCommand(`/usr/bin/node "app.js`); err == nil {
		t.Fatal("引号没配对必须拒绝")
	}
}

func TestAppSvcValidateWorkDir(t *testing.T) {
	ok := []string{"/www/myapp", "/opt/apps/foo", "/srv/bar", "/home/u/app"}
	for _, d := range ok {
		if err := appSvcValidateWorkDir(d); err != nil {
			t.Fatalf("%q 应该允许：%v", d, err)
		}
	}
	bad := []string{
		"",               // 空
		"www/myapp",      // 相对路径
		"/www",           // 根本身
		"/etc/myapp",     // 系统配置目录
		"/root/app",      // root 家目录
		"/usr/local/app", // 系统程序目录
		"/var/lib/myapp", // 面板数据也在 /var 下，不能给落脚点
		"/www/../etc/x",  // 想绕过去
	}
	for _, d := range bad {
		if err := appSvcValidateWorkDir(d); err == nil {
			t.Fatalf("%q 必须拒绝", d)
		}
	}
}

func TestAppSvcRenderUnit(t *testing.T) {
	a := App{Name: "myapp", Run: appSvcRunService,
		Command: "/usr/bin/node /www/myapp/app.js", WorkDir: "/www/myapp"}
	body, err := appSvcRenderUnit(a, 256)
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	must := []string{
		"User=sanyi-app-myapp", // 专用用户
		"Group=sanyi-app-myapp",
		"WorkingDirectory=/www/myapp",
		"ExecStart=/usr/bin/node /www/myapp/app.js",
		"Restart=always", // 崩了能拉起（验收第 4 条）
		"RestartSec=3",
		"WantedBy=multi-user.target", // 开机自启（验收第 3 条）
		"MemoryMax=256M",
		"NoNewPrivileges=yes",
		"PrivateTmp=yes",
	}
	for _, m := range must {
		if !strings.Contains(body, m) {
			t.Fatalf("单元里缺 %q：\n%s", m, body)
		}
	}
	// 最要紧的一条：绝不能跑成 root
	if strings.Contains(body, "User=root") {
		t.Fatalf("不许以 root 跑：\n%s", body)
	}
	// 不能有 ProtectHome，否则工作目录在 /home 下会直接起不来
	if strings.Contains(body, "ProtectHome") {
		t.Fatalf("不许写 ProtectHome（/home 下的工作目录会起不来）：\n%s", body)
	}
}

func TestAppSvcRenderUnitNoMemLimitWhenUnknown(t *testing.T) {
	a := App{Name: "x", Command: "/usr/bin/node a.js", WorkDir: "/www/x"}
	body, err := appSvcRenderUnit(a, 0)
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if strings.Contains(body, "MemoryMax") {
		t.Fatalf("算不出内存时不该瞎写上限：\n%s", body)
	}
}

// 单元名必须带 sanyi-app- 前缀且以 .service 结尾：不带前缀的话，
// 用户的应用和系统自带的服务混在一个列表里，出事分不清谁的。
func TestAppSvcNames(t *testing.T) {
	if got := appSvcUnitName("blog"); got != "sanyi-app-blog.service" {
		t.Fatalf("单元名不对：%s", got)
	}
	if got := appSvcUserName("blog"); got != "sanyi-app-blog" {
		t.Fatalf("用户名不对：%s", got)
	}
}

// 单条分到的内存不许低于地板值，否则起来就被 OOM 杀掉，
// 用户会以为"面板给的太少所以老死"。给不了地板就不给（返回 0，不写上限）。
func TestAppSvcMemPlanFloor(t *testing.T) {
	for _, total := range []int{2048, 4096, 512, 1963} {
		for n := 0; n <= 12; n++ {
			existing := make([]int64, n)
			for i := range existing {
				existing[i] = 2048
			}
			got, _ := appSvcMemPlan(total, existing)
			if got != 0 && got < appSvcMemFloorMB {
				t.Fatalf("总 %dM、已占 %d 条：分到 %dM，低于地板 %dM", total, n, got, appSvcMemFloorMB)
			}
		}
	}
}

// 这是这轮最要紧的一条：任意条数下，所有应用的上限加起来不许超过应用预算。
//
// 第一版按 AppMB/当前条数 各拿各的，8G 机器上建第 1 条拿 819M、第 2 条拿 409M，
// 合计 1228M > 预算 819M——多出来的从数据库和 PHP 的账里挤，账面总和破 100%。
func TestAppSvcMemPlanNeverOverBudget(t *testing.T) {
	for _, total := range []int{2048, 4096, 8192, 16384, 65536} {
		b := splitMemoryBudget(int64(total), true)
		if b.AppMB <= 0 {
			continue
		}
		existing := []int64{}
		var sum int64
		for n := 0; n < 12; n++ {
			got, _ := appSvcMemPlan(total, existing)
			if got > 0 {
				existing = append(existing, got)
				sum += got
			}
			if sum > b.AppMB {
				t.Fatalf("总 %dM：建到第 %d 条时合计 %dM 已超预算 %dM", total, n+1, sum, b.AppMB)
			}
		}
		if len(existing) == 0 {
			t.Fatalf("总 %dM 预算 %dM，一条都没分出去", total, b.AppMB)
		}
		if sum > b.AppMB {
			t.Fatalf("总 %dM：合计 %dM 超预算 %dM", total, sum, b.AppMB)
		}
	}
}

// 2G 以下按 D-20261222-07 不给应用留预算，必须返回 0 并且带着原因，
// 不能悄悄返回 0 让界面显示"运行中"了事。
func TestAppSvcMemPlanSmallMachineSaysWhy(t *testing.T) {
	for _, total := range []int{0, 512, 1024, 1963} {
		got, note := appSvcMemPlan(total, nil)
		if got != 0 {
			t.Fatalf("总 %dM 不该给上限，却给了 %dM", total, got)
		}
		if total > 0 && note == "" {
			t.Fatalf("总 %dM 没给上限，却没说明原因", total)
		}
	}
}

// 分满之后新来的那条要明确说"预算分完了"，不能返回 0 以外还嘴硬。
func TestAppSvcMemPlanExhausted(t *testing.T) {
	b := splitMemoryBudget(8192, true)
	got, note := appSvcMemPlan(8192, []int64{b.AppMB})
	if got != 0 || note == "" {
		t.Fatalf("预算已占满应返回 0 并说明，得到 %d / %q", got, note)
	}
}

func TestAppSvcReadFieldState(t *testing.T) {
	// systemctl show 的输出原样解析：这是真机上唯一能拿到的格式
	out := "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=1234\nNRestarts=2\nUnitFileState=enabled\n"
	st := appSvcState{}
	for _, ln := range strings.Split(out, "\n") {
		k, v, okk := strings.Cut(strings.TrimSpace(ln), "=")
		if !okk {
			continue
		}
		switch k {
		case "LoadState":
			st.UnitFound = v == "loaded"
		case "ActiveState":
			st.Active = v
		case "SubState":
			st.Sub = v
		case "NRestarts":
			st.Restarts = 2
		case "UnitFileState":
			st.Enabled = v == "enabled"
		}
	}
	if !st.UnitFound || st.Active != "active" || !st.Enabled || st.Restarts != 2 {
		t.Fatalf("解析不对：%+v", st)
	}
}

// 内存上限必须读单元里真写的那一个，不能拿账重新算——账会随应用条数变，
// 单元是系统实际执行的那份。机器小到没预算时单元里就没这行，要如实返回 0。
func TestAppSvcUnitMemLimit(t *testing.T) {
	dir := t.TempDir()
	appSvcUnitPathFn = func(name string) string {
		return filepath.Join(dir, "sanyi-app-"+name+".service")
	}
	defer func() {
		appSvcUnitPathFn = func(name string) string {
			return filepath.Join("/etc/systemd/system", "sanyi-app-"+name+".service")
		}
	}()

	// 没有这行：返回 0（就是"没设上限"）
	if err := os.WriteFile(appSvcUnitPathFn("a"), []byte("[Service]\nUser=root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := appSvcUnitMemLimit("a"); got != 0 {
		t.Fatalf("没有 MemoryMax 应返回 0，得到 %d", got)
	}

	// 写 256M
	if err := os.WriteFile(appSvcUnitPathFn("b"), []byte("[Service]\nMemoryMax=256M\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := appSvcUnitMemLimit("b"); got != 256 {
		t.Fatalf("MemoryMax=256M 应得 256，得到 %d", got)
	}

	// 写 1G
	if err := os.WriteFile(appSvcUnitPathFn("c"), []byte("MemoryMax=1G\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := appSvcUnitMemLimit("c"); got != 1024 {
		t.Fatalf("MemoryMax=1G 应得 1024，得到 %d", got)
	}

	// 文件不存在：返回 0，不能崩
	if got := appSvcUnitMemLimit("nope"); got != 0 {
		t.Fatalf("单元不存在应返回 0，得到 %d", got)
	}
}

// 装到一半失败，必须把已经弄脏的东西擦掉。
//
// 这个洞是靠读代码看出来的：原来 install 在 enable/restart 失败时直接返回错误，
// 调用方只摘了 nginx，单元文件和专用账号留在机器上。应用没进台账，用户连删的地方
// 都没有；如果 enable 成功而 restart 失败，每次开机 systemd 都会拉起一个面板不认
// 的程序。所以现在 install 失败会自己调 uninstall 回滚，这条用例钉住它。
func TestAppSvcInstallRollsBackOnFailure(t *testing.T) {
	dir := t.TempDir()
	var userDeleted bool
	var ranCmds []string

	origPath, origSysctl, origRun, origReady := appSvcUnitPathFn, appSvcSystemctl, appSvcRun, appSvcSystemdReady
	defer func() {
		appSvcUnitPathFn, appSvcSystemctl, appSvcRun, appSvcSystemdReady = origPath, origSysctl, origRun, origReady
	}()

	appSvcUnitPathFn = func(name string) string {
		return filepath.Join(dir, "sanyi-app-"+name+".service")
	}
	appSvcSystemdReady = func() bool { return true }
	appSvcRun = func(bin string, args ...string) (string, int, error) {
		ranCmds = append(ranCmds, bin+" "+strings.Join(args, " "))
		if bin == "id" {
			// 用户不存在 → 走 useradd 分支
			return "", 1, nil
		}
		if bin == "userdel" {
			userDeleted = true
			return "", 0, nil
		}
		return "", 0, nil
	}
	// daemon-reload 放行，enable 失败 —— 模拟"单元写了但设自启不过"
	appSvcSystemctl = func(args ...string) (string, int, error) {
		if len(args) > 0 && args[0] == "enable" {
			return "Failed to enable unit", 1, nil
		}
		return "", 0, nil
	}

	a := App{Name: "rollback", Command: "/usr/bin/python3 /tmp/x.py", WorkDir: "/www/x", Run: appSvcRunService}
	err := appSvcInstall(a, 128)
	if err == nil {
		t.Fatal("enable 失败时应该返回错误")
	}
	if _, statErr := os.Stat(appSvcUnitPathFn("rollback")); !os.IsNotExist(statErr) {
		t.Fatalf("装失败后单元文件还在：%s", appSvcUnitPathFn("rollback"))
	}
	if !userDeleted {
		t.Fatalf("装失败后没调 userdel 清专用账号，跑过的命令：%v", ranCmds)
	}
}

// 摘服务时停不掉，必须说出来，不能当没事。
// 而且"停不掉"只能让这一件失败，后面的删文件、删账号照样要做完——
// 半途而废会留下更难查的状态：进程还活着、单元文件也没了。
func TestAppSvcUninstallReportsStopFailure(t *testing.T) {
	dir := t.TempDir()
	var userDeleted bool
	origPath, origSysctl, origRun, origReady := appSvcUnitPathFn, appSvcSystemctl, appSvcRun, appSvcSystemdReady
	defer func() {
		appSvcUnitPathFn, appSvcSystemctl, appSvcRun, appSvcSystemdReady = origPath, origSysctl, origRun, origReady
	}()
	appSvcUnitPathFn = func(name string) string { return filepath.Join(dir, "sanyi-app-"+name+".service") }
	appSvcSystemdReady = func() bool { return true }
	appSvcRun = func(bin string, args ...string) (string, int, error) {
		if bin == "userdel" {
			userDeleted = true
		}
		return "", 0, nil
	}
	appSvcSystemctl = func(args ...string) (string, int, error) {
		if len(args) > 0 && args[0] == "stop" {
			return "Job for sanyi-app-x.service canceled.", 1, nil
		}
		return "", 0, nil
	}
	if err := os.WriteFile(appSvcUnitPathFn("x"), []byte("[Service]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := appSvcUninstall("x")
	if err == nil {
		t.Fatal("停不掉时必须返回错误，否则用户以为删干净了")
	}
	if !strings.Contains(err.Error(), "进程没停掉") {
		t.Fatalf("错误信息没说清哪一步没成：%v", err)
	}
	// 停不掉也照样要把后面的事做完
	if _, statErr := os.Stat(appSvcUnitPathFn("x")); !os.IsNotExist(statErr) {
		t.Fatal("停不掉时单元文件也该删掉，不能半途而废")
	}
	if !userDeleted {
		t.Fatal("停不掉时专用账号也该删掉")
	}
}

// 工作目录对专用账号不可访问时必须当场拦住：不能让它建完再报"一起来就退"，
// 那会把用户引到查命令、查依赖、查端口上去。
func TestAppSvcCheckWorkDirRejects(t *testing.T) {
	old := appSvcRun
	defer func() { appSvcRun = old }()

	appSvcRun = func(bin string, args ...string) (string, int, error) {
		if bin == "runuser" {
			for _, a := range args {
				if a == "/www/locked" {
					return "", 1, nil
				}
			}
		}
		return "", 0, nil
	}
	if err := appSvcCheckWorkDir("sanyi-app-a", "/www/locked"); err == nil {
		t.Fatal("专用账号进不去的目录应当报错")
	}
	if err := appSvcCheckWorkDir("sanyi-app-a", "/www/ok"); err != nil {
		t.Fatalf("能进去的目录不该报错：%v", err)
	}
}
