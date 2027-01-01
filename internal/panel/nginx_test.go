package panel

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 nginx_orphan_test.go =====
// 报错必须翻成人话：用户看不懂 "a duplicate default server for 0.0.0.0:80 in ..."，
// 也不知道该动哪个文件。这条测试守着"别把英文原文甩出去"。
func TestExplainNginxErr(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // 必须出现的关键信息
	}{
		{
			"重复默认站",
			`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-mywp.conf:3`,
			"默认位",
		},
		{
			"证书没了",
			`nginx: [emerg] cannot load certificate "/var/lib/sanyi-panel/ssl/x/fullchain.pem": BIO_new_file() failed`,
			"证书",
		},
		{
			"老版本指令",
			`nginx: [emerg] unknown directive "http3" in /etc/nginx/conf.d/a.conf:2`,
			"版本太老",
		},
		{
			"目录不存在",
			`nginx: [emerg] open() "/www/wwwroot/gone/index.html" failed (2: No such file or directory)`,
			"不存在",
		},
		{
			"端口被占",
			`nginx: [emerg] bind() to 0.0.0.0:80 failed (98: Address already in use)`,
			"占",
		},
		{
			"listen 后面写了非端口（别的工具的坏配置）",
			`nginx: [emerg] host not found in "abc" of the "listen" directive in /etc/nginx/conf.d/zz-bad.conf:1`,
			"zz-bad.conf 第 1 行",
		},
	}
	for _, c := range cases {
		got := explainNginxErr(c.in)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s：没翻译到位，想要含 %q，实际 %q", c.name, c.want, got)
		}
		if got == c.in {
			t.Errorf("%s：直接把原文返回了", c.name)
		}
	}
	// 认不出来的也不能是空的、不能是整段日志
	if got := explainNginxErr("nginx: [emerg] something weird\n第二行\n第三行"); strings.Contains(got, "\n") {
		t.Errorf("认不出的错误也只该给一行，实际 %q", got)
	}
}

// 孤儿配置的判断标准：系统目录里的 sanyi-xxx.conf，台账里没有 xxx 这个站。
func TestSiteExistsByName(t *testing.T) {
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = oldDB })
	db.Sites = []Site{{Name: "shop"}, {Name: "Blog"}}
	if !siteExistsByName("shop") {
		t.Error("shop 在台账里，应该判为存在")
	}
	if !siteExistsByName("blog") {
		t.Error("名字大小写不该影响判断")
	}
	if siteExistsByName("mywp") {
		t.Error("mywp 不在台账里，应该判为孤儿")
	}
}

// 应用托管的反代配置也发在 /etc/nginx/conf.d，叫 sanyi-app-<应用名>.conf。
// 以前它会被当成"上一版留下的旧站配置"报出来，用户一清，应用当场 502
// （服务的进程还在跑，反而更难查）。
func TestFindOrphanConfsAppConf(t *testing.T) {
	withTestStore(t)
	dir := t.TempDir()
	old := systemNginxConfDir
	systemNginxConfDir = dir
	t.Cleanup(func() { systemNginxConfDir = old })

	isoWrite(t, filepath.Join(dir, "sanyi-myblog.conf"), "server{}")
	isoWrite(t, filepath.Join(dir, "sanyi-app-shop.conf"), "server{}")
	isoWrite(t, filepath.Join(dir, "sanyi-app-gone.conf"), "server{}")
	isoWrite(t, filepath.Join(dir, "sanyi-default.conf"), "server{}")

	db.Sites = []Site{{ID: 1, Name: "myblog"}}
	db.Apps = []App{{ID: 1, Name: "shop"}}

	got := findOrphanConfs()
	if len(got) != 1 {
		t.Fatalf("只该报应用已经不在了的那一份，实际 %d 条：%+v", len(got), got)
	}
	if got[0].File != "sanyi-app-gone.conf" || got[0].Kind != "app" || got[0].Name != "gone" {
		t.Fatalf("认出来的东西不对：%+v", got[0])
	}

	// 台账里没有的应用配置，清理前再核一次仍然算孤儿；台账里回来的就不算
	req := httptest.NewRequest("GET", "/api/sites/orphans", nil)
	if !orphanStillOrphan(req, got[0]) {
		t.Fatalf("应用不在台账里，该算孤儿")
	}
	db.Apps = append(db.Apps, App{ID: 2, Name: "gone"})
	if orphanStillOrphan(req, got[0]) {
		t.Fatalf("应用回到台账里了，不能再当孤儿清掉")
	}
}

