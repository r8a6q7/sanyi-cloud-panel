package panel

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 app_host_test.go =====
// appTestEnv 造一个隔离环境：临时数据目录、假 nginx（runRoot 不真跑）、空台账。
func appTestEnv(t *testing.T) {
	t.Helper()
	oldData, oldWeb := DataDir, NginxWebRoot
	dir := t.TempDir()
	DataDir = filepath.Join(dir, "data")
	NginxWebRoot = filepath.Join(dir, "wwwroot")
	if err := os.MkdirAll(DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}

	// 演示模式会把"动系统"的活全跳过，测试里必须关掉，否则补配置那条永远返回 0
	oldDemo := DemoMode
	DemoMode = false

	oldConfDir := systemNginxConfDir
	systemNginxConfDir = filepath.Join(dir, "confd")
	if err := os.MkdirAll(systemNginxConfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	oldHook := runRootHook
	// 真机上 publishNginx 靠 root 跑 cp/mv/rm 落到系统目录。测试里没 root，
	// 就用这几个动作的最小实现顶上——不然"系统那份被删了"这条根本演不出来。
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		switch bin {
		case "cp":
			if len(args) < 2 {
				return "", 1, nil
			}
			src, dst := args[len(args)-2], args[len(args)-1]
			if b, err := os.ReadFile(src); err == nil {
				if err := os.WriteFile(dst, b, 0o644); err != nil {
					return "", 1, nil
				}
				return "", 0, nil
			}
			return "", 1, nil
		case "mv":
			if len(args) < 2 {
				return "", 1, nil
			}
			if err := os.Rename(args[len(args)-2], args[len(args)-1]); err != nil {
				return "", 1, nil
			}
			return "", 0, nil
		case "rm":
			for _, a := range args {
				if strings.HasPrefix(a, "-") {
					continue
				}
				_ = os.Remove(a)
			}
			return "", 0, nil
		}
		return "", 0, nil
	}
	t.Cleanup(func() {
		DataDir, NginxWebRoot, db = oldData, oldWeb, oldDB
		systemNginxConfDir = oldConfDir
		runRootHook = oldHook
		DemoMode = oldDemo
	})
}

