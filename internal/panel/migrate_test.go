package panel

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 migrate_hardening_test.go =====
// 备份包是外人给的。软链接指向 /etc/shadow 这类文件时，只要网站目录里
// 留下这个链接，nginx 默认会把目标内容原样吐出去。所以导入必须跳过它。
func TestCopyNoSymlinkSkipsLinks(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.WriteFile(filepath.Join(src, "index.php"), []byte("<?php echo 1;"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "wp-content"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "wp-content", "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/shadow", filepath.Join(src, "leak")); err != nil {
		t.Skip("这台机器不让建软链接，跳过")
	}
	if err := os.Symlink("index.php", filepath.Join(src, "inner")); err != nil {
		t.Fatal(err)
	}

	skipped, err := copyNoSymlink(src, dst)
	if err != nil {
		t.Fatalf("拷贝失败：%v", err)
	}
	if skipped != 2 {
		t.Fatalf("应该跳过 2 个软链接，实际 %d", skipped)
	}
	if _, err := os.Lstat(filepath.Join(dst, "leak")); err == nil {
		t.Fatal("指向 /etc/shadow 的软链接被带进来了")
	}
	if _, err := os.Lstat(filepath.Join(dst, "inner")); err == nil {
		t.Fatal("站内软链接也被带进来了")
	}
	// 普通文件和子目录必须原样过来
	if b, err := os.ReadFile(filepath.Join(dst, "index.php")); err != nil || string(b) != "<?php echo 1;" {
		t.Fatalf("普通文件没拷对：%v %q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(dst, "wp-content", "a.txt")); err != nil || string(b) != "hi" {
		t.Fatalf("子目录文件没拷对：%v", err)
	}
}

// server_name 里的占位写法不能当域名搬。
func TestBTNameUnusable(t *testing.T) {
	bad := []string{"_", "localhost", "*.example.com", "~^www\\d+\\.a\\.com$", ""}
	for _, v := range bad {
		if !btNameUnusable(v) {
			t.Fatalf("%q 应该判为不可用", v)
		}
	}
	good := []string{"a.com", "www.a.com", "shop.abc.cn"}
	for _, v := range good {
		if btNameUnusable(v) {
			t.Fatalf("%q 应该可用", v)
		}
	}
}

// 只有落在站点目录里面的 root 才采信，指向外面的一律不认。
func TestDoctRootInside(t *testing.T) {
	site := "/www/wwwroot/a.com"
	if !doctRootInside(site, "/www/wwwroot/a.com") {
		t.Fatal("站点目录本身应该算在里面")
	}
	if !doctRootInside(site, "/www/wwwroot/a.com/public") {
		t.Fatal("子目录应该算在里面")
	}
	if doctRootInside(site, "/www/wwwroot/a.com-evil") {
		t.Fatal("同前缀但不同的目录不能算在里面")
	}
	if doctRootInside(site, "/etc") {
		t.Fatal("系统目录不能算在里面")
	}
	if doctRootInside(site, "/www/wwwroot/a.com/../b.com") {
		t.Fatal("用 .. 跳出去的不算")
	}
}

// nginx 用哪当根：框架站用 DocRoot，普通站用 RootPath。
func TestSiteDocRoot(t *testing.T) {
	if got := siteDocRoot(Site{RootPath: "/www/wwwroot/a.com"}); got != "/www/wwwroot/a.com" {
		t.Fatalf("没 DocRoot 时应该用 RootPath，得到 %s", got)
	}
	if got := siteDocRoot(Site{RootPath: "/www/wwwroot/a.com", DocRoot: "/www/wwwroot/a.com/public"}); got != "/www/wwwroot/a.com/public" {
		t.Fatalf("有 DocRoot 时应该用它，得到 %s", got)
	}
}

// 从 nginx 配置里读 root，顺带确认注释行不会被误认。
func TestBTRootRe(t *testing.T) {
	conf := []byte("# root /wrong;\nserver {\n    root /www/wwwroot/a.com/public;\n    index index.php;\n}\n")
	m := btRootRe.FindSubmatch(conf)
	if m == nil {
		t.Fatal("没读到 root")
	}
	if got := string(m[1]); got != "/www/wwwroot/a.com/public" {
		t.Fatalf("读到的 root 不对：%s", got)
	}
}

// 单文件 .gz 解压必须掐上限，不能被压缩比撑爆磁盘。
func TestGunzipRespectsLimit(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.sql.gz")
	// 2.2GB 的 0 字节压成几十 MB，超过 2GB 上限必须被拦。
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	chunk := make([]byte, 1<<20)
	for i := 0; i < 2250; i++ {
		if _, err := gz.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	dst := filepath.Join(dir, "big.sql")
	if err := gunzipFile(src, dst); err == nil {
		t.Fatalf("超过 2GB 的包应该被拦住，实际放行了")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("被拦住时不该留下半个文件")
	}
}

// 页面模板是运行时从磁盘读的，语法错了不会有编译错误，
// 只会在打开页面那一瞬间 500。这里直接渲染一遍兜住。
func TestMigratePageRenders(t *testing.T) {
	// go test 的二进制不在仓库里，默认目录下没有 web/templates。
	// 这里指回仓库，用完还原，别影响别的测试。
	oldDir := TemplateDir
	TemplateDir = filepath.Join("..", "..", "web", "templates")
	tmplMu.Lock()
	pageTmpls["migrate"] = nil
	delete(pageTmpls, "migrate")
	baseContent = ""
	tmplMu.Unlock()
	defer func() {
		TemplateDir = oldDir
		tmplMu.Lock()
		delete(pageTmpls, "migrate")
		baseContent = ""
		tmplMu.Unlock()
	}()

	tmpl, err := getPageTemplate("migrate")
	if err != nil {
		t.Fatalf("搬迁页模板没加载出来：%v", err)
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", PageData{IsAdmin: true}); err != nil {
		t.Fatalf("搬迁页渲染失败：%v", err)
	}
	html := buf.String()
	for _, want := range []string{"result-wrap", "rescan-btn", "从其他面板搬过来", "pkg-wrap"} {
		if !strings.Contains(html, want) {
			t.Fatalf("页面里缺 %q，说明模板被改坏了", want)
		}
	}
}

// safeToken 是所有拼路径、拼配置的入口。它一松，后面全塌。
func TestSafeToken(t *testing.T) {
	bad := []string{"", "..", "...", ".", "a/b", "a b", "a;b", "a\nb", "a'b", `a"b`, "a\\b", "中文", strings.Repeat("a", 200)}
	for _, v := range bad {
		if safeToken(v) {
			t.Fatalf("%q 应该被拒", v)
		}
	}
	good := []string{"a.com", "www_shop-1", "site123", "a..b"}
	for _, v := range good {
		if !safeToken(v) {
			t.Fatalf("%q 应该放行", v)
		}
	}
}

// 搬迁包里的软链接要"跳过"而不是"整包拒绝"：
// 旧面板的站常带几个无害软链接，整包拒了用户就卡在这，还不知道怎么改包。
func TestExtractTarGzSkipLinks(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "p.tar.gz")
	f, err := os.Create(pkg)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	add := func(name, body string, mode int64, typ byte, link string) {
		h := &tar.Header{Name: name, Mode: mode, Typeflag: typ, Linkname: link}
		if typ == tar.TypeReg {
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("www.a.com/", "", 0o755, tar.TypeDir, "")
	add("www.a.com/index.php", "<?php echo 1;", 0o644, tar.TypeReg, "")
	add("www.a.com/leak", "", 0o777, tar.TypeSymlink, "/etc/shadow")
	add("www.a.com/up", "", 0o777, tar.TypeSymlink, "../../../etc")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	out := t.TempDir()
	if _, err := extractTarGz(pkg, out, true); err != nil {
		t.Fatalf("带软链接的包应该能解开（跳过链接），实际报错：%v", err)
	}
	if _, err := os.Lstat(filepath.Join(out, "www.a.com", "leak")); err == nil {
		t.Fatal("指向 /etc/shadow 的链接被落盘了")
	}
	if _, err := os.Lstat(filepath.Join(out, "www.a.com", "up")); err == nil {
		t.Fatal("越界相对链接被落盘了")
	}
	if b, err := os.ReadFile(filepath.Join(out, "www.a.com", "index.php")); err != nil || string(b) != "<?php echo 1;" {
		t.Fatalf("正常文件没解开：%v", err)
	}

	// 反过来：自己的备份包要保留站内软链接
	if _, err := extractTarGz(pkg, t.TempDir(), false); err == nil {
		t.Fatal("不跳过时，越界链接应该整包拒绝")
	}
}

// 框架站的网站根在备份清单里必须存成相对段。
// 存绝对路径的话，包导到另一台机器上就指到一个不存在的地方，站直接 404。
func TestDocSubRoundTrip(t *testing.T) {
	s := Site{Name: "a.com", RootPath: "/www/wwwroot/a.com", DocRoot: "/www/wwwroot/a.com/public"}
	if got := docSubOf(s); got != "public" {
		t.Fatalf("应该得到 public，实际 %q", got)
	}
	// 普通站
	if got := docSubOf(Site{Name: "b.com", RootPath: "/www/wwwroot/b.com"}); got != "" {
		t.Fatalf("普通站不该有 doc_sub，实际 %q", got)
	}
	// 根在站点目录外面：当没有，别把绝对路径写进清单
	if got := docSubOf(Site{Name: "c.com", RootPath: "/www/wwwroot/c.com", DocRoot: "/etc"}); got != "" {
		t.Fatalf("站点目录外的根不该被写进清单，实际 %q", got)
	}
}

func TestDocSubSafe(t *testing.T) {
	bad := []string{"", "/etc", "../etc", "../../etc/passwd", "a/../../b"}
	for _, v := range bad {
		if docSubSafe(v) {
			t.Fatalf("%q 应该被拒", v)
		}
	}
	good := []string{"public", "web/public", "www"}
	for _, v := range good {
		if !docSubSafe(v) {
			t.Fatalf("%q 应该放行", v)
		}
	}
}

func TestTrimQuotes(t *testing.T) {
	cases := map[string]string{
		`"/www/a"`: "/www/a",
		`'/www/a'`: "/www/a",
		`/www/a`:   "/www/a",
		`"/www/a`:  `"/www/a`,
		`""`:       "",
	}
	for in, want := range cases {
		if got := trimQuotes(in); got != want {
			t.Fatalf("trimQuotes(%q) = %q，想要 %q", in, got, want)
		}
	}
}

// 导入时认出的框架站根，必须同时写进台账，否则改一次站设置就被打回站点目录。
func TestPickImportDocRoot(t *testing.T) {
	root := t.TempDir()
	if got := pickImportDocRoot(root); got != root {
		t.Fatalf("空目录应该返回站点目录，得到 %s", got)
	}
	_ = os.WriteFile(filepath.Join(root, "index.php"), []byte("x"), 0o644)
	if got := pickImportDocRoot(root); got != root {
		t.Fatalf("根上有 index.php 应该用根，得到 %s", got)
	}

	root2 := t.TempDir()
	pub := filepath.Join(root2, "public")
	_ = os.MkdirAll(pub, 0o755)
	_ = os.WriteFile(filepath.Join(pub, "index.php"), []byte("x"), 0o644)
	if got := pickImportDocRoot(root2); got != pub {
		t.Fatalf("只有 public 里有入口时应该用 public，得到 %s", got)
	}
}

// 纯静态站的配置必须把 .php 挡掉，否则 config.php 会被当文件下载。
func TestStaticConfBlocksPHP(t *testing.T) {
	conf, err := renderNginxConf("a.com", "a.com", "/www/wwwroot/a.com", 80, 0, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf, `\.(php|phtml|phar|php[0-9])$ {`) || !strings.Contains(conf, "return 404;") {
		t.Fatalf("静态站配置没有挡住 .php：\n%s", conf)
	}
	if strings.Contains(conf, "fastcgi_pass") {
		t.Fatalf("静态站不该接 fastcgi：\n%s", conf)
	}

	conf2, err := renderNginxConfAdopt("b.com", "b.com", "/www/wwwroot/b.com", 80, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf2, "return 404;") || strings.Contains(conf2, "fastcgi_pass") {
		t.Fatalf("接管的静态站也没挡住 .php：\n%s", conf2)
	}
}

// 入口在 public 里的框架站，必须判成 PHP 站。
func TestFileHasPHPNested(t *testing.T) {
	root := t.TempDir()
	if fileHasPHP(root) {
		t.Fatal("空目录不该判成 PHP")
	}
	_ = os.WriteFile(filepath.Join(root, "index.html"), []byte("x"), 0o644)
	if fileHasPHP(root) {
		t.Fatal("只有 html 不该判成 PHP")
	}
	pub := filepath.Join(root, "public")
	_ = os.MkdirAll(pub, 0o755)
	_ = os.WriteFile(filepath.Join(pub, "index.php"), []byte("x"), 0o644)
	if !fileHasPHP(root) {
		t.Fatal("public/index.php 应该判成 PHP 站")
	}
}

// 升级后补配置：只认缺 php 段的面板生成文件。
func TestConfMissingPHPGuard(t *testing.T) {
	static := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    root /www/wwwroot/a.com;\n}\n")
	if !confMissingPHPGuard(static) {
		t.Fatal("没有 php 段的老配置应该被判为要补")
	}
	fixed := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    location ~ \\.php$ {\n        return 404;\n    }\n}\n")
	if confMissingPHPGuard(fixed) {
		t.Fatal("已经有 php 段的配置不该再动")
	}
	// 老模板：有 fastcgi_pass 但没有 try_files 与上传目录拦截，属于"看着有守卫、其实没有"，
	// 必须判成要补，否则存量站的图片马漏洞永远补不上。
	oldTpl := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    location ~ \\.php$ {\n        fastcgi_pass unix:/run/php-fpm/www.sock;\n        include fastcgi_params;\n    }\n}\n")
	if !confMissingPHPGuard(oldTpl) {
		t.Fatal("老模板缺 try_files，应该被判为要补")
	}
	// 新模板：补过之后不该反复判缺（否则每次启动都重写全部配置再 reload）。
	newTpl, nerr := renderNginxConf("a.com", "a.com", "/www/wwwroot/a.com", 80, 1, "8.3", false, nginxOpts{Sock: "/run/php-fpm/www.sock"})
	if nerr != nil {
		t.Fatal(nerr)
	}
	if confMissingPHPGuard([]byte(newTpl)) {
		t.Fatalf("新模板不该再被判缺段：\n%s", newTpl)
	}
}

// 兜底配置必须挡住未绑定域名，并且不能碰 ACME 验证路径。
func TestRenderDefaultConf(t *testing.T) {
	c := renderDefaultConf(true)
	if !strings.Contains(c, "listen 80 default_server;") {
		t.Fatalf("兜底 server 没声明 default_server：\n%s", c)
	}
	if !strings.Contains(c, "server_name sanyi-unbound.invalid;") {
		t.Fatalf("兜底 server 没写一个只给自己用的 server_name：\n%s", c)
	}
	if !strings.Contains(c, "acme-challenge") {
		t.Fatalf("兜底把证书验证路径也挡了，证书会签不下来：\n%s", c)
	}
	if !strings.Contains(c, "return 404") {
		t.Fatalf("兜底没返回 404：\n%s", c)
	}
	// 有无域名站占 80 时必须让位，否则两个 default_server 让 nginx -t 失败
	y := renderDefaultConf(false)
	if strings.Contains(y, "default_server") {
		t.Fatalf("让位版兜底不能带 default_server：\n%s", y)
	}
}

// ===== 原 migrate_test.go =====
// 这一组测的是"认包"这件事。搬迁最容易出的事故不是技术故障，
// 是认错了：把 A 站的文件导成 B 站，或者把网站当数据库导。
// 所以每个判断都要有测试按住。

func TestGuessSiteNameFromBtBackup(t *testing.T) {
	cases := []struct{ in, want string }{
		{"www.example.com_20250101_120000_abc123.tar.gz", "www.example.com"},
		{"shop.foo.cn_20241231_235959_x9.tar.gz", "shop.foo.cn"},
		{"example.com_20250101_120000_abc.zip", "example.com"},
		{"mysite_20250101_120000_abc.tar.gz", "mysite"},
		{"example.com.tar.gz", "example.com"},
	}
	for _, c := range cases {
		if got := guessSiteName(c.in); got != c.want {
			t.Errorf("guessSiteName(%q) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

func TestGuessDBNameFromBtBackup(t *testing.T) {
	cases := []struct{ in, want string }{
		{"wordpress_20250101_120000_abc.sql.gz", "wordpress"},
		{"my_shop_db_20250101_120000_x.sql", "my_shop_db"},
		{"wordpress.sql", "wordpress"},
	}
	for _, c := range cases {
		if got := guessDBName(c.in); got != c.want {
			t.Errorf("guessDBName(%q) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

// 库里带横线的名字是不合法的（会被拼进 SQL 标识符），猜出来也得挡住
func TestGuessDBNameRejectsBadIdent(t *testing.T) {
	for _, in := range []string{"My-Bad-Name_20250101_120000_x.sql", "123_20250101_120000_x.sql"} {
		if got := guessDBName(in); got != "" && !validDbIdent(got) {
			t.Errorf("guessDBName(%q) = %q 不是合法库名，不该返回", in, got)
		}
	}
}

func TestParseWpConfig(t *testing.T) {
	raw := []byte(`<?php
define( 'DB_NAME', 'wp_shop' );
define( 'DB_USER', 'wp_user' );
define( 'DB_PASSWORD', 'p@ss-w0rd' );
define( 'DB_HOST', 'localhost' );
$table_prefix = 'wp_';
`)
	name, user, pass := parseWpConfig(raw)
	if name != "wp_shop" || user != "wp_user" || pass != "p@ss-w0rd" {
		t.Fatalf("解析结果不对：name=%q user=%q pass=%q", name, user, pass)
	}
}

// 单引号双引号两种写法都要认：有的主题/插件会改写这行
func TestParseWpConfigDoubleQuote(t *testing.T) {
	raw := []byte(`define("DB_NAME", "site2"); define("DB_PASSWORD", "x");`)
	name, _, pass := parseWpConfig(raw)
	if name != "site2" || pass != "x" {
		t.Fatalf("双引号没认出来：%q %q", name, pass)
	}
}

// 读不出来的配置不能瞎猜，返回空让调用方去问人
func TestParseWpConfigMissing(t *testing.T) {
	if n, u, p := parseWpConfig([]byte("<?php // nothing here")); n != "" || u != "" || p != "" {
		t.Fatalf("没有配置时不该返回内容，实际 %q %q %q", n, u, p)
	}
}

func TestBTPhpVersionOf(t *testing.T) {
	cases := map[string]string{
		"include enable-php-74.conf;":                        "7.4",
		"include enable-php-83.conf;":                        "8.3",
		"fastcgi_pass unix:/tmp/php-cgi-72.sock;":            "7.2",
		"fastcgi_pass unix:/www/server/php/81/var/run/x.pid": "8.1",
		"nothing here": "",
	}
	for in, want := range cases {
		if got := btPHPVersionOf([]byte(in)); got != want {
			t.Errorf("btPHPVersionOf(%q) = %q，想要 %q", in, got, want)
		}
	}
}

func TestBTPhpVersionMustNotConfuseVersions(t *testing.T) {
	// 74 不能读成 7.4 以外的东西（比如被当成 4 或者 74）
	got := btPHPVersionOf([]byte("include enable-php-74.conf;"))
	if got != "7.4" {
		t.Fatalf("7.4 版本读错：%q", got)
	}
	got = btPHPVersionOf([]byte("include enable-php-80.conf;"))
	if got != "8.0" {
		t.Fatalf("8.0 版本读错：%q", got)
	}
}

// ---------- 解包安全 ----------

// zip 里的越界路径必须拦住。这条测试是真防线：
// 把它拆了，一个恶意包就能往 /etc 里写东西。
func TestExtractZipRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	zpath := filepath.Join(dir, "evil.zip")
	writeTestZip(t, zpath, map[string]string{
		"../escaped.txt": "pwned",
	})
	dest := filepath.Join(dir, "out")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := extractZip(zpath, dest)
	if err == nil {
		t.Fatal("越界路径必须被拒绝，实际通过了")
	}
	if _, serr := os.Stat(filepath.Join(dir, "escaped.txt")); serr == nil {
		t.Fatal("文件被写到解压目录外面去了")
	}
}

func TestExtractZipHappyPath(t *testing.T) {
	dir := t.TempDir()
	zpath := filepath.Join(dir, "ok.zip")
	writeTestZip(t, zpath, map[string]string{
		"www.example.com/index.php":     "<?php echo 1;",
		"www.example.com/wp-config.php": "<?php define('DB_NAME','a');",
	})
	dest := filepath.Join(dir, "out")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := extractZip(zpath, dest); err != nil {
		t.Fatalf("正常包不该失败：%v", err)
	}
	got := filepath.Join(dest, "www.example.com", "index.php")
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("文件没解出来：%v", err)
	}
}

// ---------- 认包 ----------

func TestInspectDirDetectsSite(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "www.example.com")
	mustWrite(t, filepath.Join(root, "index.php"), "<?php")
	mustWrite(t, filepath.Join(root, "wp-config.php"), "<?php")
	hasSQL, hasIndex, n := inspectDir(root)
	if hasSQL || !hasIndex || n < 2 {
		t.Fatalf("应该认成网站：hasSQL=%v hasIndex=%v n=%d", hasSQL, hasIndex, n)
	}
}

func TestInspectDirDetectsSQL(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "dump.sql"), "CREATE TABLE x(id int);")
	hasSQL, hasIndex, _ := inspectDir(dir)
	if !hasSQL || hasIndex {
		t.Fatalf("应该认成数据库：hasSQL=%v hasIndex=%v", hasSQL, hasIndex)
	}
}

// 光有一个 readme 不算网站，别把乱七八糟的包认成站
func TestInspectDirUnknown(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "readme.txt"), "hello")
	hasSQL, hasIndex, _ := inspectDir(dir)
	if hasSQL || hasIndex {
		t.Fatalf("不该认出网站或数据库：hasSQL=%v hasIndex=%v", hasSQL, hasIndex)
	}
}

// ---------- 伪静态内联 ----------

// 旧面板的 rewrite 文件本身就是一个完整的 location 块。
// 直接拼进配置里不能把 location 挤成两个——那份配置 nginx 会直接不认。
func TestRenderAdoptConfUsesRewriteInsteadOfDefaultLocation(t *testing.T) {
	rewrite := "location / {\n    if (!-f $request_filename) {\n        rewrite ^(.*)$ /index.php last;\n    }\n}"
	conf, err := renderNginxConfAdopt("site1", "a.com", "/www/wwwroot/site1", 80, false, "", rewrite)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(conf, "location /") != 1 {
		t.Fatalf("location / 应该只有一个，实际配置：\n%s", conf)
	}
	if !strings.Contains(conf, "rewrite ^(.*)$ /index.php last;") {
		t.Fatalf("伪静态规则没带过来：\n%s", conf)
	}
	// 只看 location / 这一段：静态缓存那个 location 自带 try_files 是正常的
	// （它要保证文件不存在时回 404，而不是被 php 段接走），不能一棍子全禁。
	iLoc := strings.Index(conf, "location / {")
	if iLoc >= 0 {
		seg := conf[iLoc:]
		if jEnd := strings.Index(seg, "\n    }"); jEnd >= 0 {
			seg = seg[:jEnd]
		}
		if strings.Contains(seg, "try_files") {
			t.Fatal("用了原规则就该去掉 location / 里默认的 try_files，否则两条规则打架")
		}
	}
}

func TestRenderAdoptConfFallsBackToDefault(t *testing.T) {
	conf, err := renderNginxConfAdopt("site1", "a.com", "/www/wwwroot/site1", 80, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf, "try_files") {
		t.Fatalf("没有原规则时应该用默认的 try_files：\n%s", conf)
	}
}

// 带 server { 的整段配置不能内联，塞进去必坏
func TestRewriteUsable(t *testing.T) {
	if rewriteUsable("server {\n listen 80;\n}") {
		t.Fatal("带 server 块的整段配置不该被内联")
	}
	if !rewriteUsable("location / {\n rewrite ^ /index.php last;\n}") {
		t.Fatal("正常的 location 块应该能用")
	}
	if rewriteUsable("") {
		t.Fatal("空内容不该算作可用规则")
	}
	// 超长的东西多半不是伪静态规则，别硬塞
	if rewriteUsable(strings.Repeat("x", maxRewriteBytes+1)) {
		t.Fatal("超长内容不该内联")
	}
}

func TestIndentText(t *testing.T) {
	got := indentText("a\nb\n\nc\n", "  ")
	want := "  a\n  b\n\n  c"
	if got != want {
		t.Fatalf("缩进不对：%q", got)
	}
}

// ---------- 名字校验 ----------

func TestLooksLikeDomain(t *testing.T) {
	yes := []string{"a.com", "www.example.com", "shop.foo.com.cn"}
	no := []string{"", "mysite", "a", "..", "../etc", "a b.com"}
	for _, s := range yes {
		if !looksLikeDomain(s) {
			t.Errorf("%q 应该认成域名", s)
		}
	}
	for _, s := range no {
		if looksLikeDomain(s) {
			t.Errorf("%q 不该认成域名", s)
		}
	}
}

// ---------- 小工具 ----------

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTestZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

// 先接管站、再接管它的库是最正常的顺序。站接管完就从"待接管列表"里消失了，
// 如果密码索引也只扫待接管的站，那这个库就永远认不出密码。
// 这条测试按住的就是这个顺序问题。
func TestCollectDBPasswordsIncludesAdoptedSites(t *testing.T) {
	dir := t.TempDir()
	old := NginxWebRoot
	NginxWebRoot = dir
	defer func() { NginxWebRoot = old }()

	// 一个"已经登记进台账"的站（这里不需要真台账，只要目录在）
	mustWrite(t, filepath.Join(dir, "taken.com", "wp-config.php"),
		"<?php define('DB_NAME','taken_db'); define('DB_USER','taken_u'); define('DB_PASSWORD','pw1');")

	creds := collectDBPasswords()
	c, ok := creds["taken_db"]
	if !ok {
		t.Fatal("已经接管的站的库密码也必须在索引里，否则这个库永远接管不了")
	}
	if c.DBUser != "taken_u" || c.DBPass != "pw1" {
		t.Fatalf("密码读错：%+v", c)
	}
}

// 目录名不合法的（比如带空格、带 ..）不许进索引——它会被拼进路径
func TestCollectDBPasswordsSkipsBadDirNames(t *testing.T) {
	dir := t.TempDir()
	old := NginxWebRoot
	NginxWebRoot = dir
	defer func() { NginxWebRoot = old }()

	mustWrite(t, filepath.Join(dir, "ok.com", "wp-config.php"),
		"<?php define('DB_NAME','okdb'); define('DB_USER','u'); define('DB_PASSWORD','p');")
	if err := os.MkdirAll(filepath.Join(dir, "bad name"), 0o755); err != nil {
		t.Fatal(err)
	}
	creds := collectDBPasswords()
	if _, ok := creds["okdb"]; !ok {
		t.Fatal("正常站点应该被收录")
	}
	if len(creds) != 1 {
		t.Fatalf("不合法目录名不该进索引，实际收录 %d 条", len(creds))
	}
}

// 单文件 SQL 也必须落到 xdir 里。
// 之前它走了另一条路，结果是：上传时认出来了，点导入却报"包已经清理掉了"。
func TestSniffSingleSQLGoesIntoXdir(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "pkg")
	mustWrite(t, pkg, "CREATE TABLE t(id int);")
	p, err := sniffBtPackage(pkg, "shopdb_20250101_120000_x.sql", "shopdb_20250101_120000_x.sql")
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != "db" || p.Name != "shopdb" {
		t.Fatalf("认错了：kind=%q name=%q", p.Kind, p.Name)
	}
	if _, err := os.Stat(filepath.Join(dir, "x", "shopdb_20250101_120000_x.sql")); err != nil {
		t.Fatalf("SQL 必须落在 x 目录里，否则导入时找不到：%v", err)
	}
}

func TestSniffSQLGzGoesIntoXdir(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "pkg")
	// 写一个真的 gzip
	f, err := os.Create(pkg)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	if _, err := zw.Write([]byte("CREATE TABLE t(id int);")); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	f.Close()

	p, err := sniffBtPackage(pkg, "mydb_20250101_120000_x.sql.gz", "mydb_20250101_120000_x.sql.gz")
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != "db" || p.Name != "mydb" {
		t.Fatalf("认错了：kind=%q name=%q", p.Kind, p.Name)
	}
	if _, err := os.Stat(filepath.Join(dir, "x", "mydb_20250101_120000_x.sql.gz")); err != nil {
		t.Fatalf(".sql.gz 也必须落在 x 目录里：%v", err)
	}
}

