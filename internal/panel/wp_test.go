package panel

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ===== 原 wp_check_test.go =====
// 体检的每一档判定都单独测：这些判断直接决定用户看到"能用"还是"不能用"，
// 判错一次比不做更坏——他会以为站是好的。

func TestParseIniSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"128M", 128},
		{"256m", 256},
		{"1G", 1024},
		{"2g", 2048},
		{"512K", 0},
		{"-1", -1},
		{"", 0},
		{"abc", 0},
		{`"128M"`, 128},
		{"134217728", 128}, // 不带单位按字节
		{"67108864", 64},
	}
	for _, c := range cases {
		if got := parseIniSize(c.in); got != c.want {
			t.Errorf("parseIniSize(%q) = %d，应为 %d", c.in, got, c.want)
		}
	}
}

func TestJudgeExts(t *testing.T) {
	all := map[string]bool{"mysqli": true, "curl": true, "mbstring": true, "zip": true, "gd": true}
	if it := judgeExts(all); it.Status != healthOK {
		t.Fatalf("全都装了应该 ok，实际 %s：%s", it.Status, it.Detail)
	}

	noGd := map[string]bool{"mysqli": true, "curl": true, "mbstring": true, "zip": true}
	it := judgeExts(noGd)
	if it.Status != healthWarn {
		t.Fatalf("只缺 gd 应该 warn，实际 %s", it.Status)
	}
	if !strings.Contains(it.Detail, "gd") {
		t.Fatalf("得说清缺的是 gd，实际：%s", it.Detail)
	}

	noMysql := map[string]bool{"curl": true, "mbstring": true, "zip": true, "gd": true}
	it = judgeExts(noMysql)
	if it.Status != healthBad {
		t.Fatalf("缺 mysqli 应该 bad，实际 %s", it.Status)
	}
	if !strings.Contains(it.Detail, "mysqli") {
		t.Fatalf("得说清缺的是 mysqli，实际：%s", it.Detail)
	}

	// 一个都没装：不能崩，也不能只报一个
	if it := judgeExts(map[string]bool{}); it.Status != healthBad {
		t.Fatalf("空表应该 bad，实际 %s", it.Status)
	}
}

func TestJudgeMem(t *testing.T) {
	cases := []struct {
		mb   int64
		want string
	}{
		{-1, healthOK},
		{0, healthOK},
		{64, healthWarn},
		{127, healthWarn},
		{128, healthOK},
		{256, healthOK},
	}
	for _, c := range cases {
		if it := judgeMem(c.mb); it.Status != c.want {
			t.Errorf("%dM 应该是 %s，实际 %s", c.mb, c.want, it.Status)
		}
	}
}

func TestJudgeHome(t *testing.T) {
	wpBody := `<html><head><link href="/wp-content/themes/x/style.css"></head></html>`
	cases := []struct {
		name string
		code int
		body string
		err  error
		want string
	}{
		{"正常", 200, wpBody, nil, healthOK},
		{"502", 502, "", nil, healthBad},
		{"500", 500, "", nil, healthBad},
		{"连不上", 0, "", errors.New("connection refused"), healthBad},
		{"404", 404, "", nil, healthWarn},
		{"空白页", 200, "   ", nil, healthWarn},
		{"不是 WP", 200, "<html>nginx 欢迎页</html>", nil, healthWarn},
	}
	for _, c := range cases {
		it := judgeHome(c.code, c.body, c.err, "127.0.0.1:80")
		if it.Status != c.want {
			t.Errorf("%s：应该 %s，实际 %s（%s）", c.name, c.want, it.Status, it.Detail)
		}
	}
}