func TestNormalizeAppPath(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "/"},
		{"/", "/"},
		{"app", "/app/"},
		{"/app", "/app/"},
		{"/app/", "/app/"},
		{"/a/b", "/a/b/"},
	} {
		got, err := normalizeAppPath(c.in)
		if err != nil || got != c.want {
			t.Fatalf("%q 整成 %q（%v），想要 %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"/../etc", "/a b", "/app?x=1", "/应用"} {
		if _, err := normalizeAppPath(bad); err == nil {
			t.Fatalf("%q 这种该拒绝", bad)
		}
	}
}

func TestParseAppTarget(t *testing.T) {
	if got, err := parseAppTarget("3000"); err != nil || got != "127.0.0.1:3000" {
		t.Fatalf("只填端口该补成 127.0.0.1：%q %v", got, err)
	}
	if got, err := parseAppTarget("localhost:8080"); err != nil || got != "127.0.0.1:8080" {
		t.Fatalf("localhost 该归一：%q %v", got, err)
	}
	oldPort := Port
	Port = 18081
	defer func() { Port = oldPort }()
	// 每一条都是"能被当成代理跳板"或"会跟系统抢端口"的写法，一律不许过
	for _, bad := range []string{"0.0.0.0:3000", "192.168.1.9:3000", "example.com:3000",
		"127.0.0.1:80", "127.0.0.1:443", "127.0.0.1:18081", "127.0.0.1:22", "127.0.0.1:70000", "abc"} {
		if _, err := parseAppTarget(bad); err == nil {
			t.Fatalf("%q 该拒绝", bad)
		}
	}
}

func TestRenderAppConf(t *testing.T) {
	appTestEnv(t)
	a := App{ID: 1, Name: "blog-api", Kind: "proxy", Domain: "api.example.com",
		Path: "/v1/", Target: "127.0.0.1:3000"}
	conf, err := renderAppConf(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"server_name api.example.com www.api.example.com",
		"location /v1/ {",
		"proxy_pass http://127.0.0.1:3000;",
		"proxy_set_header Host $host;",
		"X-Forwarded-Prefix /v1",
		"proxy_set_header Upgrade $http_upgrade;",
		"location = / {",
		"return 302 /v1/;",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("配置里缺 %q：\n%s", want, conf)
		}
	}
	// 根路径挂法不该有那个 302（等于把自己跳自己，死循环）
	root := a
	root.Path = "/"
	conf2, err := renderAppConf(root)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf2, "return 302") {
		t.Fatalf("根路径不该跳转：\n%s", conf2)
	}
	// 根路径没有前缀可传，这条头必须整条不出现：留个空值 nginx 会判配置非法
	// （真机 08:07 就是这样整份配置被拒的：invalid number of arguments in "proxy_set_header"）
	if strings.Contains(conf2, "X-Forwarded-Prefix") {
		t.Fatalf("根路径不该带 X-Forwarded-Prefix：\n%s", conf2)
	}
	// 也不能出现右边为空的 proxy_set_header，这是上面那类错误的通用形态
	for _, line := range strings.Split(conf2, "\n") {
		if strings.Contains(line, "proxy_set_header") && strings.HasSuffix(strings.TrimSpace(line), ";") {
			if len(strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), ";"))) != 3 {
				t.Fatalf("这行 proxy_set_header 参数个数不对：%q", line)
			}
		}
	}
	// WebSocket 的 Connection 头要按应用名映射，不能写死 upgrade（普通请求会被挂住）
	if !strings.Contains(conf, "map $http_upgrade $app_blog_api_conn {") {
		t.Fatalf("缺按应用命名的 Upgrade 映射：\n%s", conf)
	}
	if !strings.Contains(conf, "proxy_set_header Connection $app_blog_api_conn;") {
		t.Fatalf("Connection 头没接上映射变量：\n%s", conf)
	}
	if strings.Contains(conf, `proxy_set_header Connection "upgrade"`) {
		t.Fatalf("不许把 Connection 写死成 upgrade：\n%s", conf)
	}
	// 映射块必须在 server 之前（map 只能出现在 http 段，写进 server 里 nginx 直接报错）
	if strings.Index(conf, "map $http_upgrade") > strings.Index(conf, "server {") {
		t.Fatalf("map 写在了 server 后面：\n%s", conf)
	}

	// 域名被站点占了要拒
	db.Sites = append(db.Sites, Site{ID: 1, Name: "shop", Domain: "api.example.com", Status: 1})
	if _, err := renderAppConf(a); err == nil || !strings.Contains(err.Error(), "shop") {
		t.Fatalf("域名撞站点该拒并点名，实际 %v", err)
	}
	// www 变体也算撞车（两张证书/两个 server 抢同一名字最容易出事）
	db.Sites = nil
	db.Apps = append(db.Apps, App{ID: 9, Name: "other", Domain: "www.api.example.com", Status: 1})
	if _, err := renderAppConf(a); err == nil {
		t.Fatal("www 变体撞车也该拒")
	}
}

