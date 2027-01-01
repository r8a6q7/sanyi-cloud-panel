package panel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