func TestWorstOfAndSummary(t *testing.T) {
	items := []WPHealthItem{
		{Label: "网站文件", Status: healthOK},
		{Label: "PHP 扩展", Status: healthWarn},
	}
	if lv := worstOf(items); lv != healthWarn {
		t.Fatalf("有一条 warn 整体就是 warn，实际 %s", lv)
	}
	items = append(items, WPHealthItem{Label: "首页能不能打开", Status: healthBad})
	if lv := worstOf(items); lv != healthBad {
		t.Fatalf("有一条 bad 整体就是 bad，实际 %s", lv)
	}
	sum := summarizeHealth(healthBad, items)
	if !strings.Contains(sum, "首页能不能打开") {
		t.Fatalf("坏的那几项要点名，实际：%s", sum)
	}
	if s := summarizeHealth(healthOK, []WPHealthItem{{Status: healthOK}}); !strings.Contains(s, "正常") {
		t.Fatalf("全绿要说正常，实际：%s", s)
	}
}

func TestHealthFiles(t *testing.T) {
	root := t.TempDir()
	if it := healthFiles(root); it.Status != healthBad {
		t.Fatalf("空目录应该 bad（访问会 403），实际 %s", it.Status)
	}
	// 有网页但没 WordPress：那是纯网页站，不是毛病，只提醒不报警
	_ = os.WriteFile(filepath.Join(root, "index.html"), []byte("hi"), 0o644)
	if it := healthFiles(root); it.Status != healthWarn {
		t.Fatalf("纯网页站应该 warn，实际 %s", it.Status)
	}
	_ = os.Remove(filepath.Join(root, "index.html"))
	for _, f := range []string{"wp-config.php", "wp-includes/version.php", "wp-admin/index.php"} {
		p := filepath.Join(root, f)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("x"), 0o644)
	}
	if it := healthFiles(root); it.Status != healthOK {
		t.Fatalf("文件齐了应该 ok，实际 %s：%s", it.Status, it.Detail)
	}
	// 缺一个核心文件也要报出来，不能"大致齐了就算好的"
	_ = os.Remove(filepath.Join(root, "wp-includes/version.php"))
	it := healthFiles(root)
	if it.Status != healthBad || !strings.Contains(it.Detail, "version.php") {
		t.Fatalf("缺文件要报具体是哪个，实际 %s：%s", it.Status, it.Detail)
	}
}

func TestHealthPHPOn(t *testing.T) {
	// WordPress 站没开 PHP：页面会把源码吐出来，必须报 bad
	if it := healthPHPOn(Site{PHPEnabled: 0}, true); it.Status != healthBad {
		t.Fatalf("WordPress 站没开 PHP 应该 bad，实际 %s", it.Status)
	}
	// 纯网页站没开 PHP：完全正常，不能吓人
	if it := healthPHPOn(Site{PHPEnabled: 0}, false); it.Status != healthOK {
		t.Fatalf("纯网页站没开 PHP 应该 ok，实际 %s：%s", it.Status, it.Detail)
	}
	if it := healthPHPOn(Site{PHPEnabled: 1, PHPVersion: ""}, true); it.Status != healthBad {
		t.Fatalf("开了但没版本应该 bad，实际 %s", it.Status)
	}
	if it := healthPHPOn(Site{PHPEnabled: 1, PHPVersion: "8.3"}, true); it.Status != healthOK {
		t.Fatalf("正常应该 ok，实际 %s", it.Status)
	}
}

func TestWPInstalled(t *testing.T) {
	root := t.TempDir()
	if wpInstalled(root) {
		t.Fatal("空目录不该算装了 WordPress")
	}
	_ = os.WriteFile(filepath.Join(root, "wp-config.php"), []byte("x"), 0o644)
	if !wpInstalled(root) {
		t.Fatal("有 wp-config.php 就该算装了 WordPress")
	}
	if wpInstalled("") {
		t.Fatal("空路径必须返回 false，不能去撞根目录")
	}
}

func TestHealthDBNil(t *testing.T) {
	// 没配库要直说，不能拿 nil 去连然后报一个看不懂的错
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "wp-config.php"),
		[]byte(`<?php define( 'DB_HOST', 'localhost' );`), 0o644); err != nil {
		t.Fatal(err)
	}
	it := healthDB(nil, dir)
	if it.Status != healthBad || !strings.Contains(it.Detail, "数据库") {
		t.Fatalf("没配库应该 bad 并说清，实际 %s：%s", it.Status, it.Detail)
	}
}