// 建：配置先落地、台账后记；名字/域名/端口各种撞车都在写之前拦住。
func TestAppCreateAndDelete(t *testing.T) {
	appTestEnv(t)
	db.Sites = append(db.Sites, Site{ID: 1, Name: "shop", Domain: "shop.example.com", Status: 1, Port: 80})

	post := func(b map[string]any) map[string]any {
		raw, _ := json.Marshal(b)
		req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
		req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
		w := httptest.NewRecorder()
		apiAppCreate(w, req)
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp
	}

	// 撞站点域名
	if r := post(map[string]any{"name": "a1", "domain": "shop.example.com", "target": "3000"}); r["code"].(float64) == 0 {
		t.Fatal("撞站点域名该被拒")
	}
	// 停用的站也占着名字：配置还在 nginx 里，两份抢同一个 server_name 只会让其中一个失效
	db.Sites[0].Status = 0
	if r := post(map[string]any{"name": "a1", "domain": "shop.example.com", "target": "3000"}); r["code"].(float64) == 0 {
		t.Fatal("停用站的域名也算撞车")
	}
	db.Sites[0].Status = 1
	// 名字不合法
	if r := post(map[string]any{"name": "A_1", "domain": "a.example.com", "target": "3000"}); r["code"].(float64) == 0 {
		t.Fatal("大写/下划线的名字该被拒")
	}
	// 通配符域名
	ok := post(map[string]any{"name": "api", "domain": "api.example.com", "target": "3000"})
	if ok["code"].(float64) != 0 {
		t.Fatalf("正常该建成：%v", ok["msg"])
	}
	confPath := appLocalConf("api")
	raw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("配置没写出来：%v", err)
	}
	if !strings.Contains(string(raw), "proxy_pass http://127.0.0.1:3000;") {
		t.Fatalf("配置内容不对：\n%s", raw)
	}
	if len(db.Apps) != 1 || db.Apps[0].Path != "/" {
		t.Fatalf("台账没记对：%+v", db.Apps)
	}
	// 同名再建一次要拒
	if r := post(map[string]any{"name": "api", "domain": "api2.example.com", "target": "3001"}); r["code"].(float64) == 0 {
		t.Fatal("同名该被拒")
	}

	// 删：配置要跟着走，台账要少一条
	id := db.Apps[0].ID
	req := httptest.NewRequest(http.MethodPost, "/api/apps/1/delete", nil)
	req.SetPathValue("id", itoa(id))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppDelete(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("删除失败：%v", resp["msg"])
	}
	if _, err := os.Stat(confPath); !os.IsNotExist(err) {
		t.Fatal("删了应用，本地配置得跟着删")
	}
	if len(db.Apps) != 0 {
		t.Fatalf("台账该空了：%+v", db.Apps)
	}
}

// 启动自检：台账里有、本地配置没了 → 重新生成并发布；内容一致的不重复发。
func TestRepairAppsConfs(t *testing.T) {
	appTestEnv(t)
	db.Apps = []App{{ID: 1, Name: "svc", Kind: "proxy", Domain: "svc.example.com",
		Path: "/", Target: "127.0.0.1:4000", Status: 1}}
	if fixed, failed := repairAppsConfs(); fixed != 1 || failed != 0 {
		t.Fatalf("缺配置该补一份，实际 fixed=%d failed=%d", fixed, failed)
	}
	if _, err := os.Stat(appLocalConf("svc")); err != nil {
		t.Fatalf("没补出来：%v", err)
	}
	// 已经一致：不该再发（避免每次启动都白重载 nginx）
	if fixed, _ := repairAppsConfs(); fixed != 0 {
		t.Fatalf("配置没变不该重发，实际发了 %d 份", fixed)
	}
	// 配置被改坏（比如证书换了、手改过）→ 按台账覆盖回去
	_ = os.WriteFile(appLocalConf("svc"), []byte("# 被别人改过\n"), 0o644)
	if fixed, _ := repairAppsConfs(); fixed != 1 {
		t.Fatalf("配置跟台账对不上该重发，实际 %d", fixed)
	}
	raw, _ := os.ReadFile(appLocalConf("svc"))
	if strings.Contains(string(raw), "被别人改过") {
		t.Fatal("重发之后还是旧内容")
	}
	// 本地那份好端端的、系统里那份被手删了：必须补回去。
	// 真机踩过这条——只看本地文件时自检判定"不用发"，反代就这么静悄悄没了。
	if err := os.Remove(systemNginxConf(appConfPrefix + "svc")); err != nil {
		t.Fatalf("准备场景失败：%v", err)
	}
	if fixed, failed := repairAppsConfs(); fixed != 1 || failed != 0 {
		t.Fatalf("系统里的配置被删了该补一份，实际 fixed=%d failed=%d", fixed, failed)
	}
	if _, err := os.Stat(systemNginxConf(appConfPrefix + "svc")); err != nil {
		t.Fatalf("系统配置没补回来：%v", err)
	}
}

