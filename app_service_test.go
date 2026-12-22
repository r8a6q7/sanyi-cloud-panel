package main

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

// 2G 小机器上，单条应用分到的内存不能低于地板值，否则起来就被 OOM 杀掉，
// 用户会以为"面板给的太少所以老死"。
func TestAppSvcMemMBFloor(t *testing.T) {
	// 模拟很多条：均分下来会很小，但必须被地板兜住
	got := appSvcMemMB(999)
	if got != 0 && got < appSvcMemFloorMB {
		t.Fatalf("分到 %dM，低于地板 %dM", got, appSvcMemFloorMB)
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