func TestSniffRejectsUnknownExt(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "pkg")
	mustWrite(t, pkg, "whatever")
	if _, err := sniffBtPackage(pkg, "readme.txt", "readme.txt"); err == nil {
		t.Fatal("不认识的格式必须拒绝，不能让它往下走")
	}
}

// ===== 原 migrate_fleet_test.go =====
// 整机搬迁比单站导入更危险：一次动的是整台机器的所有站。
// 所以这里测的全是"宁可少搬，也不能搬错/搬坏"的边界。

func TestReadFleetManifest(t *testing.T) {
	good := `{"format":"sanyi-migrate-1","from":"old-box","sites":[{"name":"a.com","domains":["a.com"],"root":"/www/wwwroot/a.com","php":"83","dbs":["sanyi_a"],"cert":1}],"dbs":[{"name":"sanyi_a","file":"dbs/sanyi_a.sql.gz"}]}`

	// 1) 根目录直接有清单
	d1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(d1, "manifest.json"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	mf, dir, err := readFleetManifest(d1)
	if err != nil || mf == nil {
		t.Fatalf("根目录有清单却读不出来：%v", err)
	}
	if len(mf.Sites) != 1 || mf.Sites[0].Name != "a.com" || dir != d1 {
		t.Fatalf("读出来的内容不对：%+v dir=%s", mf, dir)
	}

	// 2) 旧面板的包习惯多套一层目录
	d2 := t.TempDir()
	inner := filepath.Join(d2, "sanyi-migrate-20261214")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "manifest.json"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if mf2, dir2, err := readFleetManifest(d2); err != nil || mf2 == nil || dir2 != inner {
		t.Fatalf("套一层目录就读不出来：%v dir=%s", err, dir2)
	}

	// 3) format 不是我们的：不能硬导
	d3 := t.TempDir()
	other := `{"format":"someone-else","sites":[{"name":"x"}]}`
	if err := os.WriteFile(filepath.Join(d3, "manifest.json"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readFleetManifest(d3); err == nil {
		t.Fatal("别人的格式也被认成整机包了，会导出一堆乱七八糟的东西")
	}

	// 4) 完全没有清单
	if _, _, err := readFleetManifest(t.TempDir()); err == nil {
		t.Fatal("空目录也返回成功？")
	}
}

func TestPickFleetDomain(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"a.com"}, "a.com"},
		{[]string{"A.COM", "www.a.com"}, "a.com"},
		{[]string{"_"}, ""},                  // 默认站，不是域名
		{[]string{"*.a.com"}, ""},            // 通配符不能当站点域名
		{[]string{"a.com:8080"}, ""},         // 带端口
		{[]string{"1.2.3.4"}, "1.2.3.4"},     // IP 可以
		{[]string{"", "  ", "b.cn"}, "b.cn"}, // 空的跳过
		{[]string{"not a domain"}, ""},       // 中间有空格
		{[]string{}, ""},                     // 压根没写
	}
	for _, c := range cases {
		got := pickFleetDomain(fleetSiteIn{Domains: c.in})
		if got != c.want {
			t.Errorf("pickFleetDomain(%v) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

func TestFleetTaken(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{ID: 1, Name: "a.com", Domain: "a.com"}}
		db.Dbs = []Database{{ID: 1, Name: "sanyi_a"}}

		if !fleetNameTaken("a.com") {
			t.Error("同名站没认出来，会覆盖用户的站")
		}
		if !fleetNameTaken("A.COM") {
			t.Error("大小写不同也是同一个站")
		}
		if fleetNameTaken("b.com") {
			t.Error("不存在的站被当成冲突了")
		}
		if !fleetDomainTaken("a.com") {
			t.Error("同域名没拦住，nginx 两个 server 抢同一域名")
		}
		if fleetDomainTaken("") {
			t.Error("空域名不该算冲突（按 IP 访问的站很常见）")
		}
		if !fleetDBTaken("sanyi_a") {
			t.Error("同名库没拦住，导入会撞库名已存在")
		}
		if fleetDBTaken("sanyi_b") {
			t.Error("不存在的库被当成冲突了")
		}
	})
}

// 造一对自签证书，返回证书 PEM 和私钥 PEM。
func mkSelfSigned(t *testing.T, cn string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return string(certPEM), string(keyPEM)
}

func TestImportBtCert(t *testing.T) {
	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	withTestDB(t, func() {
		certPEM, keyPEM := mkSelfSigned(t, "a.com")

		// 1) 缺私钥：必须拒绝，不能只装半个
		d1 := t.TempDir()
		_ = os.WriteFile(filepath.Join(d1, "fullchain.pem"), []byte(certPEM), 0o600)
		if _, err := importBtCert(d1, "a.com"); err == nil {
			t.Fatal("只有证书没有私钥也装上了？")
		}

		// 2) 证书和私钥不是一对：必须拒绝
		//    装错了 nginx -t 过不了，整台机器的所有站一起起不来
		_, key2 := mkSelfSigned(t, "b.com")
		d2 := t.TempDir()
		_ = os.WriteFile(filepath.Join(d2, "fullchain.pem"), []byte(certPEM), 0o600)
		_ = os.WriteFile(filepath.Join(d2, "privkey.pem"), []byte(key2), 0o600)
		if _, err := importBtCert(d2, "a.com"); err == nil {
			t.Fatal("私钥和证书不是一对也被装了，这会把 nginx 弄崩")
		}

		// 3) 正常一对：装上、落盘、进台账
		d3 := t.TempDir()
		_ = os.WriteFile(filepath.Join(d3, "fullchain.pem"), []byte(certPEM), 0o600)
		_ = os.WriteFile(filepath.Join(d3, "privkey.pem"), []byte(keyPEM), 0o600)
		if _, err := importBtCert(d3, "a.com"); err != nil {
			t.Fatalf("正常证书装不上：%v", err)
		}
		cp := filepath.Join(sslDirFor("a.com"), "fullchain.pem")
		kp := filepath.Join(sslDirFor("a.com"), "key.pem")
		if _, err := os.Stat(cp); err != nil {
			t.Fatal("证书没落到 ssl 目录")
		}
		// 旧面板叫 privkey.pem，我们统一叫 key.pem
		if _, err := os.Stat(kp); err != nil {
			t.Fatal("私钥没按我们的命名 key.pem 落盘")
		}
		found := false
		for _, c := range db.Certs {
			if c.Domain == "a.com" && c.Status == "valid" && c.CertPath == cp {
				found = true
			}
		}
		if !found {
			t.Fatal("证书装上了但没进台账，SSL 页看不到")
		}

		// 4) 同一个域名再导一次：更新那一条，不该堆两条
		if _, err := importBtCert(d3, "a.com"); err != nil {
			t.Fatalf("重复导入报错了：%v", err)
		}
		n := 0
		for _, c := range db.Certs {
			if strings.EqualFold(c.Domain, "a.com") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("同域名证书堆了 %d 条，SSL 页会重复显示", n)
		}
	})
}

func TestFleetDBSkip(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{{ID: 1, Name: "in_ledger"}}
		real := map[string]bool{"really_there": true}

		if why := fleetDBSkip("in_ledger", real); why == "" {
			t.Error("台账里有的库没跳过，导入会撞库名已存在")
		}
		// 台账没有、数据库里真有——这是最容易漏的一种：用户以前手工建过库
		if why := fleetDBSkip("really_there", real); why == "" {
			t.Error("数据库里真有的库没跳过，会把现有数据灌进去")
		}
		if why := fleetDBSkip("brand_new", real); why != "" {
			t.Errorf("新库被当成冲突了：%s", why)
		}
		// 查不到真实库列表时（数据库挂了），只能靠台账判断，不能因为这个直接全跳过
		if why := fleetDBSkip("brand_new", nil); why != "" {
			t.Errorf("真实列表不可用时不该拦新库：%s", why)
		}
	})
}