// 台账里没这条、但 wp-config 指着别人那台机器：这是用户把外部库「忘掉」了。
// 站其实跑得好好的，不能喊"没有配数据库、去重装 WordPress"。
func TestHealthDBForgottenExternal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "wp-config.php"),
		[]byte(`<?php define( 'DB_HOST', '10.1.0.9:3306' );`), 0o644); err != nil {
		t.Fatal(err)
	}
	it := healthDB(nil, dir)
	if it.Status == healthBad {
		t.Fatalf("站还在用外部库，不该报坏：%s", it.Detail)
	}
	if !strings.Contains(it.Detail, "10.1.0.9") {
		t.Fatalf("该把库地址说出来，实际：%s", it.Detail)
	}
	if strings.Contains(it.Fix, "重装") {
		t.Fatalf("不该劝人重装：%s", it.Fix)
	}
}

func TestIsLocalDBHost(t *testing.T) {
	local := []string{"localhost", "127.0.0.1", "127.0.0.1:3306", "localhost:/tmp/mysql.sock", "::1"}
	for _, h := range local {
		if !isLocalDBHost(h) {
			t.Fatalf("「%s」该算本机", h)
		}
	}
	for _, h := range []string{"10.1.0.9", "db.example.com", "10.1.0.9:3307", ""} {
		if isLocalDBHost(h) {
			t.Fatalf("「%s」不该算本机", h)
		}
	}
}

func TestPlainErr(t *testing.T) {
	cases := []struct{ msg, want string }{
		{"dial tcp 127.0.0.1:3306: connect: connection refused", "服务没在跑"},
		{"Access denied for user 'x'@'localhost'", "账号或密码不对"},
		{"Unknown database 'demo'", "库不存在"},
		{"read tcp: i/o timeout", "没回应"},
	}
	for _, c := range cases {
		got := plainErr(errors.New(c.msg))
		if !strings.Contains(got, c.want) {
			t.Errorf("%q 应翻成含「%s」，实际：%s", c.msg, c.want, got)
		}
		// 不能把原始技术串直接漏给用户
		if strings.Contains(got, "dial tcp") || strings.Contains(got, "Access denied") {
			t.Errorf("%q 翻完还带着技术原文：%s", c.msg, got)
		}
	}
	if plainErr(nil) != "" {
		t.Error("nil 应该返回空串")
	}
}

// ===== 原 wp_site_addr_test.go =====
const sampleWpConfigAddr = `<?php
define( 'DB_NAME', 'wpdb_x' );
define( 'DB_USER', 'wpdb_x' );
define( 'DB_PASSWORD', 'p@ss' );
define( 'DB_HOST', '127.0.0.1' );
$table_prefix = 'xy_';
`

// wp-config 里的库名、库地址、表前缀都得读对。
// 表前缀读错会把 SQL 打到一张不存在的表上，改地址直接失败。
func TestReadWPSiteConf(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfigAddr), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, ok := readWPSiteConf(Site{Name: "t1", RootPath: root})
	if !ok {
		t.Fatal("没读到 wp-config")
	}
	if conf.DBName != "wpdb_x" || conf.Prefix != "xy_" || conf.DBHost != "127.0.0.1" {
		t.Fatalf("读出来的不对：%+v", conf)
	}
	if !isLocalDBHost(conf.DBHost) {
		t.Fatal("127.0.0.1 应该算本机")
	}
}

// 框架站把 wp-config 放在 public 下面，也得能读到。
func TestReadWPSiteConfPublic(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, "public", "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfigAddr), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, ok := readWPSiteConf(Site{Name: "t2", RootPath: root})
	if !ok || conf.Path != p {
		t.Fatalf("public 下面那份没读到：%+v ok=%v", conf, ok)
	}
}

