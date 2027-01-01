package panel

import (
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