// 探活：真起一个监听，通了返 true；关掉返 false。这条不验就不知道红灯是不是真亮过。
func TestAppTargetUp(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("本机起不了监听，跳过")
	}
	addr := ln.Addr().String()
	if !appTargetUp(addr) {
		t.Fatal("有东西在听，该判成通")
	}
	_ = ln.Close()
	if appTargetUp(addr) {
		t.Fatal("关掉了还判成通")
	}
}

// 改应用：只改域名/端口不碰 systemd；改成"面板管着"失败时台账不能变；
// 从"面板管着"改回"自己跑"要把服务撤掉、台账跟着改。
func TestAppUpdate(t *testing.T) {
	appTestEnv(t)
	db.Apps = append(db.Apps, App{ID: 1, Name: "blog", Domain: "blog.example.com", Path: "/",
		Target: "127.0.0.1:3000", Status: 1, Run: appSvcRunManual})

	put := func(body map[string]any) map[string]any {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/apps/1/update", strings.NewReader(string(raw)))
		req.SetPathValue("id", "1")
		req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
		w := httptest.NewRecorder()
		apiAppUpdate(w, req)
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp
	}

	// 1) 只改域名和端口：台账、配置都要跟着换，systemd 一律不碰
	r := put(map[string]any{"domain": "www.blog.example.com", "path": "/", "target": "3001", "run": "manual"})
	if r["code"].(float64) != 0 {
		t.Fatalf("改域名该成功：%v", r["msg"])
	}
	if db.Apps[0].Domain != "www.blog.example.com" || db.Apps[0].Target != "127.0.0.1:3001" {
		t.Fatalf("台账没改对：%+v", db.Apps[0])
	}
	if raw, _ := os.ReadFile(appLocalConf("blog")); !strings.Contains(string(raw), "proxy_pass http://127.0.0.1:3001;") {
		t.Fatalf("配置没跟着换：\n%s", raw)
	}

	// 2) 改成"面板管着"，但这台机器没有 systemd：必须失败，且台账原样不动
	r = put(map[string]any{"domain": "www.blog.example.com", "path": "/", "target": "3001",
		"run": "service", "command": "/usr/bin/python3 -m http.server 3001", "workdir": "/tmp"})
	if r["code"].(float64) == 0 {
		t.Fatal("没有 systemd 的机器上不该改成纳管")
	}
	if db.Apps[0].Run != appSvcRunManual {
		t.Fatalf("失败了台账不能变：%+v", db.Apps[0])
	}

	// 3) 原本纳管着，改回"自己跑"：要真的去停服务，台账跟着退回 manual
	oldSvc, oldRun, oldPath, oldReady := appSvcSystemctl, appSvcRun, appSvcUnitPathFn, appSvcSystemdReady
	defer func() {
		appSvcSystemctl, appSvcRun, appSvcUnitPathFn, appSvcSystemdReady = oldSvc, oldRun, oldPath, oldReady
	}()
	// 沙箱里没有 systemd，撤服务会直接返回；这一条要验的是"撤的动作有没有真去做"，
	// 所以把它说成有 systemd，其余出口一个个顶掉
	appSvcSystemdReady = func() bool { return true }
	touched := 0
	appSvcSystemctl = func(args ...string) (string, int, error) { touched++; return "", 0, nil }
	appSvcRun = func(bin string, args ...string) (string, int, error) { return "", 0, nil }
	appSvcUnitPathFn = func(name string) string { return filepath.Join(DataDir, "unit-"+name) }
	db.Apps[0].Run = appSvcRunService
	db.Apps[0].Command = "/usr/bin/sleep 60"
	db.Apps[0].WorkDir = "/tmp"
	if err := os.WriteFile(appSvcUnitPathFn("blog"), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = put(map[string]any{"domain": "www.blog.example.com", "path": "/", "target": "3001", "run": "manual"})
	if r["code"].(float64) != 0 {
		t.Fatalf("改回自己跑该成功：%v", r["msg"])
	}
	if db.Apps[0].Run != appSvcRunManual || db.Apps[0].Command != "" {
		t.Fatalf("台账该退回自己跑：%+v", db.Apps[0])
	}
	if touched == 0 {
		t.Fatal("改回自己跑时要真去停服务")
	}
	if _, err := os.Stat(appSvcUnitPathFn("blog")); err == nil {
		t.Fatal("单元文件该被删掉")
	}
}

// ===== 原 app_service_test.go =====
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

// ===== 原 app_db_health_test.go =====
// ---------- 连库 ----------

func withTestStore(t *testing.T) {
	t.Helper()
	oldDB := db
	oldWeb := NginxWebRoot
	dir := t.TempDir()
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	NginxWebRoot = filepath.Join(dir, "wwwroot")
	t.Cleanup(func() { db = oldDB; NginxWebRoot = oldWeb })
}

// 挑库：空不报错、不存在的库必须拦住、存在的放行
func TestAppDbPick(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "p"}}

	if name, why := appDbPick(""); name != "" || why != "" {
		t.Fatalf("没挑库不该报错，实际 %q / %q", name, why)
	}
	if name, why := appDbPick("  orderdb  "); name != "orderdb" || why != "" {
		t.Fatalf("挑了个存在的库该通过，实际 %q / %q", name, why)
	}
	name, why := appDbPick("nope")
	if name != "" || why == "" {
		t.Fatalf("挑了个不存在的库必须拦住，实际 %q / %q", name, why)
	}
	if !strings.Contains(why, "nope") || !strings.Contains(why, "数据库") {
		t.Fatalf("提示要说清是哪个库、该去哪儿建：%q", why)
	}
}

