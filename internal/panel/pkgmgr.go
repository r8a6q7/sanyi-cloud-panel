// 系统包管理抽象：Debian/Ubuntu 走 apt，RHEL 系（OpenCloudOS / Rocky / Alma / CentOS Stream）
// 走 dnf 或 yum。面板要「一键装环境」，就不能只认 apt —— 国内云主机默认镜像大量是
// OpenCloudOS / TencentOS / Anolis 这类 dnf 系，只写 apt 等于在主流机器上一键装全是废的。
package panel

import (
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type pkgManager string

const (
	pmApt pkgManager = "apt"
	pmDnf pkgManager = "dnf"
	pmYum pkgManager = "yum"
)

func detectPkgManager() pkgManager {
	for _, c := range []struct {
		bin string
		pm  pkgManager
	}{{"apt-get", pmApt}, {"dnf", pmDnf}, {"yum", pmYum}} {
		if _, err := exec.LookPath(c.bin); err == nil {
			return c.pm
		}
	}
	return ""
}

func (p pkgManager) cmd() string {
	switch p {
	case pmApt:
		return "apt-get"
	case pmDnf:
		return "dnf"
	case pmYum:
		return "yum"
	}
	return ""
}

func (p pkgManager) isRPM() bool { return p == pmDnf || p == pmYum }

// pkgInstall 装一个或多个包。已经装过不算失败——包管理器会说 Nothing to do，那是好事。
func pkgInstall(timeout time.Duration, pkgs ...string) error {
	pm := detectPkgManager()
	if pm == "" {
		return fmt.Errorf("认不出这台机器的系统（没有 apt / dnf / yum）")
	}
	if pm == pmApt {
		// 包索引可能是空的先更新；更新失败不致命，索引或许已经存在
		_, _, _ = runRoot("apt-get", []string{"update", "-qq"}, 3*time.Minute)
	}
	args := append([]string{"install", "-y"}, pkgs...)
	out, code, err := runRoot(pm.cmd(), args, timeout)
	if err != nil || code != 0 {
		if pkgAlreadyFine(out) {
			return nil
		}
		return fmt.Errorf("%s", pkgErrLine(out))
	}
	return nil
}

// pkgAlreadyFine 包管理器其实认为「没事可做」的几种说法。
func pkgAlreadyFine(out string) bool {
	low := strings.ToLower(out)
	for _, s := range []string{"already installed", "nothing to do", "already the latest", "已安装", "无需任何处理"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

// pkgErrLine 从一坨输出里挑一行最像错误原因的，别把整段甩给用户。
func pkgErrLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		low := strings.ToLower(l)
		if strings.HasPrefix(low, "error") || strings.Contains(low, "no match") ||
			strings.Contains(low, "unable to find") || strings.Contains(low, "cannot find") ||
			strings.Contains(low, "失败") || strings.Contains(low, "没有可用") {
			return l
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return "包管理器报错"
}

// svcUp 启动并设为开机自启；服务名不对时把真实报错带出来，别只说「失败」。
func svcUp(name string) error {
	if name == "" {
		return nil
	}
	out, code, err := runRoot("systemctl", []string{"enable", "--now", name}, 120*time.Second)
	if err != nil || code != 0 {
		msg := pkgErrLine(out)
		if msg == "包管理器报错" || msg == "" {
			msg = "服务没起来"
		}
		return fmt.Errorf("%s：%s", name, msg)
	}
	return nil
}

// svcNameGlob 有些包的服务名带版本号（php8.1-fpm / php8.3-fpm），用通配找出来，避免写死版本。
func svcNameGlob(pattern string) string {
	out, _, err := runRoot("sh", []string{"-c",
		"systemctl list-unit-files --type=service --no-legend '" + pattern + "' 2>/dev/null | awk '{print $1}' | head -n1"}, 30*time.Second)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ---------- 建站要用的包：名字按系统给 ----------

// webStackPackages 返回「建网站/装 WordPress」需要的包名。
// 同一个扩展各发行版叫法不同，混着塞会整单失败：dnf 遇到一个不存在的包就一个都不装，
// 而 php-curl、php-xmlrpc 在 RHEL 系里根本没有独立包（curl 是内置的）。
func webStackPackages(pm pkgManager, withMariaDB, withPHP bool) []string {
	var out []string
	if withMariaDB {
		out = append(out, "mariadb-server")
	}
	if !withPHP {
		return out
	}
	if pm.isRPM() {
		out = append(out, "php-fpm", "php-cli", "php-mysqlnd", "php-gd",
			"php-mbstring", "php-xml", "php-intl")
	} else {
		out = append(out, "php-fpm", "php-mysql", "php-cli", "php-curl", "php-gd",
			"php-mbstring", "php-xml", "php-xmlrpc", "php-intl", "php-zip")
	}
	return out
}

// extPkgCandidates PHP 扩展在各大发行版里的包名候选。依次试，装上一个就算。
// 列多个是因为同一个扩展连 RHEL 系内部都不统一（zip 有 php-zip 也有 php-pecl-zip）。
func extPkgCandidates(pm pkgManager, ext string) []string {
	rpm := map[string][]string{
		"mysqli":   {"php-mysqlnd"},
		"curl":     {"php-curl", "php-common"},
		"mbstring": {"php-mbstring"},
		"zip":      {"php-zip", "php-pecl-zip"},
		"gd":       {"php-gd"},
		"intl":     {"php-intl"},
		"xml":      {"php-xml"},
	}
	deb := map[string][]string{
		"mysqli":   {"php-mysql"},
		"curl":     {"php-curl"},
		"mbstring": {"php-mbstring"},
		"zip":      {"php-zip"},
		"gd":       {"php-gd"},
		"intl":     {"php-intl"},
		"xml":      {"php-xml"},
	}
	if pm.isRPM() {
		return rpm[ext]
	}
	return deb[ext]
}

// pkgInstallFirst 一组候选包名，装上一个就停。全都不行返回最后一次的错。
func pkgInstallFirst(timeout time.Duration, names []string) (string, error) {
	var last error
	for _, n := range names {
		if n == "" {
			continue
		}
		if err := pkgInstall(timeout, n); err == nil {
			return n, nil
		} else {
			last = err
		}
	}
	if last == nil {
		last = fmt.Errorf("没有可用的包名")
	}
	return "", last
}

// pkgInstallFn 抽成变量：测试要模拟"某个包名在这台机器上不存在"。
var pkgInstallFn = pkgInstall

// pkgInstallEach 一批包一起装；整批失败再逐个重试，返回装不上的那些。
// 一起装最快，但一个包名不存在就整单不装（dnf 尤其），退到逐个至少能装上能装的部分。
func pkgInstallEach(timeout time.Duration, pkgs []string) []string {
	if len(pkgs) == 0 {
		return nil
	}
	if err := pkgInstallFn(timeout, pkgs...); err == nil {
		return nil
	}
	var failed []string
	for _, p := range pkgs {
		if err := pkgInstallFn(timeout, p); err != nil {
			failed = append(failed, p)
		}
	}
	return failed
}
