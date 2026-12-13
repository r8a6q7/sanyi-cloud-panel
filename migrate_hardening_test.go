package main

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
	TemplateDir = filepath.Join("web", "templates")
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

	tmpl := getPageTemplate("migrate")
	if tmpl == nil {
		t.Fatal("搬迁页模板没加载出来")
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", PageData{IsAdmin: true}); err != nil {
		t.Fatalf("搬迁页渲染失败：%v", err)
	}
	html := buf.String()
	for _, want := range []string{"result-wrap", "rescan-btn", "从宝塔搬过来", "pkg-wrap"} {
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
// 宝塔的站常带几个无害软链接，整包拒了用户就卡在这，还不知道怎么改包。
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
