package panel

// 共享身份：把 PHP 从网页服务器身份里拆出来，这几条都是"写错就静默出错"的地方。
//
// 最贵的一条是第 3 条：网站文件的属组给错人，隔离站的目录就又能被共用身份的站
// 读到，界面照样显示"独立运行"——看起来最安全的时候最不安全。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 1) 换身份只动 user / group 两行，别人调过的并发数、监听地址一个字都不能变。
func TestSetPoolIdentityOnlyTouchesUserGroup(t *testing.T) {
	raw := "; 手写的注释\n[www]\nuser = nginx\ngroup = nginx\nlisten = /run/php-fpm/www.sock\npm.max_children = 37\n"
	next, changed := setPoolIdentity(raw, "sw_shared")
	if !changed {
		t.Fatal("应该算改了")
	}
	for _, want := range []string{
		"user = sw_shared", "group = sw_shared",
		"pm.max_children = 37", "listen = /run/php-fpm/www.sock", "; 手写的注释",
	} {
		if !strings.Contains(next, want) {
			t.Fatalf("改完少了 %q：\n%s", want, next)
		}
	}
	if strings.Contains(next, "user = nginx") || strings.Contains(next, "group = nginx") {
		t.Fatalf("老身份还在：\n%s", next)
	}
	// 已经是目标身份就不该报"改了"——不然后台任务每次都当真去写盘、reload。
	if _, again := setPoolIdentity(next, "sw_shared"); again {
		t.Fatal("已经是目标身份却报改了")
	}
}

//  2. 池里没有 user / group 行时要补上：没有 user 行的池，php-fpm 会用 master 的
//     身份（root）跑，比共用更糟。
func TestSetPoolIdentityAddsMissingKeys(t *testing.T) {
	raw := "[www]\nlisten = /run/php-fpm/www.sock\n"
	next, changed := setPoolIdentity(raw, "sw_shared")
	if !changed {
		t.Fatal("补了行就该算改了")
	}
	if !strings.Contains(next, "user = sw_shared") || !strings.Contains(next, "group = sw_shared") {
		t.Fatalf("没补上 user/group：\n%s", next)
	}
	// user 必须在 group 前面：php-fpm 读到 group 时 user 还没定，会当成默认值。
	if strings.Index(next, "user = ") > strings.Index(next, "group = ") {
		t.Fatalf("user 应该排在 group 前面：\n%s", next)
	}
}

//  3. 隔离站的属组必须问"网页服务器是谁"，不能问"PHP 是谁"。
//     这两个身份拆开之后还混用，隔离站的属组就变成 PHP 自己的组，
//     共用身份的所有站立刻又能读它——隔离白做。
func TestIsolatedTreeGroupUsesWebServerNotPHP(t *testing.T) {
	oldSrvDetect, oldPHPDetect := webSrvDetect, phpAccDetect
	defer func() { webSrvDetect, phpAccDetect = oldSrvDetect, oldPHPDetect; resetWebAccounts() }()

	webSrvDetect = func() *webAccount { return &webAccount{Name: "nginx", UID: 994, GID: 994} }
	phpAccDetect = func() *webAccount { return &webAccount{Name: "sw_shared", UID: 1001, GID: 1001} }
	resetWebAccounts()

	if a := webServerInfo(); a == nil || a.Name != "nginx" {
		t.Fatalf("网页服务器身份认错了：%v", a)
	}
	if a := webUserInfo(); a == nil || a.Name != "sw_shared" {
		t.Fatalf("PHP 身份认错了：%v", a)
	}
}

//  4. 站点自己的池不能当共享池算进来：否则读到的"共享身份"是某个随机站，
//     拿它去 chown 别人等于把两个站合成一个身份。
func TestSharedPoolFilesSkipsSitePools(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	www := write("www.conf", "[www]\nuser = nginx\n")
	write("sanyi-myblog.conf", "[sanyi-myblog]\nuser = sw_myblog\n")
	write("www.conf.sanyi-bak", "[www]\nuser = nginx\n")

	old := sharedPoolGlobs
	sharedPoolGlobs = []string{filepath.Join(dir, "*.conf"), filepath.Join(dir, "*.sanyi-bak")}
	defer func() { sharedPoolGlobs = old }()

	got := sharedPoolFiles()
	if len(got) != 1 || got[0] != www {
		t.Fatalf("共享池应该只认 www.conf，实际：%v", got)
	}
	if u := poolUserOf(got[0]); u != "nginx" {
		t.Fatalf("池里的 user 读错了：%q", u)
	}
}

// 5) 拆没拆要能从池文件看出来，"拆完了"不能靠台账里的标记。
func TestSharedIdentityState(t *testing.T) {
	dir := t.TempDir()
	old := sharedPoolGlobs
	sharedPoolGlobs = []string{filepath.Join(dir, "*.conf")}
	defer func() { sharedPoolGlobs = old }()

	if s := sharedIdentityState(); s != "none" {
		t.Fatalf("空目录应该报 none，实际 %q", s)
	}
	if err := os.WriteFile(filepath.Join(dir, "www.conf"), []byte("[www]\nuser = nginx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s := sharedIdentityState(); s != "loose" {
		t.Fatalf("还是 nginx 应该报 loose，实际 %q", s)
	}
	if err := os.WriteFile(filepath.Join(dir, "www.conf"), []byte("[www]\nuser = sw_shared\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s := sharedIdentityState(); s != "split" {
		t.Fatalf("已经是 sw_shared 应该报 split，实际 %q", s)
	}
}

// 6) session 目录不跟着换身份，换完池所有站立刻掉登录——这是最难查的那种症状。
func TestSessionDirOf(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"php_value[session.save_path]    = /var/lib/php/session\n", "/var/lib/php/session"},
		{"php_value[session.save_path] = 2;/var/lib/php/sessions\n", "/var/lib/php/sessions"},
		{"[www]\nuser = nginx\n", ""},
	}
	for _, c := range cases {
		if got := sessionDirOf(c.raw); got != c.want {
			t.Fatalf("session 目录读错了：%q 期望 %q（原文 %q）", got, c.want, c.raw)
		}
	}
}

// 7) 池路径要能反推出 PHP 版本：换完身份 reload 错服务，等于改了半天没生效。
func TestPHPVerFromPoolPath(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/etc/opt/remi/php83/php-fpm.d/www.conf", "8.3"},
		{"/etc/php/8.1/fpm/pool.d/www.conf", "8.1"},
		{"/etc/php-fpm.d/www.conf", ""},
	}
	for _, c := range cases {
		if got := phpVerFromPoolPath(c.path); got != c.want {
			t.Fatalf("%s 反推成 %q，期望 %q", c.path, got, c.want)
		}
	}
}
