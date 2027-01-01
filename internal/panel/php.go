// PHP 版本管理：本机到底装了哪几个 PHP，每个版本的 FPM socket、php.ini、服务名各在哪。
//
// 以前的做法是「glob 一把 socket，取第一个」，结果在多版本机器上，
// 站点到底跑哪个版本全看文件名排序，面板上既看不见也改不了。
// 这里把「有哪些版本」先列清楚，站点建站时就必须从中挑一个。
package panel

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// phpVersion 本机一个 PHP 版本的关键路径。字段可能为空，说明这个版本只装了一半。
type phpVersion struct {
	Version string `json:"version"` // "8.3"
	Socket  string `json:"socket"`  // FPM 的 unix socket；空 = 这个版本没跑 FPM，选中它会白屏
	Ini     string `json:"ini"`     // php.ini 的真实路径
	Service string `json:"service"` // systemd 服务名
	Source  string `json:"source"`  // 从哪认出来的：socket / ini / cli，排查时有用
}

var phpSockRe = regexp.MustCompile(`php(\d+\.\d+)-fpm\.sock$`)

// remiPathRe 从 remi 的路径里提版本：/var/opt/remi/php83/... → 83 → 8.3
// 版本号是两位：php74 / php80 / php81 / php83
var remiPathRe = regexp.MustCompile(`/var/opt/remi/php(\d)(\d)/`)

// remiSockVersion remi 路径 → "8.3"。认不出返回空。
func remiSockVersion(p string) string {
	m := remiPathRe.FindStringSubmatch(p)
	if m == nil {
		return ""
	}
	v := m[1] + "." + m[2]
	if !isPHPVersion(v) {
		return ""
	}
	return v
}

// scanPHPVersions 列出本机所有能认出来的 PHP 版本，新的排前面。
//
// 认版本的三个来源，按可靠程度排：
//  1. socket 文件名里带版本号的（Debian/Ubuntu：php8.3-fpm.sock）
//  2. php.ini 的目录名（/etc/php/8.3/fpm/php.ini）——只装了没跑也算
//  3. CLI 的 php -v（RHEL 系 socket 叫 /run/php-fpm/www.sock，名字里没版本）
func scanPHPVersions() []phpVersion {
	found := map[string]*phpVersion{}

	pick := func(v string, src string) *phpVersion {
		if v == "" {
			return nil
		}
		e, ok := found[v]
		if !ok {
			e = &phpVersion{Version: v, Source: src}
			found[v] = e
		}
		return e
	}

	// 1) Debian/Ubuntu 风格：socket 名自带版本
	for _, sock := range globAll("/run/php/php*-fpm.sock") {
		m := phpSockRe.FindStringSubmatch(sock)
		if m == nil {
			continue
		}
		if e := pick(m[1], "socket"); e != nil {
			e.Socket = sock
		}
	}

	// 1b) remi 源装的版本：socket 在自己的目录里，路径带 php83 这种不带点的版本号
	// （/var/opt/remi/php83/run/php-fpm/www.sock）。不认这条路径的话，
	// 用户从 remi 装了 8.2，面板会当它没装，建站下拉里根本选不到。
	for _, sock := range globAll("/var/opt/remi/php*/run/php-fpm/*.sock") {
		if v := remiSockVersion(sock); v != "" {
			if e := pick(v, "socket"); e != nil && e.Socket == "" {
				e.Socket = sock
			}
		}
	}
	for _, ini := range globAll("/var/opt/remi/php*/root/etc/php.ini") {
		if v := remiSockVersion(ini); v != "" {
			if e := pick(v, "ini"); e != nil && e.Ini == "" {
				e.Ini = ini
			}
		}
	}

	// 2) php.ini 目录：装了但还没起来也能看见，方便用户去启动
	for _, ini := range globAll("/etc/php/*/fpm/php.ini") {
		v := strings.TrimSuffix(strings.TrimPrefix(ini, "/etc/php/"), "/fpm/php.ini")
		if !isPHPVersion(v) {
			continue
		}
		if e := pick(v, "ini"); e != nil && e.Socket == "" {
			// 注意：ini 存在不代表 socket 在。这里只记 ini，socket 留给第一轮或后面补。
			e.Ini = ini
		}
	}

	// 3) RHEL 系：socket 不带版本号，版本得问 CLI
	cliVer := cliPHPVersion()
	if cliVer != "" {
		pick(cliVer, "cli")
	}
	for _, sock := range globAll("/run/php-fpm/*.sock") {
		// 站级隔离池的 socket 也在这一层，这里必须排掉：
		// 它们是"某个站专用的"，不是整机 PHP 的 socket，混进来自动兜底会串台。
		if isSiteScopedSock(sock) {
			continue
		}
		v := cliVer
		if v == "" {
			// 认不出版本就不瞎猜，跳过
			continue
		}
		if e := pick(v, "socket"); e != nil && e.Socket == "" {
			e.Socket = sock
		}
	}

	// 统一补齐 php.ini 和服务名
	out := make([]phpVersion, 0, len(found))
	for v, e := range found {
		if e.Ini == "" {
			e.Ini = firstExisting(
				"/etc/php/"+v+"/fpm/php.ini",
				"/etc/opt/remi/php"+strings.ReplaceAll(v, ".", "")+"/php.ini",
				"/etc/php.ini",
			)
		}
		if e.Service == "" {
			e.Service = detectPHPService(v)
		}
		// 只有 ini 没有 socket 的版本，把「没跑 FPM」这件事如实留着（Socket 为空）
		out = append(out, *e)
	}

	// 版本号降序：新版本排前面，下拉里第一项就是最新的
	sort.Slice(out, func(i, j int) bool {
		return versionLess(out[j].Version, out[i].Version)
	})
	return out
}