// 不是 WordPress 的站（没有 wp-config）不该被当成错误，也不该有提示。
func TestSyncSkipsNonWordPress(t *testing.T) {
	root := t.TempDir()
	changed, note := syncWordPressSiteAddr(Site{Name: "t3", RootPath: root, Status: 1, Domain: "a.com"}, false)
	if changed || note != "" {
		t.Fatalf("普通站被动手了：changed=%v note=%q", changed, note)
	}
}

// 站停着不碰：用户可能故意停站，库里地址还是老的对他也无所谓。
func TestSyncSkipsStoppedSite(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(sampleWpConfigAddr), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, note := syncWordPressSiteAddr(Site{Name: "t4", RootPath: root, Status: 0, Domain: "a.com"}, false)
	if changed || note != "" {
		t.Fatalf("停用的站被动手了：changed=%v note=%q", changed, note)
	}
}

// 库在别人机器上：一个字节都不动，但必须给人话，且话里有明确的改法。
func TestSyncExternalDBSaysHowToFix(t *testing.T) {
	root := t.TempDir()
	cfg := strings.Replace(sampleWpConfigAddr, "'127.0.0.1'", "'10.0.0.5'", 1)
	if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, note := syncWordPressSiteAddr(Site{Name: "t5", RootPath: root, Status: 1, Domain: "abc.com", Port: 80}, false)
	if changed {
		t.Fatal("外部库不该被改")
	}
	if !strings.Contains(note, "不碰人家的库") || !strings.Contains(note, "http://abc.com") {
		t.Fatalf("提示不对：%q", note)
	}
}

// 库名里带反引号、分号这类东西，一律拒绝拼 SQL。
func TestSyncRejectsBadIdentifiers(t *testing.T) {
	root := t.TempDir()
	cfg := strings.Replace(sampleWpConfigAddr, "'wpdb_x'", "'wpdb`x;drop'", 1)
	if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, note := syncWordPressSiteAddr(Site{Name: "t6", RootPath: root, Status: 1, Domain: "abc.com"}, false)
	if changed || !strings.Contains(note, "读着不对") {
		t.Fatalf("坏库名没拦住：changed=%v note=%q", changed, note)
	}
}

// 目标地址要按"归一方向 + https + 端口"三样算对。
func TestWPTargetURL(t *testing.T) {
	cases := []struct {
		name    string
		site    Site
		hasCert bool
		want    string
	}{
		{"裸域 http 80", Site{Domain: "abc.com", Port: 80}, false, "http://abc.com"},
		{"开了强制 https", Site{Domain: "abc.com", Port: 80, ForceHTTPS: 1}, false, "https://abc.com"},
		{"有证书就记 https", Site{Domain: "abc.com", Port: 80}, true, "https://abc.com"},
		{"www 当主", Site{Domain: "abc.com", Port: 80, PreferWWW: 1}, true, "https://www.abc.com"},
		{"裸域当主（台账绑的是 www）", Site{Domain: "www.abc.com", Port: 80, PreferWWW: 2}, true, "https://abc.com"},
		{"www 当主但台账已经是 www", Site{Domain: "www.abc.com", Port: 80, PreferWWW: 1}, true, "https://www.abc.com"},
		{"非标准端口要带端口", Site{Domain: "abc.com", Port: 8081}, false, "http://abc.com:8081"},
		{"按端口站（无域名）", Site{Domain: "", Port: 8081}, false, ""},
	}
	for _, c := range cases {
		got := wpTargetURL(c.site, c.hasCert)
		if c.want == "" {
			// 无域名时依赖本机公网 IP，只要求"是 http 的 IP:端口"，不钉死 IP
			if !strings.HasPrefix(got, "http://") || !strings.HasSuffix(got, ":8081") {
				t.Fatalf("%s：%q 看着不对", c.name, got)
			}
			continue
		}
		if got != c.want {
			t.Fatalf("%s：想要 %q，实际 %q", c.name, c.want, got)
		}
	}
}

// 英文大小写、末尾斜杠都不该被当成"地址变了"。
func TestWPTargetURLNormalizes(t *testing.T) {
	s := Site{Domain: "ABC.com", Port: 80}
	if got := wpTargetURL(s, false); got != "http://abc.com" {
		t.Fatalf("域名没转小写：%q", got)
	}
}