// 站名以 app- 开头的站（app-shop）和叫 shop 的应用，写的是同一个文件
// sanyi-app-shop.conf。野配置扫描必须**先按网站认**：先按应用认的话，
// 一个正在用的站会被报成"应用孤儿"，用户一点清理，站当场打不开。
func TestFindOrphanConfsAppPrefixedSite(t *testing.T) {
	withTestStore(t)
	dir := t.TempDir()
	old := systemNginxConfDir
	systemNginxConfDir = dir
	t.Cleanup(func() { systemNginxConfDir = old })

	isoWrite(t, filepath.Join(dir, "sanyi-app-shop.conf"), "server{}")
	db.Sites = []Site{{ID: 1, Name: "app-shop"}}
	db.Apps = nil

	if got := findOrphanConfs(); len(got) != 0 {
		t.Fatalf("这个文件是叫 app-shop 的站的配置，不该报：%+v", got)
	}
	// 改名前再核一次也不该认成孤儿
	req := httptest.NewRequest("GET", "/api/sites/orphans", nil)
	if orphanStillOrphan(req, orphanConf{Site: "app-shop", Kind: "app", Name: "shop"}) {
		t.Fatalf("站还在台账里，不能当孤儿清掉")
	}
}

// 台账里开着的站、系统里那份配置不在或对不上：网站会 404/502，页面却一切正常。
// 启动自检会补一轮，运行中被删就没人管——所以要有告警。
func TestAlertNginxConfDrift(t *testing.T) {
	withTestStore(t)
	withTempDataDir(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })
	dir := t.TempDir()
	old := systemNginxConfDir
	systemNginxConfDir = dir
	t.Cleanup(func() { systemNginxConfDir = old })

	db.Sites = []Site{{ID: 1, Name: "myblog", Status: 1}, {ID: 2, Name: "offone", Status: 0}}
	// 面板目录里那份都没有（从旧版迁移只搬了台账、建站建到一半）：这种站打开就是空的，
	// 也得报——"配置不在"里就包含这种
	if got := alertNginxConfDrift(); len(got) != 1 {
		t.Fatalf("台账开着、两边都没有配置，该报一条，实际：%+v", got)
	}
	// 把停用站也算上的话不该重复报：停用的那一站不掺和
	db.Sites = []Site{{ID: 1, Name: "myblog", Status: 1}}

	// 面板目录里有、系统目录里没有 → 报
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	isoWrite(t, filepath.Join(nginxConfDir(), "myblog.conf"), "server{listen 80;}")
	if got := alertNginxConfDrift(); len(got) != 1 || got[0].Key != "site:confdrift" {
		t.Fatalf("系统里缺这份，该报一条：%+v", got)
	} else if !strings.Contains(got[0].Detail, "myblog") {
		t.Fatalf("该点名是哪个站：%s", got[0].Detail)
	}

	// 两份一致 → 不报
	isoWrite(t, filepath.Join(dir, "sanyi-myblog.conf"), "server{listen 80;}\n")
	if got := alertNginxConfDrift(); len(got) != 0 {
		t.Fatalf("内容一致时不该报，实际：%+v", got)
	}

	// 内容不一致（系统里还是旧的）→ 报
	isoWrite(t, filepath.Join(dir, "sanyi-myblog.conf"), "server{listen 80;} # 旧")
	if got := alertNginxConfDrift(); len(got) != 1 {
		t.Fatalf("系统里还是旧配置，该报：%+v", got)
	}

	// 停用的站不掺和：它本来就不该发布
	db.Sites = []Site{{ID: 2, Name: "offone", Status: 0}}
	if got := alertNginxConfDrift(); len(got) != 0 {
		t.Fatalf("停用的站不该报，实际：%+v", got)
	}
}

