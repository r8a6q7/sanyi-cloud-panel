package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setupSlotEnv 把"系统主配置 / conf.d / 面板数据目录"三处都指到临时目录，
// 这样判"80 默认位归谁"的逻辑可以在测试里随便摆布，不碰真机。
func setupSlotEnv(t *testing.T) (mainConf, confDir string) {
	t.Helper()
	base := t.TempDir()
	mainConf = filepath.Join(base, "nginx.conf")
	confDir = filepath.Join(base, "conf.d")
	dataDir := filepath.Join(base, "data")
	for _, d := range []string{confDir, filepath.Join(dataDir, "nginx")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldMain, oldDir, oldData, oldDemo := systemNginxMainConf, systemNginxConfDir, DataDir, DemoMode
	systemNginxMainConf, systemNginxConfDir, DataDir = mainConf, confDir, dataDir
	// go test 跑在普通权限下，detectDemo 会把 DemoMode 判成 true 而跳过所有 nginx 逻辑；
	// 这几条测的正是那段逻辑，先按"真机模式"摆好。
	DemoMode = false
	t.Cleanup(func() {
		systemNginxMainConf, systemNginxConfDir, DataDir = oldMain, oldDir, oldData
		DemoMode = oldDemo
	})
	return mainConf, confDir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 主配置里有 default_server：占位者要指名道姓报出来，话说清"怎么办"。
func TestDefaultSlotConflictNamesMainConf(t *testing.T) {
	mainConf, _ := setupSlotEnv(t)
	writeFile(t, mainConf, "http {\n  server {\n    listen 80 default_server;\n    server_name _;\n  }\n}\n")

	if got := defaultSlotHolder(); got != mainConf {
		t.Fatalf("占位文件应为主配置，实际 %q", got)
	}
	msg := defaultSlotConflict("", 80, "shop")
	for _, want := range []string{mainConf, "默认位", "①", "②", "③"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("提示里缺 %q：%s", want, msg)
		}
	}
}

// 别人的站点配置占着（另装的面板、手工写的）：同样要拦。
func TestDefaultSlotConflictNamesForeignConf(t *testing.T) {
	_, confDir := setupSlotEnv(t)
	foreign := filepath.Join(confDir, "demo1.conf")
	writeFile(t, foreign, "server {\n    listen 80 default_server;\n    server_name _;\n}\n")

	if got := defaultSlotHolder(); got != foreign {
		t.Fatalf("占位文件应为 %s，实际 %q", foreign, got)
	}
	if msg := defaultSlotConflict("", 80, "shop"); !strings.Contains(msg, foreign) {
		t.Fatalf("提示没点名占位文件：%s", msg)
	}
}

// 面板自己的兜底页和面板自己发布的站点配置，都不算"别人占了位子"。
func TestDefaultSlotHolderSkipsPanelOwnFiles(t *testing.T) {
	_, confDir := setupSlotEnv(t)
	writeFile(t, filepath.Join(confDir, systemNginxPrefix+defaultConfName+".conf"),
		"server {\n    listen 80 default_server;\n}\n")
	if got := defaultSlotHolder(); got != "" {
		t.Fatalf("面板兜底页不该算占位，实际 %q", got)
	}

	// 面板管的站点配置：conf.d 里有，本地目录也有同名的一份。
	// 给用户看的判定（foreign）要跳过它；判兜底让位的那条（default）不能跳——
	// 那种场合保守一点，宁可让位，否则两份 default_server 一撞整机站全发不出去。
	siteConf := filepath.Join(confDir, "mysite.conf")
	writeFile(t, siteConf, "server {\n    listen 80 default_server;\n}\n")
	writeFile(t, filepath.Join(nginxConfDir(), "mysite.conf"), "server {\n    listen 80 default_server;\n}\n")
	if got := foreignDefaultSlotHolder(); got != "" {
		t.Fatalf("面板自己的站点配置不该算「被别人占了」，实际 %q", got)
	}
	if got := defaultSlotHolder(); got != siteConf {
		t.Fatalf("判兜底让位时不能跳过面板自己的站点配置，实际 %q", got)
	}
	// 改自己时（foreign 口径）也该是空，不能凭空报一句"被自己占了"
	withTestDB(t, func() {
		db.Sites = []Site{{ID: 1, Name: "mysite", Port: 80, Status: 1}}
		if msg := defaultSlotConflict("", 80, "mysite"); msg != "" {
			t.Fatalf("改自己时不该报冲突：%s", msg)
		}
	})

	// 本地那份没了（不是面板发的），两个口径都要算
	if err := os.Remove(filepath.Join(nginxConfDir(), "mysite.conf")); err != nil {
		t.Fatal(err)
	}
	if got := foreignDefaultSlotHolder(); got != siteConf {
		t.Fatalf("本地没有同名配置时应算占位，实际 %q", got)
	}
}

// 占位那份是某个面板给站点生成的：报错里要带上那个站的名字，让人知道是谁在用。
func TestDefaultSlotConflictNamesOwnerSite(t *testing.T) {
	mainConf, confDir := setupSlotEnv(t)
	writeFile(t, mainConf, "server {\n    listen 80;\n}\n")
	gen := filepath.Join(confDir, "demo1.conf")
	writeFile(t, gen, "# 三亿控云生成 - 站点 demo1\nserver {\n    listen 80 default_server;\n    server_name _;\n}\n")

	msg := defaultSlotConflict("", 80, "shop")
	if !strings.Contains(msg, "站点「demo1」") {
		t.Fatalf("报错没说出占位的是哪个站：%s", msg)
	}
	// 带括注的老格式也认
	writeFile(t, gen, "# 三亿控云生成 - 站点 demo1（www 挪到 demo1）\nserver {\n    listen 80 default_server;\n}\n")
	if got := confOwnerSite(gen); got != "demo1" {
		t.Fatalf("带括注的注释没读对：%q", got)
	}
	// 手工写的配置读不出站名，只报文件
	writeFile(t, gen, "server {\n    listen 80 default_server;\n}\n")
	if msg := defaultSlotConflict("", 80, "shop"); strings.Contains(msg, "生成的") {
		t.Fatalf("手工配置不该被说成面板生成的：%s", msg)
	}
}

// 有域名、或者端口不是 80，根本不碰默认位，不该拦。
func TestDefaultSlotConflictIgnoresBoundSites(t *testing.T) {
	mainConf, _ := setupSlotEnv(t)
	writeFile(t, mainConf, "server {\n    listen 80 default_server;\n}\n")

	if msg := defaultSlotConflict("shop.example.com", 80, "shop"); msg != "" {
		t.Fatalf("有域名的站不该被拦：%s", msg)
	}
	if msg := defaultSlotConflict("", 8080, "shop"); msg != "" {
		t.Fatalf("非 80 端口的站不该被拦：%s", msg)
	}
}

// 台账里已经有别的无域名 80 站在用默认位：新站该走独立端口，不报冲突。
func TestDefaultSlotConflictRespectsExistingUnbound80(t *testing.T) {
	mainConf, _ := setupSlotEnv(t)
	writeFile(t, mainConf, "server {\n    listen 80 default_server;\n}\n")

	withTestDB(t, func() {
		db.Sites = []Site{{ID: 1, Name: "old", Port: 80, Status: 1}}
		if msg := defaultSlotConflict("", 80, "new"); msg != "" {
			t.Fatalf("已有无域名 80 站时新站不该报冲突：%s", msg)
		}
		// 但改的就是那个站自己：它要真的占位，就必然跟别人撞，得拦
		if msg := defaultSlotConflict("", 80, "old"); msg == "" {
			t.Fatal("改那个站自己、位子又被别人占着时应当报冲突")
		}
		// 若位子本来就是它自己在占（面板发的配置），就不算冲突。
		// 真机上不可能两处同时占着 default_server（nginx 起不来），主配置要退掉。
		writeFile(t, mainConf, "server {\n    listen 80;\n}\n")
		writeFile(t, filepath.Join(nginxConfDir(), "old.conf"), "server {\n    listen 80 default_server;\n}\n")
		if msg := defaultSlotConflict("", 80, "old"); msg != "" {
			t.Fatalf("位子本来归这个站自己时不该报冲突：%s", msg)
		}
	})
}