// 证书装好后是按域名找站点的：裸域、www 都要认，不相干的站一个都不能碰。
// 认错名字的后果是"明明签了证书、站点却被改到别的域名上"。
func TestSyncForDomainPicksMatchingSites(t *testing.T) {
	mk := func(name, domain string) Site {
		root := t.TempDir()
		cfg := strings.Replace(sampleWpConfigAddr, "'127.0.0.1'", "'10.0.0.5'", 1)
		if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return Site{Name: name, RootPath: root, Status: 1, Domain: domain, Port: 80}
	}
	old := db
	db = &Store{Sites: []Site{
		mk("裸域站", "abc.com"),
		mk("www站", "www.abc.com"),
		mk("别人家", "other.com"),
	}}
	defer func() { db = old }()

	note := syncWordPressForDomain("abc.com")
	if !strings.Contains(note, "裸域站") || !strings.Contains(note, "www站") {
		t.Fatalf("裸域和 www 两个站都该被管到：%q", note)
	}
	if strings.Contains(note, "别人家") {
		t.Fatalf("不相干的站被动了：%q", note)
	}
}

// wpAddrSyncNote 里要是再自己 storeMu.Lock()，同一把不可重入的锁重入，
// 这个请求永远不返回、全站所有请求跟着排队，只能重启面板——真机上踩过。
// 这个测试就按住锁调一次：必须能立刻返回，超时即判定为自锁。
func TestWpAddrSyncNoteNoSelfLock(t *testing.T) {
	s := Site{ID: 9001, Name: "锁测试", Status: 1, Domain: "abc.com", Port: 80}
	storeMu.Lock()
	done := make(chan string, 1)
	go func() { done <- wpAddrSyncNote(s, true) }()
	var note string
	select {
	case note = <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("持着全局写锁时 wpAddrSyncNote 卡住不返回：里面又拿了一次 storeMu，保存站点会把全站锁死")
	}
	storeMu.Unlock()
	// 这个站点没有根目录、也不是 WordPress，不该冒提示
	if note != "" {
		t.Fatalf("普通站不该有提示：%q", note)
	}
	// 地址没变就什么都不该做（连库都不该碰）
	if got := wpAddrSyncNote(s, false); got != "" {
		t.Fatalf("地址没变也动了手：%q", got)
	}
}

// ===== 原 wp_homepage_test.go =====
// 建站时面板自己写的那份占位首页（"站点 X 已就绪 / 三亿控云"）不是用户的网页，
// 装 WordPress 顶掉它没问题，不能因此拦下用户。
func TestSiteOwnHomepageIgnoresPlaceholder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(defaultIndex("demo", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "" {
		t.Fatalf("面板自己写的占位首页被当成用户的网页了，返回 %q", got)
	}
}

func TestSiteOwnHomepageDetectsIndexHTML(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><title>泗水亿晨</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "index.html" {
		t.Fatalf("根目录里明明有首页，却没认出来，返回 %q", got)
	}
}

func TestSiteOwnHomepageDetectsIndexHTM(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.htm"), []byte("<h1>老站</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "index.htm" {
		t.Fatalf("index.htm 也是首页，返回 %q", got)
	}
}

func TestSiteOwnHomepageDetectsIndexPhp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.php"), []byte("<?php echo 'hi';"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "index.php" {
		t.Fatalf("根目录里有 index.php（别的 PHP 程序），返回 %q", got)
	}
}

func TestSiteOwnHomepageEmptyDirIsClean(t *testing.T) {
	if got := siteOwnHomepage(t.TempDir()); got != "" {
		t.Fatalf("空目录不该报有首页，返回 %q", got)
	}
}