// 出站压缩和兜底页面都是"启动装一次、之后没人管"的东西。悄悄消失时页面照样能开，
// 前者让每个访客多耗两三倍流量，后者把没绑定域名的访问串到别人的站。
func TestAlertPerfAndDefault(t *testing.T) {
	withTestStore(t)
	oldDemo := DemoMode
	DemoMode = false
	old := systemNginxConfDir
	systemNginxConfDir = t.TempDir()
	t.Cleanup(func() {
		DemoMode = oldDemo
		systemNginxConfDir = old
	})

	if _, err := exec.LookPath("nginx"); err != nil {
		t.Skip("这台机器没装 nginx，告警本来就不报")
	}

	got := alertPerfAndDefault()
	keys := map[string]bool{}
	for _, a := range got {
		keys[a.Key] = true
	}
	if !keys["site:perf"] || !keys["site:default"] {
		t.Fatalf("两样都不在，两条都该报，实际：%+v", got)
	}
	for _, a := range got {
		if a.Page != "/sites" {
			t.Fatalf("落点不对：%+v", a)
		}
	}

	// 两样都在（压缩那份含 gzip 指令）→ 不报
	isoWrite(t, filepath.Join(systemNginxConfDir, "sanyi-perf.conf"), "gzip on;")
	isoWrite(t, filepath.Join(systemNginxConfDir, "sanyi-default.conf"), "server{}")
	if got := alertPerfAndDefault(); len(got) != 0 {
		t.Fatalf("都在的时候不该报，实际：%+v", got)
	}

	// 压缩那份在、但内容不是压缩（被别的配置盖成了空壳）→ 报一条，且只报压缩
	isoWrite(t, filepath.Join(systemNginxConfDir, "sanyi-perf.conf"), "# 空")
	got = alertPerfAndDefault()
	if len(got) != 1 || got[0].Key != "site:perf" {
		t.Fatalf("该只报压缩那条，实际：%+v", got)
	}
}

// ===== 原 nginx_rescue_test.go =====
// 面板端口被自己的站点配置占住时，启动阶段要能自己把站点挪开。
// 真机上出过：面板 listen 失败直接退出，用户打开面板一片空白，界面上救不回来。
func TestRescuePanelPortMovesStation(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldSys := systemNginxConfDirFn
		systemNginxConfDirFn = func() string { return t.TempDir() }
		t.Cleanup(func() { systemNginxConfDirFn = oldSys })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return p == Port }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "p0ok")
		s.Port = Port // 台账被改脏成面板端口
		db.Sites = []Site{s}

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "p0ok.conf")
		dirty := "# 三亿控云生成 - 站点 p0ok\nserver {\n    listen " + itoa(Port) + ";\n    server_name _;\n}\n"
		if err := os.WriteFile(local, []byte(dirty), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		if db.Sites[0].Port == Port || db.Sites[0].Port == 0 {
			t.Fatalf("站点还占着面板端口：%d", db.Sites[0].Port)
		}
		raw, err := os.ReadFile(local)
		if err != nil {
			t.Fatalf("本地配置没了：%v", err)
		}
		if strings.Contains(string(raw), "listen "+itoa(Port)+";") {
			t.Fatalf("本地配置还写着面板端口：%s", string(raw))
		}
		if !portsContain(listenPortsOf(string(raw)), db.Sites[0].Port) {
			t.Fatalf("本地配置没改成新端口 %d：%s", db.Sites[0].Port, string(raw))
		}
	})
}

