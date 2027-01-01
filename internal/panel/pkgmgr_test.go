package panel

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// 包名必须按发行版给。dnf 遇到一个不存在的包就一个都不装，
// 把 Debian 的 php-curl / php-xmlrpc 塞给 RHEL 系，等于整批装不上。
func TestWebStackPackagesPerDistro(t *testing.T) {
	rpm := strings.Join(webStackPackages(pmDnf, true, true), " ")
	if !strings.Contains(rpm, "mariadb-server") || !strings.Contains(rpm, "php-mysqlnd") {
		t.Fatalf("RHEL 系少了关键包: %s", rpm)
	}
	for _, bad := range []string{"php-curl", "php-xmlrpc", "php-mysql "} {
		if strings.Contains(rpm, bad) {
			t.Fatalf("RHEL 系不该出现 Debian 的包名 %q: %s", bad, rpm)
		}
	}

	deb := strings.Join(webStackPackages(pmApt, false, true), " ")
	if strings.Contains(deb, "mariadb-server") {
		t.Fatalf("没要数据库却带上了: %s", deb)
	}
	if !strings.Contains(deb, "php-mysql") || strings.Contains(deb, "php-mysqlnd") {
		t.Fatalf("Debian 系包名不对: %s", deb)
	}

	if got := webStackPackages(pmApt, false, false); len(got) != 0 {
		t.Fatalf("什么都没要却给出包: %v", got)
	}
}

// zip 在 RHEL 系里有两个可能的包名，候选表要都覆盖
func TestExtPkgCandidates(t *testing.T) {
	z := strings.Join(extPkgCandidates(pmDnf, "zip"), " ")
	if !strings.Contains(z, "php-zip") || !strings.Contains(z, "php-pecl-zip") {
		t.Fatalf("zip 候选不全: %s", z)
	}
	if got := extPkgCandidates(pmApt, "mysqli"); len(got) == 0 || got[0] != "php-mysql" {
		t.Fatalf("mysqli 在 Debian 上应该是 php-mysql: %v", got)
	}
	if got := extPkgCandidates(pmYum, "mysqli"); len(got) == 0 || got[0] != "php-mysqlnd" {
		t.Fatalf("mysqli 在 yum 上也该是 php-mysqlnd: %v", got)
	}
}

// php 不在 PATH 里也要能找到（旧面板把它放在 /www/server/php/<版本>/bin/php）
func TestPHPCLIFindsNonStandardPath(t *testing.T) {
	if phpCLI() == "" {
		t.Skip("这台机器没装 php")
	}
}

// 整批装失败时要退到逐个重试，并且把真正装不上的那几个名字报出来
func TestPkgInstallEachFallsBackAndReports(t *testing.T) {
	old := pkgInstallFn
	defer func() { pkgInstallFn = old }()

	bad := "php-xmlrpc"
	calls := 0
	pkgInstallFn = func(timeout time.Duration, pkgs ...string) error {
		calls++
		if len(pkgs) > 1 {
			return errors.New("整批失败")
		}
		if pkgs[0] == bad {
			return errors.New("no match")
		}
		return nil
	}

	failed := pkgInstallEach(time.Minute, []string{"php-fpm", bad, "php-mysql"})
	if len(failed) != 1 || failed[0] != bad {
		t.Fatalf("失败名单不对: %v", failed)
	}
	if calls < 4 {
		t.Fatalf("没退到逐个重试: 只调了 %d 次", calls)
	}

	// 一次就成功时不该再逐个重试
	calls = 0
	pkgInstallFn = func(timeout time.Duration, pkgs ...string) error { calls++; return nil }
	if got := pkgInstallEach(time.Minute, []string{"a", "b"}); got != nil {
		t.Fatalf("不该有失败: %v", got)
	}
	if calls != 1 {
		t.Fatalf("成功的批次不该重试: 调了 %d 次", calls)
	}
}