// 接口层：站里已经有自己的首页时，装 WordPress 必须当场拦下——
// 不许建库、不许开 PHP、不许把任务挂上去。用户看到的应该是那句人话。
func TestWPDeployRefusedWhenSiteHasOwnHomepage(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>我的官网</h1>"), 0o644); err != nil {
			t.Fatal(err)
		}
		db.Sites = append(db.Sites, Site{ID: 1, Name: "own", Domain: "own.example.com",
			RootPath: dir, Port: 80, Status: 1})

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/sites/{id}/wordpress", apiWordPressDeploy)
		rec := httptest.NewRecorder()
		storeGuard(mux).ServeHTTP(rec, httptest.NewRequest("POST", "/api/sites/1/wordpress", nil))

		if body := rec.Body.String(); !strings.Contains(body, "已经有一份自己的首页") {
			t.Fatalf("站里有自己的首页却没拦下，返回：%s", body)
		}
		if wpJobGet(1).Running {
			t.Fatal("拦下了，却把安装任务挂上去了")
		}
		if len(db.Dbs) != 0 {
			t.Fatalf("拦下了，却已经建了库：%+v", db.Dbs)
		}
	})
}

// 无域名、靠端口区分的站，WordPress 必须记住带端口的地址。
// 记成 http://IP 的话，访客一进 8081 就被 WP 甩到 80，而 80 上是别人的站。
func TestWPSiteAddrKeepsNonStandardPort(t *testing.T) {
	addr, mail := wpSiteAddr("", 8081)
	if !strings.HasSuffix(addr, ":8081") {
		t.Fatalf("端口 8081 的站，地址里却没带端口：%q", addr)
	}
	if strings.Contains(mail, ":") {
		t.Fatalf("邮箱用的主机名不能带端口：%q", mail)
	}
	addr, _ = wpSiteAddr("", 80)
	if strings.Contains(addr, ":") {
		t.Fatalf("80 端口不该带端口号：%q", addr)
	}
	addr, _ = wpSiteAddr("demo.example.com", 8081)
	if addr != "demo.example.com:8081" {
		t.Fatalf("域名 + 8081 端口时，地址也得带端口，返回 %q", addr)
	}
	addr, mail = wpSiteAddr("demo.example.com", 80)
	if addr != "demo.example.com" || mail != "demo.example.com" {
		t.Fatalf("域名 + 80 端口时不该带端口，返回 %q / %q", addr, mail)
	}
	addr, _ = wpSiteAddr("demo.example.com:9090", 8081)
	if addr != "demo.example.com:9090" {
		t.Fatalf("域名自带端口时不该叠第二层，返回 %q", addr)
	}
}

// 端口站的 Host 头必须带端口。少了端口 WordPress 会 301 跳回带端口的地址，
// 体检就把"301 + 空页面"说成"返回 200，但页面是空的"，把人往查 PHP 日志上带。
// 这个假警报在真机上真出现过：用外部库装的 WP 站，其实好好的。
func TestProbeHomeKeepsPortInHost(t *testing.T) {
	var gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.Write([]byte("<html>wp-content</html>"))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	portNum, _ := strconv.Atoi(u.Port())
	if portNum == 80 {
		t.Skip("端口刚好是 80，测不到这件事")
	}

	it := probeHome(Site{ID: 1, Name: "extwp", Port: portNum, Status: 1})
	if it.Status != healthOK {
		t.Fatalf("站是好的，体检却说「%s」", it.Detail)
	}
	if !strings.Contains(gotHost, ":") {
		t.Fatalf("Host 头没带端口：%q", gotHost)
	}
}

// 3xx 不许再说成"返回 200"，必须报真实状态码。
func TestJudgeHomeReportsRealCode(t *testing.T) {
	it := judgeHome(301, "", nil, "127.0.0.1:8081")
	if it.Status != healthWarn {
		t.Fatalf("301 该给提醒，实际 %s", it.Status)
	}
	if strings.Contains(it.Detail, "200") {
		t.Fatalf("301 却写成「%s」", it.Detail)
	}
	it = judgeHome(500, "", nil, "x")
	if it.Status != healthBad || !strings.Contains(it.Detail, "500") {
		t.Fatalf("500 该说 500，实际「%s」", it.Detail)
	}
}