// 台账里根本没有的残留配置，占着面板端口就摘掉。
func TestRescuePanelPortDropsOrphan(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldSys := systemNginxConfDirFn
		systemNginxConfDirFn = func() string { return t.TempDir() }
		t.Cleanup(func() { systemNginxConfDirFn = oldSys })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return p == Port }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "gone.conf")
		dirty := "# 三亿控云生成 - 站点 gone\nserver {\n    listen " + itoa(Port) + ";\n}\n"
		if err := os.WriteFile(local, []byte(dirty), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		if _, err := os.Stat(local); err == nil {
			t.Fatal("台账里没有的站点配置还留着")
		}
	})
}

// 端口没被占时一律不动，免得每次启动都白改一遍配置。
func TestRescuePanelPortNoopWhenFree(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldSys := systemNginxConfDirFn
		systemNginxConfDirFn = func() string { return t.TempDir() }
		t.Cleanup(func() { systemNginxConfDirFn = oldSys })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		s := mkSite(10, 0, "web1")
		s.Port = 80
		db.Sites = []Site{s}

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "web1.conf")
		good := "# 三亿控云生成 - 站点 web1\nserver {\n    listen 80;\n}\n"
		if err := os.WriteFile(local, []byte(good), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		raw, _ := os.ReadFile(local)
		if string(raw) != good {
			t.Fatalf("端口没被占却改了配置：%s", string(raw))
		}
		if db.Sites[0].Port != 80 {
			t.Fatalf("台账被动了：%d", db.Sites[0].Port)
		}
	})
}

// 启动那一刻 nginx 还没抢到端口、面板也还没 listen——这种"看着没事"的时刻
// 才是真正的死结源头：补建配置一发给 nginx，端口就被它拿走了。
func TestRescuePanelPortEvenWhenNotListeningYet(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldSys := systemNginxConfDirFn
		systemNginxConfDirFn = func() string { return t.TempDir() }
		t.Cleanup(func() { systemNginxConfDirFn = oldSys })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false } // 谁都没占
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		s := mkSite(11, 0, "waiting")
		s.Port = 8086 // 台账是干净的
		db.Sites = []Site{s}

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "waiting.conf")
		dirty := "# 三亿控云生成 - 站点 waiting\nserver {\n    listen " + itoa(Port) + ";\n}\n"
		if err := os.WriteFile(local, []byte(dirty), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		raw, _ := os.ReadFile(local)
		if strings.Contains(string(raw), "listen "+itoa(Port)+";") {
			t.Fatalf("端口还没被占就不管，等于等着被锁死：%s", string(raw))
		}
		if !portsContain(listenPortsOf(string(raw)), 8086) {
			t.Fatalf("应该按台账挪回 8086：%s", string(raw))
		}
	})
}

// 系统目录里面板本地已经没有的残留配置，占着面板端口也得摘。
func TestRescuePanelPortDropsSystemOrphan(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		sysDir := t.TempDir()
		oldSys := systemNginxConfDirFn
		systemNginxConfDirFn = func() string { return sysDir }
		t.Cleanup(func() { systemNginxConfDirFn = oldSys })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		// 这个测试要让"删掉"真发生在磁盘上，hook 里模拟 rm
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			if bin == "rm" {
				for _, a := range args {
					if !strings.HasPrefix(a, "-") {
						_ = os.Remove(a)
					}
				}
			}
			return "", 0, nil
		}

		orphan := filepath.Join(sysDir, "sanyi-oldleft.conf")
		body := "server {\n    listen " + itoa(Port) + ";\n}\n"
		if err := os.WriteFile(orphan, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		if _, err := os.Stat(orphan); err == nil {
			t.Fatal("系统里的残留配置没摘掉")
		}
	})
}

// ===== 原 nginx_default_slot_test.go =====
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