// firstRunningPHPVersion 本机第一个真的在跑 FPM 的版本。
// 「用户没指定版本」的场景（比如一键装 WordPress）用它兜底，
// 兜不到返回空，由调用方报错——不猜，也不硬塞一个没 socket 的版本。
func firstRunningPHPVersion() string {
	for _, v := range scanPHPVersions() {
		if v.Socket != "" {
			return v.Version
		}
	}
	return ""
}

// phpSocketFor 按版本号找 FPM socket。空 = 这个版本没有可用的 FPM。
// isSiteScopedSock 这个 socket 是不是某个站点专用的（隔离池）。
//
// 必须能从路径上认出来，因为"整机 PHP 的 socket 在哪"要靠扫 /run/php-fpm/*.sock
// 猜——扫到的第一个就当整机的。隔离池的 socket 一旦混进这个范围，
// 所有没隔离的站重发配置时都会被指到那个站的池上（真机上串过一次）。
func isSiteScopedSock(p string) bool {
	base := filepath.Base(p)
	return strings.HasPrefix(base, "sanyi-") || strings.Contains(filepath.ToSlash(p), "/sanyi/")
}

func phpSocketFor(ver string) string {
	ver = strings.TrimSpace(ver)
	if ver == "" {
		return ""
	}
	// 先按 Debian 系的固定路径找，快且准
	if p := "/run/php/php" + ver + "-fpm.sock"; fileExists(p) {
		return p
	}
	// remi 源装的版本，socket 在自己的目录里
	if p := "/var/opt/remi/php" + strings.ReplaceAll(ver, ".", "") + "/run/php-fpm/www.sock"; fileExists(p) {
		return p
	}
	// 再扫一遍（覆盖 RHEL 系和自定义池）
	for _, v := range scanPHPVersions() {
		if v.Version == ver && v.Socket != "" {
			return v.Socket
		}
	}
	return ""
}

// listPHPVersions 给前端用：带 running 标记，省得前端再判断一次。
func listPHPVersions() []map[string]any {
	out := []map[string]any{}
	for _, v := range scanPHPVersions() {
		out = append(out, map[string]any{
			"version": v.Version,
			"socket":  v.Socket,
			"ini":     v.Ini,
			"service": v.Service,
			"running": v.Socket != "",
			"source":  v.Source,
		})
	}
	return out
}