// ===== 原 wp_config_sync_test.go =====
const sampleWpConfig = `<?php
define( 'DB_NAME', 'wpdb1' );
define( 'DB_USER', 'wpdb1' );
define( 'DB_PASSWORD', 'old-pass-1' );
define( 'DB_HOST', 'localhost' );
`

// 改库密码必须顺手改掉网站的 wp-config.php，不然 WordPress 当场白屏，
// 而面板只说"密码已改好"，用户完全不知道还要去改哪个文件。
func TestSyncWordPressDBPassword(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := syncWordPressDBPassword(root, "wpdb1", "New-Pass-2026")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if len(got) != 1 || got[0] != p {
		t.Fatalf("改的文件不对：%v", got)
	}
	raw, _ := os.ReadFile(p)
	txt := string(raw)
	if !strings.Contains(txt, `define( 'DB_PASSWORD', 'New-Pass-2026' );`) {
		t.Fatalf("密码没写进去：%s", txt)
	}
	// 别的行一个都不能动
	if !strings.Contains(txt, `define( 'DB_NAME', 'wpdb1' );`) || !strings.Contains(txt, `define( 'DB_HOST', 'localhost' );`) {
		t.Fatalf("别的配置被改坏了：%s", txt)
	}
	// 旧文件要留底，改错了能退
	baks, _ := filepath.Glob(p + ".sanyi-bak-*")
	if len(baks) != 1 {
		t.Fatalf("应该留一份备份，实际 %d 份", len(baks))
	}
	bak, _ := os.ReadFile(baks[0])
	if !strings.Contains(string(bak), "old-pass-1") {
		t.Fatal("备份里不是旧内容")
	}
}

// 密码里有单引号、反斜杠：写进 PHP 单引号字符串必须转义，否则 wp-config.php 直接语法错误，整站白屏。
func TestSyncWordPressDBPasswordEscapes(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncWordPressDBPassword(root, "wpdb1", `a'b\c"d`); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), `define( 'DB_PASSWORD', 'a\'b\\c"d' );`) {
		t.Fatalf("转义不对：%s", raw)
	}
}

// 库名对不上就别动：同一台机器可能放着好几套配置，改错一处就是另一个站白屏。
func TestSyncWordPressDBPasswordSkipsOtherDB(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := syncWordPressDBPassword(root, "otherdb", "New-Pass-2026")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if len(got) != 0 {
		t.Fatalf("不该改别的库的配置：%v", got)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), "old-pass-1") {
		t.Fatal("文件被改了")
	}
}

// 没有 wp-config.php（纯静态站、或者这个库还没接站）不算错，别拦着用户改密码。
func TestSyncWordPressDBPasswordNoFile(t *testing.T) {
	root := t.TempDir()
	got, err := syncWordPressDBPassword(root, "wpdb1", "New-Pass-2026")
	if err != nil || len(got) != 0 {
		t.Fatalf("没有配置文件时应该安静跳过，实际 %v / %v", got, err)
	}
}

// 有的站根目录一份 wp-config.php、public 子目录又一份（搬迁、换过结构的常见）。
// 以前只改到第一份就收手，另一份还留着旧密码，站点照样白屏。
func TestSyncWordPressDBPasswordBothPlaces(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "public"), 0o750); err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(root, "wp-config.php")
	p2 := filepath.Join(root, "public", "wp-config.php")
	for _, p := range []string{p1, p2} {
		if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := syncWordPressDBPassword(root, "wpdb1", "Both-Pass-9")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if len(got) != 2 {
		t.Fatalf("两处都该改，实际只改了 %v", got)
	}
	for _, p := range []string{p1, p2} {
		raw, _ := os.ReadFile(p)
		if !strings.Contains(string(raw), "'Both-Pass-9'") {
			t.Fatalf("%s 没改到：%s", p, raw)
		}
	}
}