// ===== 原 nginx_repair_log_test.go =====
// 缺日志行的老配置要判成"该补"，已经有日志行的不能再动。
func TestConfMissingLog(t *testing.T) {
	t.Setenv("SANYI_SITE_LOG_DIR", t.TempDir())
	resetSiteLogState()
	defer resetSiteLogState()

	old := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    location ~ \\.php$ {\n        return 404;\n    }\n}\n")
	if !confMissingLog(old) {
		t.Fatal("缺日志行的老配置应该被判为要补")
	}
	fixed := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    access_log /www/wwwlogs/a.com.log;\n    error_log /www/wwwlogs/a.com.error.log warn;\n}\n")
	if confMissingLog(fixed) {
		t.Fatal("已经有日志行的配置不该再改")
	}
}

// 日志目录建不出来时别折腾：写进去也是空指令，每回启动都重发一遍配置没意义。
func TestConfMissingLogSkipsWhenDirUnusable(t *testing.T) {
	f := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(f, "logs"))
	resetSiteLogState()
	defer resetSiteLogState()

	if confMissingLog([]byte("# 三亿控云生成 - 站点 a\nserver {\n}\n")) {
		t.Fatal("日志目录不可用时不该动配置")
	}
}

// 走一遍真的补配置：停用的老站，配置里没日志行，补完本地文件必须长出日志行。
// 用停用站是为了不碰系统 nginx（不发布、不重载），跑测试的机器上未必装了 nginx。
func TestRepairSiteConfsAddsSiteLog(t *testing.T) {
	oldData, oldStore, oldDemo := DataDir, db, DemoMode
	defer func() { DataDir, db, DemoMode = oldData, oldStore, oldDemo }()

	base := t.TempDir()
	DataDir, DemoMode = base, false
	db = &Store{}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(base, "wwwlogs"))
	resetSiteLogState()
	defer resetSiteLogState()

	confDir := filepath.Join(base, "nginx")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{
		ID: 1, Name: "oldsite", Domain: "old.example.com",
		RootPath: filepath.Join(base, "www", "oldsite"),
		Port:     80, Status: 0,
	}}
	// 1.10.3 的模板：有 .php 拦截段、没有日志行
	oldConf := "# 三亿控云生成 - 站点 oldsite\nserver {\n    listen 80;\n" +
		"    server_name old.example.com www.old.example.com;\n" +
		"    root " + filepath.Join(base, "www", "oldsite") + ";\n" +
		"    index index.html;\n" +
		"    location ~ \\.php$ {\n        return 404;\n    }\n}\n"
	confFile := filepath.Join(confDir, "oldsite.conf")
	if err := os.WriteFile(confFile, []byte(oldConf), 0o644); err != nil {
		t.Fatal(err)
	}

	storeMu.Lock()
	fixed, failed := repairSiteConfsHeld()
	storeMu.Unlock()

	if fixed != 1 || failed != 0 {
		t.Fatalf("应该补 1 份且不失败，实际 fixed=%d failed=%d", fixed, failed)
	}
	// #nosec G304 -- 测试自己拼的临时路径
	raw, err := os.ReadFile(confFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "access_log") || !strings.Contains(string(raw), "error_log") {
		t.Fatalf("补完的配置里还是没有日志行:\n%s", raw)
	}
	if !strings.Contains(string(raw), "oldsite.log") {
		t.Fatalf("日志文件名没跟着站点名:\n%s", raw)
	}
}

