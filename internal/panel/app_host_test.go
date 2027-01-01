package panel

// 应用托管（一期：反代纳管）的测试。
//
// 盯的四件事：
//   1. 后端地址只认本机回环，端口不许撞面板/80/443（守住"不是匿名代理"这条线）
//   2. 域名撞车要当场拒，不留"两份配置抢同一个 server_name"的烂摊子
//   3. 建之前先发配置、发成功才记台账；删的时候先摘配置再删记录（顺序反了会留野配置）
//   4. 启动自检能把台账里丢掉的反代配置补回来（一期验收那条"重生成后反代还在"）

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
