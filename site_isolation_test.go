package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 站名变成用户名/池名的规则：点必须换掉（系统用户名不认点），
// 大写要压平（Linux 用户名大小写敏感，但混用只会带来困惑），超长要截。
func TestSisoKey(t *testing.T) {
	cases := map[string]string{
		"mysite":                "mysite",
		"my.site":               "my_site",
		"my-site":               "my-site",
		"MySite":                "mysite",
		"a.b.c":                 "a_b_c",
		strings.Repeat("a", 40): strings.Repeat("a", 29),
	}
	for in, want := range cases {
		if got := sisoKey(in); got != want {
			t.Errorf("sisoKey(%q) = %q，想要 %q", in, got, want)
		}
	}
	// 用户名长度不能超 32（Linux 上限），前缀 sw_ 占 3 个
	if n := len(sisoUserName(strings.Repeat("b", 40))); n > 32 {
		t.Errorf("超长站名算出来的用户名 %d 个字符，超过 Linux 的 32 上限", n)
	}
}

// 池文件是这套隔离的地基：user、socket、open_basedir 三样写错一样，
// 要么隔离没生效（还是共享身份），要么站直接 500（目录进不去）。
func TestSisoRenderPool(t *testing.T) {
	root := "/www/wwwroot/mysite"
	body := sisoRenderPool("my.site", root, "nginx", "nginx", 6)

	mustHave := []string{
		"[sanyi-my_site]",
		"user = sw_my_site",
		"group = sw_my_site",
		"listen = " + sisoSockPath("my.site"),
		"listen.owner = nginx",
		"listen.group = nginx",
		"listen.mode = 0660",
		"pm.max_children = 6",
		"php_admin_value[open_basedir] = " + root + ":/tmp",
	}
	for _, want := range mustHave {
		if !strings.Contains(body, want) {
			t.Errorf("池文件里少了「%s」\n实际内容：\n%s", want, body)
		}
	}
	// open_basedir 里绝不能出现别的站目录，也不能只写 /tmp 就完事
	if strings.Contains(body, "/www/wwwroot/other") {
		t.Error("池文件里出现了别人的站点目录")
	}
	// 池自己跑的 user 不能是 nginx——那样隔离等于没做
	if strings.Contains(body, "user = nginx") {
		t.Error("池的 user 还是 nginx，等于没隔离")
	}
}

// 每个站点自己算进程数，但不能低于 2（WordPress 一有并发就 502），
// 也不能高于 10（一个小站不该能把整机吃干）。
func TestSisoChildrenClamped(t *testing.T) {
	n := sisoChildren()
	if n < sisoMinChildren || n > sisoMaxChildren {
		t.Errorf("单站进程数 %d 超出 [%d,%d]", n, sisoMinChildren, sisoMaxChildren)
	}
}

// 这条是这次改动最要紧的回归：隔离的站必须用自己的 socket。
// 一旦这里退回全局池，页面上写着「独立运行」，实际上代码还是跟别人一个身份——
// 比不隔离更糟，因为用户以为已经安全了。
func TestSitePHPSockPicksOwnSocket(t *testing.T) {
	iso := Site{Name: "mysite", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 1}
	if got, want := sitePHPSock(iso), sisoSockPath("mysite"); got != want {
		t.Errorf("隔离站点拿到的是 %q，应该是它自己的 %q", got, want)
	}
	// 没隔离的站还是走全局那个（具体路径随机器变，只验"不是隔离 socket"）
	plain := Site{Name: "other", PHPEnabled: 1, PHPVersion: "8.3"}
	if got := sitePHPSock(plain); got == sisoSockPath("other") {
		t.Errorf("没隔离的站不该拿到隔离 socket，实际拿到 %q", got)
	}
}

// 渲染配置时要认 opts.Sock：这是所有「重发配置」路径把站点钉回自己池子的唯一通道。
func TestRenderNginxConfHonorsSock(t *testing.T) {
	sock := sisoSockPath("mysite")
	conf, err := renderNginxConf("mysite", "a.example.com", "/www/wwwroot/mysite", 80, 1, "8.3", false,
		nginxOpts{Sock: sock})
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	if !strings.Contains(conf, "fastcgi_pass unix:"+sock+";") {
		t.Errorf("配置里没把 PHP 指到站点自己的 socket\n%s", conf)
	}
	// 另半边：不传 Sock 时仍然按老规矩去本机找 PHP 的 socket，找不着就报错。
	// 这条测试机上没装 PHP，正好用来证明「传了 Sock 就不再依赖本机装没装 PHP」——
	// 上面那次渲染能成功，本身就是因为走了自己的 socket。
	if _, perr := renderNginxConf("plain", "b.example.com", "/www/wwwroot/plain", 80, 1, "8.3", false); perr == nil {
		t.Log("本机装了 PHP 8.3，跳过「找不着 socket」这半边")
	} else if !strings.Contains(perr.Error(), "socket") {
		t.Errorf("不传 Sock 时的报错跟 socket 无关，看是不是别的逻辑坏了：%v", perr)
	}
}

// 池文件的落地与清理都用临时目录验，别真去碰 /etc。
func TestSisoPoolFileLifecycle(t *testing.T) {
	dir := t.TempDir()
	oldPool, oldSock := sisoPoolDirFn, sisoSockDirFn
	sisoPoolDirFn = func() string { return dir }
	sisoSockDirFn = func() string { return dir }
	defer func() { sisoPoolDirFn, sisoSockDirFn = oldPool, oldSock }()

	if sisoInstalled("mysite") {
		t.Fatal("还没写就报有池")
	}
	path := sisoPoolPath("mysite")
	if err := os.WriteFile(path, []byte(sisoRenderPool("mysite", "/www/wwwroot/mysite", "nginx", "nginx", 4)), 0o644); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	if !sisoInstalled("mysite") {
		t.Error("写完了却说没有池")
	}
	if base := filepath.Base(path); base != "sanyi-mysite.conf" {
		t.Errorf("池文件名是 %q，应该是 sanyi-mysite.conf", base)
	}
}

// 站级 socket 绝不能被当成"整机 PHP 的 socket"。
// 这条是拿真机串台事故换来的：把站级 socket 摊在 /run/php-fpm/ 下，
// 扫描取第一个 .sock，结果 plain 站（没开隔离）被指到了 isotest 的池上。
func TestIsSiteScopedSock(t *testing.T) {
	yes := []string{
		"/run/php-fpm/sanyi-mysite.sock",
		"/run/php-fpm/sanyi/mysite.sock",
		sisoSockPath("any"),
	}
	for _, p := range yes {
		if !isSiteScopedSock(p) {
			t.Errorf("%q 应该认成站级 socket", p)
		}
	}
	no := []string{
		"/run/php-fpm/www.sock",
		"/run/php/php8.3-fpm.sock",
		"/var/opt/remi/php83/run/php-fpm/www.sock",
	}
	for _, p := range no {
		if isSiteScopedSock(p) {
			t.Errorf("%q 是整机 PHP 的 socket，不该被排掉", p)
		}
	}
}