// 手写的、不是面板生成的配置，一个字段都不许碰。
func TestRepairSiteConfsLeavesForeignConf(t *testing.T) {
	oldData, oldStore, oldDemo := DataDir, db, DemoMode
	defer func() { DataDir, db, DemoMode = oldData, oldStore, oldDemo }()

	base := t.TempDir()
	DataDir, DemoMode = base, false
	db = &Store{}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(base, "wwwlogs"))
	resetSiteLogState()
	defer resetSiteLogState()

	confDir := filepath.Join(base, "nginx")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 2, Name: "manual", Port: 80, Status: 0}}
	manual := "# 我自己手写的，别动\nserver {\n    listen 80;\n    server_name manual.com;\n}\n"
	confFile := filepath.Join(confDir, "manual.conf")
	if err := os.WriteFile(confFile, []byte(manual), 0o644); err != nil {
		t.Fatal(err)
	}

	storeMu.Lock()
	fixed, _ := repairSiteConfsHeld()
	storeMu.Unlock()

	if fixed != 0 {
		t.Fatalf("手写配置不该被补，实际动了 %d 份", fixed)
	}
	// #nosec G304 -- 测试自己拼的临时路径
	raw, _ := os.ReadFile(confFile)
	if string(raw) != manual {
		t.Fatalf("手写配置被改动了:\n%s", raw)
	}
}

// ===== 原 nginx_verify_test.go =====
// withNginxVerifyHooks 把验真用到的外部依赖换成假的：不读真日志、不真等时间、
// 端口是不是在听由用例说了算。
func withNginxVerifyHooks(t *testing.T, tail string, listening map[int]bool) {
	t.Helper()
	oldMark, oldSince, oldPort, oldSleep := nginxLogMarkFn, nginxLogSinceFn, portListeningFn, nginxReloadSleep
	nginxLogMarkFn = func() int64 { return 0 }
	nginxLogSinceFn = func(int64) string { return tail }
	portListeningFn = func(p int) bool { return listening[p] }
	nginxReloadSleep = func(time.Duration) {}
	t.Cleanup(func() {
		nginxLogMarkFn, nginxLogSinceFn, portListeningFn, nginxReloadSleep = oldMark, oldSince, oldPort, oldSleep
	})
}

func TestListenPortsOf(t *testing.T) {
	cases := []struct {
		conf string
		want []int
	}{
		{"server {\n  listen 80;\n}", []int{80}},
		{"server {\n  listen 0.0.0.0:8085;\n}", []int{8085}},
		{"server {\n  listen [::]:8086 ssl;\n}", []int{8086}},
		{"server {\n  listen 80;\n  listen 443 ssl;\n}", []int{80, 443}},
		{"server {\n  listen 8080 default_server;\n}", []int{8080}},
		{"server {\n  server_name a.com;\n}", nil},
		{"", nil},
	}
	for _, c := range cases {
		got := listenPortsOf(c.conf)
		if len(got) != len(c.want) {
			t.Fatalf("配置 %q 取到 %v，期望 %v", c.conf, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("配置 %q 取到 %v，期望 %v", c.conf, got, c.want)
			}
		}
	}
}

func TestExplainNginxReloadFail(t *testing.T) {
	tail := "2026/12/17 14:14:29 [emerg] 1234#0: bind() to 0.0.0.0:8888 failed (98: Address already in use)\n"
	msg := explainNginxReloadFail(tail)
	if !strings.Contains(msg, "8888") {
		t.Fatalf("端口号没带出来：%s", msg)
	}
	if !strings.Contains(msg, "占着") {
		t.Fatalf("没翻成大白话：%s", msg)
	}
	if strings.Contains(msg, "Address already in use") {
		t.Fatalf("直接把英文甩给用户了：%s", msg)
	}

	cert := "[emerg] 1#0: cannot load certificate \"/etc/ssl/x.pem\": BIO_new_file() failed\n"
	if m := explainNginxReloadFail(cert); !strings.Contains(m, "证书") {
		t.Fatalf("证书缺失没说清：%s", m)
	}

	if m := explainNginxReloadFail("没有 emerg 的一行"); !strings.Contains(m, "没能加载") {
		t.Fatalf("空日志兜底文案不对：%s", m)
	}
}

func TestVerifyNginxReloadEmergFails(t *testing.T) {
	withNginxVerifyHooks(t, "[emerg] bind() to 0.0.0.0:8085 failed (98: Address already in use)\n", map[int]bool{8085: true})
	err := verifyNginxReload(0, "server {\n listen 8085;\n}")
	if err == nil {
		t.Fatal("日志里有 [emerg]，居然判成功——这正是 P0-1 那个假成功")
	}
	if !strings.Contains(err.Error(), "8085") {
		t.Fatalf("错误没说清是哪个端口：%v", err)
	}
}