// ===== 原 wp_addr_restore_gate_test.go =====
// bodyCallsFunc 在包内所有非测试 .go 里找函数 fn，看它的函数体里有没有调用 want。
// 不按文件名找：同包文件会按话题合并，把测试钉死在某个文件名上，一次排版就碎。
func bodyCallsFunc(fn, want string) (bool, bool) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return false, false
	}
	found := false
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name == nil || fd.Name.Name != fn || fd.Body == nil {
				continue
			}
			found = true
			hit := false
			ast.Inspect(fd.Body, func(x ast.Node) bool {
				if sel, ok := x.(*ast.SelectorExpr); ok && sel.Sel != nil && sel.Sel.Name == want {
					hit = true
				}
				if id, ok := x.(*ast.Ident); ok && id.Name == want {
					hit = true
				}
				return true
			})
			if hit {
				return true, true
			}
		}
	}
	return false, found
}

func TestRestorePathsSyncWordPressAddr(t *testing.T) {
	cases := []string{
		"rebuildSiteFromTrash",
		// 备份恢复补的是"整个流程末尾"，不是建站那一步：
		// 站先建、库后导，建站时库还是空的，同步放在那儿必然读到"表不存在"（真机验出来的）。
		"runRestoreSteps",
	}
	for _, fn := range cases {
		hit, found := bodyCallsFunc(fn, "syncWordPressForSiteLocked")
		if !found {
			t.Fatalf("包里找不到函数 %s（改名了就把这条测试一起改）", fn)
		}
		if !hit {
			t.Errorf("%s 没调 syncWordPressForSiteLocked：恢复出来的站端口/域名一变，"+
				"WordPress 库里的地址就过期了，打开会被 301 甩回老地址", fn)
		}
	}
	// 反过来钉住容易犯的错：别把同步挪回 importOneSite——那一步库还没导回来，
	// 真机上直接报 "Table 'xxx.wp_options' doesn't exist"。
	if hit, found := bodyCallsFunc("importOneSite", "syncWordPressForSiteLocked"); found && hit {
		t.Errorf("importOneSite 里不该对 WordPress 地址：这一步只建站，库要等 importOneDB 才导回来，" +
			"现在同步只会读到\"表不存在\"。放到 runRestoreSteps 末尾")
	}
}

// ===== 原 wp_install_url_test.go =====

// 装 WordPress 写进库里的地址要跟着站点走：开了「只让 https」就必须记 https。
// 记成 http 的话，装完第一次打开就被 301 甩回 http，后台还会因为地址对不上连不上。
func TestWPInstallTargetURLFollowsForceHTTPS(t *testing.T) {
	testSite(t)
	db.Sites = []Site{{ID: 7, Name: "w1", Domain: "a.com", Port: 8081, Status: 1, ForceHTTPS: 1}}
	if got := wpInstallTargetURL(7, "a.com:8081"); got != "https://a.com:8081" {
		t.Fatalf("开了只让 https，该记 https 地址：%q", got)
	}
	db.Sites[0].ForceHTTPS = 0
	if got := wpInstallTargetURL(7, "a.com:8081"); got != "http://a.com:8081" {
		t.Fatalf("没开只让 https、也没有证书，该记 http 地址：%q", got)
	}
	// 台账里找不到这个站时不能瞎猜 https
	if got := wpInstallTargetURL(999, "x.com"); got != "http://x.com" {
		t.Fatalf("找不到站该按 http 给：%q", got)
	}
}

func TestWPInstallSiteURLPrefersExplicitURL(t *testing.T) {
	if got := wpInstallSiteURL(WordPressOptions{SiteDomain: "a.com:8081"}); got != "http://a.com:8081" {
		t.Fatalf("没给完整地址时该按老规矩拼 http：%q", got)
	}
	if got := wpInstallSiteURL(WordPressOptions{SiteDomain: "a.com", SiteURL: "https://a.com"}); got != "https://a.com" {
		t.Fatalf("给了完整地址就该照用：%q", got)
	}
	if got := wpInstallSiteURL(WordPressOptions{SiteDomain: "a.com", SiteURL: "   "}); got != "http://a.com" {
		t.Fatalf("只填空白也该回退成 http：%q", got)
	}
}