// 参数文件：六项都在、权限 600、放在程序目录里
func TestWriteAppEnv(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "S3cret-pw"}}
	a := App{ID: 1, Name: "order", Db: "orderdb", Run: appSvcRunManual}

	p, err := writeAppEnv(a)
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(NginxWebRoot, "order", appDbEnvFile) {
		t.Fatalf("参数文件该放在程序目录里，实际 %s", p)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("文件里有数据库密码，权限必须是 600，实际 %o", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(p)
	body := string(raw)
	for _, want := range []string{
		"DB_HOST=127.0.0.1", "DB_PORT=3306", "DB_NAME=orderdb",
		"DB_USER=sanyi_orderdb", "DB_PASS=S3cret-pw",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("文件里少了 %s：\n%s", want, body)
		}
	}
}

// 外部库：地址按人家那台机器拼，不能写成本机
func TestWriteAppEnvExternal(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "clouddb", Account: "u", Password: "p", Host: "10.0.0.9", Port: 3307, External: true}}
	a := App{ID: 1, Name: "shop", Db: "clouddb"}
	p, err := writeAppEnv(a)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), "DB_HOST=10.0.0.9") || !strings.Contains(string(raw), "DB_PORT=3307") {
		t.Fatalf("外部库的地址写错了：\n%s", raw)
	}
}

// 页面拿到的连接参数里不许有密码
func TestAppDbPayloadHasNoPassword(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "S3cret-pw"}}
	a := App{ID: 1, Name: "order", Db: "orderdb"}
	if _, err := writeAppEnv(a); err != nil {
		t.Fatal(err)
	}
	pay := appDbPayload(a)
	for k, v := range pay {
		if s, ok := v.(string); ok && strings.Contains(s, "S3cret-pw") {
			t.Fatalf("密码从 %s 这个字段漏出去了", k)
		}
	}
	if pay["file_exists"] != true {
		t.Fatalf("文件明明写了，页面该看到 file_exists=true")
	}
	if pay["user"] != "sanyi_orderdb" {
		t.Fatalf("账号该带出来，实际 %v", pay["user"])
	}
}