func TestVerifyNginxReloadPortNotListening(t *testing.T) {
	withNginxVerifyHooks(t, "", map[int]bool{})
	err := verifyNginxReload(0, "server {\n listen 8085;\n}")
	if err == nil {
		t.Fatal("配置要的 8085 没在监听，居然判成功")
	}
	if !strings.Contains(err.Error(), "8085") {
		t.Fatalf("错误没带端口号：%v", err)
	}
}

func TestVerifyNginxReloadOK(t *testing.T) {
	withNginxVerifyHooks(t, "", map[int]bool{8085: true})
	if err := verifyNginxReload(0, "server {\n listen 8085;\n}"); err != nil {
		t.Fatalf("一切正常却报错：%v", err)
	}
}

// 80/443 是所有站共用的，不能拿它们判断单个站生效没生效。
func TestVerifyNginxReloadSkipsSharedPorts(t *testing.T) {
	withNginxVerifyHooks(t, "", map[int]bool{})
	if err := verifyNginxReload(0, "server {\n listen 80;\n listen 443 ssl;\n}"); err != nil {
		t.Fatalf("共用端口不该判失败：%v", err)
	}
}

func TestCheckSitePortUsable(t *testing.T) {
	oldPort := portListeningFn
	portListeningFn = func(p int) bool { return p == 8099 }
	t.Cleanup(func() { portListeningFn = oldPort })

	if msg := checkSitePortUsable(Port); !strings.Contains(msg, "面板自己") {
		t.Fatalf("面板端口没拦住：%q", msg)
	}
	if msg := checkSitePortUsable(22); !strings.Contains(msg, "SSH") {
		t.Fatalf("SSH 端口没拦住：%q", msg)
	}
	if msg := checkSitePortUsable(3306); msg == "" {
		t.Fatal("数据库端口没拦住")
	}
	if msg := checkSitePortUsable(8099); !strings.Contains(msg, "占着") {
		t.Fatalf("被占用的端口没拦住：%q", msg)
	}
	if msg := checkSitePortUsable(80); msg != "" {
		t.Fatalf("80 不该拦：%q", msg)
	}
	if msg := checkSitePortUsable(8087); msg != "" {
		t.Fatalf("空闲端口不该拦：%q", msg)
	}
}

// ===== 原 nginx_default_selfheal_test.go =====
func TestIsDuplicateDefaultServer(t *testing.T) {
	yes := []string{
		`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-yongle.conf:3`,
		`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-default.conf:3`,
	}
	for _, in := range yes {
		if !isDuplicateDefaultServer(in) {
			t.Errorf("该认出来却没认出来：%s", in)
		}
	}
	no := []string{
		``,
		`nginx: [emerg] bind() to 0.0.0.0:80 failed (98: Address already in use)`,
		`nginx: [emerg] cannot load certificate "/x/fullchain.pem": BIO_new_file() failed`,
		`nginx: configuration file /etc/nginx/nginx.conf test is successful`,
	}
	for _, in := range no {
		if isDuplicateDefaultServer(in) {
			t.Errorf("不该认成默认位冲突：%s", in)
		}
	}
}

// 兜底页自己占着默认位时，文案要让用户"再点一次"，而不是让小白去 conf.d 改文件名。
func TestExplainDuplicateDefaultPointsToSelfHeal(t *testing.T) {
	got := explainNginxErr(`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-default.conf:3`)
	for _, want := range []string{"默认位", "让位", "再"} {
		if !strings.Contains(got, want) {
			t.Errorf("译文里少了 %q：%s", want, got)
		}
	}
	if strings.Contains(got, "\n") {
		t.Errorf("只该给一行：%q", got)
	}
}

