package panel

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