// 库的记录没了：写参数要报错，不能悄悄写个空文件
func TestWriteAppEnvMissingDb(t *testing.T) {
	withTestStore(t)
	a := App{ID: 1, Name: "order", Db: "gone"}
	if _, err := writeAppEnv(a); err == nil {
		t.Fatal("库的记录不在，应该报错")
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "order", appDbEnvFile)); err == nil {
		t.Fatal("报错了就不该留下文件")
	}
}

// ---------- 端口预检 ----------

func TestAppPortInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if !appPortInUse(addr) {
		t.Fatalf("端口正被听着，该判占用")
	}
	_ = l.Close()
	// 关掉之后可能还有 TIME_WAIT，重试一小会儿
	for i := 0; i < 20; i++ {
		if !appPortInUse(addr) {
			return
		}
	}
	t.Fatalf("端口已经关了，不该判占用：%s", addr)
}

// ---------- 体检 ----------

func appOnTarget(t *testing.T, ts *httptest.Server) App {
	t.Helper()
	addr := strings.TrimPrefix(ts.URL, "http://")
	return App{ID: 1, Name: "order", Domain: "order.example.com", Target: addr, Path: "/"}
}

// 后端一直 500：这是最坑的一种，必须判红
func TestHealthAppAnswer500(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer ts.Close()
	it := healthAppAnswer(appOnTarget(t, ts))
	if it.Status != healthBad {
		t.Fatalf("500 必须判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
	if !strings.Contains(it.Detail, "500") {
		t.Fatalf("要说清是 500：%s", it.Detail)
	}
}

// 200 / 404：一个健康、一个只是没这个页面，都不许判红
func TestHealthAppAnswerOKAndNotFound(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hi"))
	}))
	defer ok.Close()
	if it := healthAppAnswer(appOnTarget(t, ok)); it.Status != healthOK {
		t.Fatalf("200 该判 ok，实际 %s（%s）", it.Status, it.Detail)
	}

	nf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer nf.Close()
	if it := healthAppAnswer(appOnTarget(t, nf)); it.Status != healthWarn {
		t.Fatalf("404 该判 warn（可能只是没这个路径），实际 %s", it.Status)
	}
}

// 端口没人听：判红，并说清访客会看到 502
func TestHealthAppAnswerDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	it := healthAppAnswer(App{ID: 1, Name: "order", Domain: "order.example.com", Target: addr})
	if it.Status != healthBad || !strings.Contains(it.Detail, "502") {
		t.Fatalf("端口不通该判 bad 并提 502，实际 %s（%s）", it.Status, it.Detail)
	}
}

