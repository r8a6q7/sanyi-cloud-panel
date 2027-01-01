package panel

// PHP 扩展装/查的逻辑测试。真装包那步不在单测里做（那要 root、要网、要真系统），
// 这里盯的是「装之前那几道判断」——判断错了就会在用户机器上乱装东西。

import (
	"strings"
	"testing"
	"time"
)

// Debian 的包名必须带版本号。只写 php-gd 会去装系统默认那个 PHP 的 gd，
// 跟机器上跑着的 8.3 对不上，装完 php -m 里照样没有。
func TestExtPkgNamesDeb(t *testing.T) {
	ext, _ := phpExtByName("gd")
	got := extPkgNames(ext, "8.3", false)
	if len(got) != 1 || got[0] != "php8.3-gd" {
		t.Fatalf("Debian 包名应只有 php8.3-gd，实际 %v", got)
	}
	if strings.Contains(got[0], "%s") {
		t.Fatalf("包名里还留着占位符，用户会看到 %v 这种鬼东西", got[0])
	}
}

// RHEL 系同一扩展可能有两个包名（系统源 php-gd / remi 源 php83-php-gd），都要试。
func TestExtPkgNamesRPM(t *testing.T) {
	cases := map[string][]string{
		"gd":     {"php-gd", "php83-php-gd"},
		"mysqli": {"php-mysqlnd", "php83-php-mysqlnd"},
		"redis":  {"php-pecl-redis", "php83-php-pecl-redis"},
	}
	for name, want := range cases {
		ext, ok := phpExtByName(name)
		if !ok {
			t.Fatalf("清单里没有 %s", name)
		}
		got := extPkgNames(ext, "8.3", true)
		if len(got) != len(want) {
			t.Fatalf("%s 候选数不对：%v", name, got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s 第 %d 个候选：期望 %s，实际 %s", name, i, want[i], got[i])
			}
		}
	}
}

// php -m 里加速器叫「Zend OPcache」，用户嘴里叫 opcache。
// 不归一的话，已经装着的会被报成没装，用户点了"装"还得挨一顿失败。
func TestExtNormalize(t *testing.T) {
	cases := map[string]string{
		"Zend OPcache": "opcache",
		"opcache":      "opcache",
		" OPCACHE ":    "opcache",
		"Zend OpCache": "opcache",
		"gd":           "gd",
		"MYsqli":       "mysqli",
	}
	for in, want := range cases {
		if got := extNormalize(in); got != want {
			t.Errorf("extNormalize(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 只认名单里的扩展。不在名单里的一律拒绝——不然这就是个"随便装包"的口子。
func TestPhpExtByNameWhitelist(t *testing.T) {
	for _, ok := range []string{"gd", "mysqli", "zip", "mbstring", "curl", "xml", "intl", "bcmath", "soap", "opcache", "redis"} {
		if _, found := phpExtByName(ok); !found {
			t.Errorf("%s 应该在名单里", ok)
		}
	}
	for _, bad := range []string{"exec", "system", "", "gd; rm -rf /", "PHP-GD", "imagick", "swoole"} {
		if _, found := phpExtByName(bad); found {
			t.Errorf("%q 不该在名单里", bad)
		}
	}
}

// 源里有/没有的判定：这是"绝不硬装"那道闸，判错的后果是在用户机器上装不该装的东西。
func TestPkgKnown(t *testing.T) {
	old := runRootHook
	t.Cleanup(func() { runRootHook = old })

	// dnf 认得的包
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin == "dnf" && len(args) >= 2 && args[0] == "info" {
			if args[len(args)-1] == "php-gd" {
				return "Name         : php-gd\nVersion      : 8.3.37\n", 0, nil
			}
			return "Error: No matching Packages to list\n", 0, nil // dnf 找不到时退出码也可能是 0
		}
		return "", 0, nil
	}
	if pkg, ok := pkgKnown(pmDnf, []string{"php-none", "php-gd"}); !ok || pkg != "php-gd" {
		t.Fatalf("应该认出 php-gd，实际 %q %v", pkg, ok)
	}
	if _, ok := pkgKnown(pmDnf, []string{"php-none"}); ok {
		t.Fatal("源里没有的包被当成有了——这会把装包命令直接放到用户机器上跑")
	}

	// apt 认得的包
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin == "apt-cache" && args[0] == "show" {
			if args[1] == "php8.3-gd" {
				return "Package: php8.3-gd\nVersion: 8.3.6\n", 0, nil
			}
			return "", 100, nil
		}
		return "", 1, nil
	}
	if pkg, ok := pkgKnown(pmApt, []string{"php8.3-gd"}); !ok || pkg != "php8.3-gd" {
		t.Fatalf("apt 应该认出 php8.3-gd，实际 %q %v", pkg, ok)
	}
	if _, ok := pkgKnown(pmApt, []string{"php8.3-redis"}); ok {
		t.Fatal("apt 源里没有的包被当成有了")
	}
}

// php -m 的输出解析：小节标题要跳过，带空格的名字要留着。
func TestPHPModulesParsing(t *testing.T) {
	// 直接喂一段 php -m 的典型输出给解析逻辑
	raw := `[PHP Modules]
Core
gd
Zend OPcache
[Zend Modules]
Zend OPcache
`
	got := parsePHPModules(raw)
	if len(got) == 0 {
		t.Fatal("一个都没解析出来")
	}
	names := map[string]bool{}
	for _, e := range got {
		names[extNormalize(e.Name)] = true
	}
	if !names["gd"] {
		t.Error("gd 丢了")
	}
	if !names["opcache"] {
		t.Error("Zend OPcache 被当成带空格的名字丢掉了")
	}
	for n := range names {
		if strings.Contains(n, "[") {
			t.Errorf("小节标题混进来了：%s", n)
		}
	}
}

// 装包失败时给用户的提示要短、要点到根上，不能把几十行日志全甩出来。
func TestInstallHint(t *testing.T) {
	if got := installHint(pmApt, "php8.3-gd"); got != "apt-get update && apt-get install -y php8.3-gd" {
		t.Fatalf("Debian 提示不对：%s", got)
	}
	if got := installHint(pmDnf, "php-gd"); got != "dnf install -y php-gd" {
		t.Fatalf("dnf 提示不对：%s", got)
	}
	if got := installHint(pmYum, "php-gd"); got != "yum install -y php-gd" {
		t.Fatalf("yum 提示不对：%s", got)
	}
}