// panelDefaultHolds80 只在"系统里那份兜底配置带 default_server"时才成立。
// 它决定面板要不要自己让位，判错一边就是要么白折腾一次、要么该救没救。
func TestPanelDefaultHolds80ReadsSystemConf(t *testing.T) {
	dir := t.TempDir()
	oldDir := systemNginxConfDir
	systemNginxConfDir = dir
	defer func() { systemNginxConfDir = oldDir }()

	if panelDefaultHolds80() {
		t.Fatal("系统里还没有兜底配置，不该说它占着默认位")
	}

	hold := filepath.Join(dir, "sanyi-"+defaultConfName+".conf")
	if err := os.WriteFile(hold, []byte(renderDefaultConf(true)), 0o600); err != nil {
		t.Fatal(err)
	}
	if !panelDefaultHolds80() {
		t.Error("兜底是占位版，应该说它在占")
	}

	if err := os.WriteFile(hold, []byte(renderDefaultConf(false)), 0o600); err != nil {
		t.Fatal(err)
	}
	if panelDefaultHolds80() {
		t.Error("兜底已经让位了，不该再说它在占")
	}
}

// systemNginxConf 是把站点名拼成系统目录下的文件名，兜底页必须拼成 sanyi-default.conf。
func TestSystemNginxConfNameForDefault(t *testing.T) {
	if got := filepath.Base(systemNginxConf(defaultConfName)); got != "sanyi-default.conf" {
		t.Fatalf("兜底配置文件名变了：%s", got)
	}
}

// ===== 原 nginx_default_test.go =====
// 兜底页和"无域名 80 站"只能有一个占 80 的默认位，谁占谁的写法必须对得上。
// 两边都占，nginx -t 当场失败；两边都不占，80 的默认请求会丢给排在最前面
// 的 server 块（通常是兜底页），用户拿 IP 打开自己的站变成 404。
func TestRenderDefaultConfHandsOverPort80(t *testing.T) {
	old := db
	db = &Store{}
	defer func() { db = old }()

	hold := renderDefaultConf(true)
	if !confHasDefaultServer(hold) {
		t.Fatalf("占位版里没有 default_server：\n%s", hold)
	}
	yield := renderDefaultConf(false)
	if confHasDefaultServer(yield) {
		t.Fatalf("让位版里不该有 default_server：\n%s", yield)
	}
}

// 无域名 + 80 的站，生成的配置必须是 server_name _ 加 default_server。
// 早先几处"启动自愈/补建配置"拿站点名顶替空域名，生成出来的是
// server_name demo1 www.demo1; listen 80;——默认位没了，IP 访问 404。
func TestRenderNginxConfUnboundSiteTakes80Default(t *testing.T) {
	oldData, oldDB := DataDir, db
	DataDir = t.TempDir()
	db = &Store{}
	defer func() { DataDir, db = oldData, oldDB }()

	conf, err := renderNginxConf("demo1", "", filepath.Join(DataDir, "www", "demo1"), 80, 0, "", false, nginxOpts{})
	if err != nil {
		t.Fatalf("生成配置报错：%v", err)
	}
	if !confHasDefaultServer(conf) {
		t.Fatalf("无域名 80 站没占住默认位：\n%s", conf)
	}
	if !strings.Contains(conf, "server_name _;") {
		t.Fatalf("无域名站的 server_name 应该是 _，不能编个站点名：\n%s", conf)
	}
	if strings.Contains(conf, "server_name demo1") {
		t.Fatalf("配置里不该出现拿站点名当域名：\n%s", conf)
	}
}

// 台账没读进来时不许硬猜：读不到站点就该报错，让调用方退回去自己占位，
// 而不是假装"已经补好了"。
func TestEnsureSiteHolds80DefaultNeedsStore(t *testing.T) {
	old := db
	db = nil
	defer func() { db = old }()

	if err := ensureSiteHolds80Default("没有这个站_none"); err == nil {
		t.Fatal("台账为空时应该报错")
	}
}