// apiPHPVersions 返回本机能用的 PHP 版本列表。
// 建站弹窗的版本下拉就靠它，所以必须是真实探测出来的，不能写死。
func apiPHPVersions(w http.ResponseWriter, r *http.Request) {
	okJSON(w, map[string]any{"versions": listPHPVersions()}, "")
}

func cliPHPVersion() string {
	bins := []string{"/usr/bin/php", "/usr/local/bin/php", "/usr/bin/php8", "/opt/remi/php83/root/usr/bin/php"}
	for _, b := range bins {
		if !fileExists(b) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		out, err := exec.CommandContext(ctx, b, "-r", "echo PHP_MAJOR_VERSION.'.'.PHP_MINOR_VERSION;").Output() // #nosec G204 -- 已人工复核
		cancel()
		if err != nil {
			continue
		}
		v := strings.TrimSpace(string(out))
		if isPHPVersion(v) {
			return v
		}
	}
	return ""
}

// detectPHPService 判断某个版本对应的 systemd 服务叫什么。
// Debian 系是 php8.3-fpm，RHEL 系是 php83-php-fpm，两个都试，存在才算。
func detectPHPService(ver string) string {
	dotted := "php" + ver + "-fpm"
	squashed := "php" + strings.ReplaceAll(ver, ".", "") + "-php-fpm"
	// RHEL 系（OpenCloudOS / Rocky）装 php-fpm 包，服务名就叫 php-fpm，不带版本。
	// 放最后试：多版本机器上优先认带版本的，只有找不到时才落到这个通用名。
	for _, name := range []string{dotted, squashed, "php-fpm"} {
		if unitExists(name) {
			return name
		}
	}
	// 都不在也别乱写，留空让用户自己看
	return ""
}

func unitExists(name string) bool {
	dirs := []string{
		"/etc/systemd/system",
		"/usr/lib/systemd/system",
		"/lib/systemd/system",
	}
	for _, d := range dirs {
		if fileExists(filepath.Join(d, name+".service")) {
			return true
		}
	}
	return false
}

func isPHPVersion(s string) bool {
	if s == "" || len(s) > 5 {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	// 光看格式不够："88.99" 也是两个数字段。PHP 主版本 4~10、次版本 0~99，
	// 超出去的一定是乱填的，早拒早好，别等到拼出一个不存在的 socket 路径。
	major := atoiSafe(parts[0], 0)
	minor := atoiSafe(parts[1], 0)
	return major >= 4 && major <= 10 && minor >= 0 && minor <= 99
}

// versionLess 比版本号大小，只处理「主.次」两段。
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	if len(pa) != 2 || len(pb) != 2 {
		return a < b
	}
	ma, mb := atoiSafe(pa[0], 0), atoiSafe(pb[0], 0)
	if ma != mb {
		return ma < mb
	}
	return atoiSafe(pa[1], 0) < atoiSafe(pb[1], 0)
}

func globAll(pat string) []string {
	m, err := filepath.Glob(pat)
	if err != nil {
		return nil
	}
	sort.Strings(m)
	return m
}

func firstExisting(paths ...string) string {
	for _, p := range paths {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p) // #nosec G703 -- p 只可能是 PHP 版本目录下的固定文件名或系统 PHP 路径
	return err == nil && !st.IsDir()
}

// checkPHPVersionUsable 建站/改站/导入前调一次：返回空字符串表示能用，否则是给人看的原因。
func checkPHPVersionUsable(ver string) string {
	if strings.TrimSpace(ver) == "" {
		return "这个站点要 PHP，但没选版本。先在上面挑一个"
	}
	if !isPHPVersion(ver) {
		return fmt.Sprintf("PHP 版本号「%s」不对，应该长这样：8.3", ver)
	}
	if phpSocketFor(ver) == "" {
		return fmt.Sprintf("本机没有 PHP %s 的 FPM socket。要么这个版本没装，要么装了但 php%s-fpm 没启动",
			ver, ver)
	}
	return ""
}