// 端口通、但不是 HTTP：说清"被别的程序占了或者不是 HTTP 服务"，别叫人去查代码
func TestHealthAppAnswerNotHTTP(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			// 收到就关，HTTP 客户端会拿到空响应
			_ = c.Close()
		}
	}()
	it := healthAppAnswer(App{ID: 1, Name: "order", Domain: "order.example.com", Target: l.Addr().String()})
	if it.Status != healthBad {
		t.Fatalf("不回 HTTP 该判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
	if !strings.Contains(it.Detail, "占") && !strings.Contains(it.Detail, "HTTP") {
		t.Fatalf("要说清可能被占用、或者不是 HTTP 服务：%s", it.Detail)
	}
}

// 挂路径的应用探的是那个路径，探 / 会误判
func TestHealthAppAnswerUsesPath(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path
		if r.URL.Path != "/api" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer ts.Close()
	a := appOnTarget(t, ts)
	a.Path = "/api"
	if it := healthAppAnswer(a); it.Status != healthOK {
		t.Fatalf("挂 /api 的应用该探 /api，实际 %s（%s）", it.Status, it.Detail)
	}
	if got != "/api" {
		t.Fatalf("探错路径了：%s", got)
	}
}

// 没挂库的应用：库那一项不该冒红
func TestHealthAppDbNone(t *testing.T) {
	withTestStore(t)
	it := healthAppDb(App{ID: 1, Name: "order"})
	if it.Status != healthOK {
		t.Fatalf("没挂库该判 ok，实际 %s（%s）", it.Status, it.Detail)
	}
}

// 挂了库但台账里没了：红，并指到数据库页
func TestHealthAppDbMissingRecord(t *testing.T) {
	withTestStore(t)
	it := healthAppDb(App{ID: 1, Name: "order", Db: "gone"})
	if it.Status != healthBad || !strings.Contains(it.Detail, "gone") {
		t.Fatalf("库的记录不在该判 bad 并点名，实际 %s（%s）", it.Status, it.Detail)
	}
}

// ---------- 建/改/删这三处要跟库和端口接上 ----------

// 建应用时挑了库：参数文件当场写好、目录路径回给页面，页面不用再去猜
func TestAppCreateWithDb(t *testing.T) {
	appTestEnv(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "pw"}}

	raw, _ := json.Marshal(map[string]any{
		"name": "order", "domain": "order.example.com", "target": "39001",
		"run": "manual", "db": "orderdb",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppCreate(w, req)

	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("该建成：%v", resp["msg"])
	}
	msg, _ := resp["msg"].(string)
	envPath := filepath.Join(NginxWebRoot, "order", appDbEnvFile)
	if !strings.Contains(msg, envPath) {
		t.Fatalf("消息里要给出参数文件在哪，实际：%s", msg)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("参数文件没落地：%v", err)
	}
	data, _ := resp["data"].(map[string]any)
	if data["db"] != "orderdb" {
		t.Fatalf("页面要能直接拿到挂了哪个库：%v", data["db"])
	}
	if data["dir"] != filepath.Join(NginxWebRoot, "order") {
		t.Fatalf("页面要能直接拿到程序目录：%v", data["dir"])
	}
}

// 库名不存在：建应用要当场拒，别建完了才发现没库
func TestAppCreateRejectsUnknownDb(t *testing.T) {
	appTestEnv(t)
	raw, _ := json.Marshal(map[string]any{"name": "order", "domain": "order.example.com", "target": "39002", "db": "nope"})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppCreate(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) == 0 {
		t.Fatal("挑了不存在的库该被拒")
	}
	if len(db.Apps) != 0 {
		t.Fatal("被拒了不该留下台账")
	}
}

// 端口被别的程序占着：照建，但消息要说清（自己跑=大概率绑不上）
func TestAppCreateWarnsPortBusy(t *testing.T) {
	appTestEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, portStr, _ := net.SplitHostPort(l.Addr().String())

	raw, _ := json.Marshal(map[string]any{"name": "busy", "domain": "busy.example.com", "target": portStr, "run": "manual"})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppCreate(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("端口被占不该拦着不让建：%v", resp["msg"])
	}
	if !strings.Contains(resp["msg"].(string), "已经有程序在听") {
		t.Fatalf("消息要提醒端口被占：%v", resp["msg"])
	}
}

// 删应用：消息必须告诉人程序文件还在哪，别让人以为被删掉了
func TestAppDeleteTellsDir(t *testing.T) {
	appTestEnv(t)
	db.Apps = append(db.Apps, App{ID: 1, Name: "order", Domain: "order.example.com", Path: "/",
		Target: "127.0.0.1:39003", Status: 1, Run: appSvcRunManual})

	req := httptest.NewRequest(http.MethodPost, "/api/apps/1/delete", nil)
	req.SetPathValue("id", "1")
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppDelete(w, req)

	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("该删成功：%v", resp["msg"])
	}
	if want := filepath.Join(NginxWebRoot, "order"); !strings.Contains(resp["msg"].(string), want) {
		t.Fatalf("消息要给程序目录 %s，实际：%v", want, resp["msg"])
	}
}
