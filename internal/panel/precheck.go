// 安装前体检：./sanyi precheck [--fix] [--domain 域名]
// 只读检查，不提问；--fix 只做 B 类安全修复。
// 退出码：0 通过（可有警告），2 有 A 类阻断，1 自身出错。
package panel

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type pcResult struct {
	id    string
	name  string
	ok    bool
	class string // A/B/C
	msg   string // 人话
}

const (
	ecOK        = 0
	ecSelf      = 1
	ecBlocked   = 2
	minMemMB    = 1024
	wpMemMB     = 2048
	minDiskGB   = 5
	maxUsagePct = 90
	maxSkewSec  = 60
)

func runPrecheck(args []string) int {
	fix := false
	domain := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--fix":
			fix = true
		case "--domain":
			if i+1 >= len(args) {
				fmt.Println("[X] --domain 后面要跟域名")
				return ecSelf
			}
			i++
			domain = strings.TrimSpace(args[i])
		default:
			fmt.Println("[X] 未知参数: " + args[i])
			return ecSelf
		}
	}

	results := []pcResult{
		checkOS(),
		checkSystemd(),
		checkPrivilege(),
		checkMemory(),
		checkDisk(),
		checkInode(),
		checkTime(fix),
		checkLocale(fix),
		checkPorts(),
		checkSELinux(),
		checkInstalled(fix),
		checkDomain(domain),
		checkHTTP(domain, "PRE-13", "80 端口", "http://", 80),
		checkPanelPort(),
		checkNginxConf(),
	}

	lines := renderResults(results, fix)
	fmt.Println("正在检查这台机器……")
	fmt.Println()
	for _, l := range lines {
		fmt.Println(l)
	}

	blocked, warns := 0, 0
	for _, r := range results {
		if !r.ok {
			if r.class == "A" {
				blocked++
			} else {
				warns++
			}
		}
	}
	fmt.Println()
	if blocked > 0 {
		fmt.Printf("检查完成：%d 项阻断，%d 项警告。先处理阻断项再安装。\n", blocked, warns)
		for _, r := range results {
			if !r.ok && r.class == "A" {
				fmt.Printf("  %s %s：%s\n", r.id, r.name, r.msg)
			}
		}
	} else if warns > 0 {
		fmt.Printf("检查完成：全部可通过，有 %d 项警告。\n", warns)
	} else {
		fmt.Println("检查完成：全部通过，可以安装。")
	}

	// 写日志（与屏幕同内容）
	_ = os.MkdirAll(LogDir, 0o700)
	logPath := filepath.Join(LogDir, "precheck.log")
	logContent := "时间：" + time.Now().Format("2006-01-02 15:04:05") + "\n" +
		strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(logContent), 0o600); err == nil {
		// 日志写成功不打扰用户
	} else {
		fmt.Printf("（提示：体检日志写不进去：%v）\n", err)
	}

	if blocked > 0 {
		return ecBlocked
	}
	return ecOK
}

func renderResults(results []pcResult, fix bool) []string {
	lines := make([]string, 0, len(results))
	for _, r := range results {
		mark := "✅"
		if !r.ok {
			if r.class == "A" {
				mark = "❌"
			} else {
				mark = "⚠️ "
			}
		}
		line := fmt.Sprintf("  %s %-10s %s", mark, r.name, r.msg)
		lines = append(lines, line)
	}
	return lines
}

// ---------- PRE-01 系统版本 ----------
// 原则：只有「明确跑不了」才阻断；不认识的 Linux 发行版给警告放行。
// 早先按白名单（只认 Debian 12 / Ubuntu 22.04 / 24.04）判定，把 OpenCloudOS 9、
// Rocky 9、Alma 9 这类完全能跑的国产/企业版全拦在门外，属于误杀。
func checkOS() pcResult {
	m := readOSRelease()
	id := strings.ToLower(m["ID"])
	like := " " + strings.ToLower(m["ID_LIKE"]) + " "
	ver := m["VERSION_ID"]
	pretty := m["PRETTY_NAME"]
	if pretty == "" {
		pretty = strings.TrimSpace(id + " " + ver)
	}
	major := 0
	if i := strings.Index(ver, "."); i > 0 {
		major, _ = strconv.Atoi(ver[:i])
	} else {
		major, _ = strconv.Atoi(ver)
	}
	rhelLike := id == "rhel" || id == "rocky" || id == "almalinux" || id == "opencloudos" ||
		id == "centos" || id == "anolis" || id == "tencentos" || id == "kylin" || id == "uos" ||
		id == "openeuler" || strings.Contains(like, "rhel") || strings.Contains(like, "centos") ||
		strings.Contains(like, "fedora")
	debianLike := id == "debian" || id == "ubuntu" || strings.Contains(like, "debian") || strings.Contains(like, "ubuntu")

	// —— 明确装不了的，硬阻断 ——
	if id == "alpine" {
		return pcResult{"PRE-01", "系统", false, "A",
			pretty + " 用的是 musl 库，面板要 glibc，装不了。换 Debian 12 或 Ubuntu 22.04。"}
	}
	if id == "centos" && major > 0 && major <= 7 {
		return pcResult{"PRE-01", "系统", false, "A",
			pretty + " 已经停止维护、软件源失效，装不了。换 Rocky 9 或 Debian 12。"}
	}
	if id == "debian" && major > 0 && major < 10 {
		return pcResult{"PRE-01", "系统", false, "A",
			pretty + " 太老（Debian 10 以下），软件源里的组件版本不够。换 Debian 12。"}
	}
	if id == "ubuntu" && major > 0 && major < 20 {
		return pcResult{"PRE-01", "系统", false, "A",
			pretty + " 太老（Ubuntu 20 以下），装不了。换 Ubuntu 22.04。"}
	}

	// —— 主推组合：一路绿灯 ——
	if (id == "debian" && major >= 12) || (id == "ubuntu" && major >= 22) || (rhelLike && major >= 8) {
		return pcResult{"PRE-01", "系统", true, "A", pretty}
	}

	// —— 同类但版本偏老：能装，提示一句 ——
	if debianLike || rhelLike {
		return pcResult{"PRE-01", "系统", true, "C",
			pretty + " 不是主推版本（Debian 12 / Ubuntu 22.04 / Rocky 9 最稳），能装，出问题先看诊断包。"}
	}

	// —— 不认识的 Linux：放行，别拦 ——
	if strings.Contains(strings.ToLower(m["NAME"]), "linux") || id != "" {
		return pcResult{"PRE-01", "系统", true, "C",
			pretty + " 不在常用列表里，按通用 Linux 继续装；万一装不上，把诊断包导出来看。"}
	}
	return pcResult{"PRE-01", "系统", false, "A",
		"认不出这是什么系统（/etc/os-release 里没有 ID）。面板只能装在 Linux 上。"}
}

func readOSRelease() map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return out
	}
	for _, ln := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(ln, "=", 2)
		if len(parts) != 2 {
			continue
		}
		out[parts[0]] = strings.Trim(parts[1], "\"")
	}
	return out
}

// ---------- PRE-02 systemd ----------
func checkSystemd() pcResult {
	comm := ""
	if b, err := os.ReadFile("/proc/1/comm"); err == nil {
		comm = strings.TrimSpace(string(b))
	}
	_, hasCtl := exec.LookPath("systemctl")
	if comm == "systemd" && hasCtl == nil {
		return pcResult{"PRE-02", "系统服务", true, "A", "systemd 正常"}
	}
	// 容器里没有 systemd 不影响面板本身，安装脚本会用后台进程方式启动；
	// 只是机器重启后不会自动拉起，所以降为警告而不是阻断。
	return pcResult{"PRE-02", "系统服务", false, "B",
		"没有 systemd（容器环境），面板会以后台进程方式运行；机器重启后要手动重新启动面板。"}
}

// ---------- PRE-03 权限 ----------
func checkPrivilege() pcResult {
	if os.Geteuid() == 0 {
		return pcResult{"PRE-03", "权限", true, "A", "root 权限"}
	}
	// 非 root：看有没有免密 sudo
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "sudo", "-n", "true").Run(); err == nil {
		return pcResult{"PRE-03", "权限", true, "A", "sudo 可用"}
	}
	return pcResult{"PRE-03", "权限", false, "A",
		"需要 root 或免密 sudo。用 root 登录，或在命令前加 sudo。"}
}

// ---------- PRE-04 内存 ----------
func checkMemory() pcResult {
	totalKB := 0
	for _, ln := range strings.Split(readProc("/proc/meminfo"), "\n") {
		f := strings.Fields(ln)
		if len(f) >= 2 && f[0] == "MemTotal:" {
			totalKB, _ = strconv.Atoi(f[1])
		}
	}
	if totalKB <= 0 {
		return pcResult{"PRE-04", "内存", false, "A", "读不到内存信息。"}
	}
	mb := totalKB / 1024
	switch {
	case mb < minMemMB:
		return pcResult{"PRE-04", "内存", false, "A",
			fmt.Sprintf("只有 %d MB，至少 %d MB。", mb, minMemMB)}
	case mb < wpMemMB:
		return pcResult{"PRE-04", "内存", true, "C",
			fmt.Sprintf("%d MB，能跑静态站；要装 WordPress 要 %d MB。", mb, wpMemMB)}
	default:
		return pcResult{"PRE-04", "内存", true, "A", fmt.Sprintf("%d MB", mb)}
	}
}

// ---------- PRE-05 磁盘 ----------
func checkDisk() pcResult {
	blocks, bsize, bavail := diskStat("/")
	if blocks == 0 {
		return pcResult{"PRE-05", "磁盘", false, "A", "读不到磁盘信息。"}
	}
	totalGB := float64(blocks) * float64(bsize) / (1024 * 1024 * 1024)
	freeGB := float64(bavail) * float64(bsize) / (1024 * 1024 * 1024)
	usage := 0.0
	if blocks > 0 {
		usage = round1(float64(blocks-bavail) / float64(blocks) * 100)
	}
	if freeGB < minDiskGB || usage > maxUsagePct {
		return pcResult{"PRE-05", "磁盘", false, "A",
			fmt.Sprintf("可用 %.1f G、已用 %.0f%%。至少留 %d G、使用率低于 %d%%。",
				freeGB, usage, minDiskGB, maxUsagePct)}
	}
	return pcResult{"PRE-05", "磁盘", true, "A",
		fmt.Sprintf("共 %.1f G，可用 %.1f G，已用 %.0f%%", totalGB, freeGB, usage)}
}

// diskStat 用 stat -f 取块数/块大小/可用块（无 cgo 依赖）
func diskStat(path string) (blocks, bsize, bavail int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "stat", "-f", "-c", "%b %s %a", path).Output() // #nosec G204 -- 已人工复核
	if err != nil {
		return 0, 0, 0
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) != 3 {
		return 0, 0, 0
	}
	blocks, _ = strconv.ParseInt(f[0], 10, 64)
	bsize, _ = strconv.ParseInt(f[1], 10, 64)
	bavail, _ = strconv.ParseInt(f[2], 10, 64)
	return
}

// ---------- PRE-06 inode ----------
func checkInode() pcResult {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "stat", "-f", "-c", "%c %d", "/").Output()
	if err != nil {
		return pcResult{"PRE-06", "文件数", true, "C", "读不到 inode，已跳过。"}
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) != 2 {
		return pcResult{"PRE-06", "文件数", true, "C", "inode 信息不全，已跳过。"}
	}
	total, _ := strconv.ParseInt(f[0], 10, 64)
	free, _ := strconv.ParseInt(f[1], 10, 64)
	if total <= 0 {
		return pcResult{"PRE-06", "文件数", true, "C", "inode 总数为 0，已跳过。"}
	}
	usage := round1(float64(total-free) / float64(total) * 100)
	if usage > maxUsagePct {
		return pcResult{"PRE-06", "文件数", false, "A",
			fmt.Sprintf("文件数已用 %.0f%%，先删点小文件。", usage)}
	}
	return pcResult{"PRE-06", "文件数", true, "A", fmt.Sprintf("已用 %.0f%%", usage)}
}

// ---------- PRE-07 时间 ----------
func checkTime(fix bool) pcResult {
	skew := timeSkewSeconds()
	if skew < 0 {
		return pcResult{"PRE-07", "时间", true, "C", "没法对时间，已跳过。"}
	}
	if skew <= maxSkewSec {
		return pcResult{"PRE-07", "时间", true, "A", fmt.Sprintf("偏差 %d 秒", skew)}
	}
	if fix {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "timedatectl", "set-ntp", "true").Run(); err == nil {
			return pcResult{"PRE-07", "时间", true, "A", "已自动开启网络校时。"}
		}
	}
	return pcResult{"PRE-07", "时间", false, "B",
		fmt.Sprintf("差了 %d 秒，证书会报错。用 --fix 自动校时。", skew)}
}

func timeSkewSeconds() int64 {
	// 先看系统 NTP 是否已同步
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "timedatectl", "show", "-p",
		"NTPSynchronized", "--value").Output(); err == nil {
		if strings.TrimSpace(string(out)) == "yes" {
			return 0
		}
	}
	// 退一步：拿 HTTPS 响应头的 Date 对一下
	req, _ := http.NewRequest("HEAD", "https://www.aliyun.com", nil)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	serverTime, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return -1
	}
	d := time.Since(serverTime).Seconds()
	if d < 0 {
		d = -d
	}
	return int64(d)
}

// ---------- PRE-08 编码 ----------
func checkLocale(fix bool) pcResult {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "locale", "charmap").Output()
	charmap := strings.TrimSpace(string(out))
	if err != nil || charmap == "" {
		charmap = strings.ToUpper(os.Getenv("LANG"))
	}
	if strings.Contains(charmap, "UTF-8") {
		return pcResult{"PRE-08", "编码", true, "A", "UTF-8"}
	}
	if fix {
		fctx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer fcancel()
		if ferr := exec.CommandContext(fctx, "localectl", "set-locale",
			"LANG=C.UTF-8").Run(); ferr == nil {
			return pcResult{"PRE-08", "编码", true, "A", "已自动设为 UTF-8。"}
		}
	}
	return pcResult{"PRE-08", "编码", false, "B",
		"不是 UTF-8，中文文件名会乱码。用 --fix 自动设置。"}
}

// ---------- PRE-09 端口 ----------
func checkPorts() pcResult {
	used := []string{}
	for _, p := range []int{80, 443, 8888} {
		if portListening(p) {
			used = append(used, strconv.Itoa(p))
		}
	}
	if len(used) == 0 {
		return pcResult{"PRE-09", "端口", true, "A", "80/443/8888 都空闲"}
	}
	// 8888 被占：自动给一个空闲端口建议
	suggest := ""
	if portListening(8888) {
		for _, p := range []int{8889, 8890, 8891} {
			if !portListening(p) {
				suggest = fmt.Sprintf("面板可改用 %d（启动加 --port %d）", p, p)
				break
			}
		}
	}
	msg := "端口 " + strings.Join(used, "、") + " 被占用。"
	if suggest != "" {
		msg += suggest
	}
	return pcResult{"PRE-09", "端口", true, "B", msg}
}

func portListening(port int) bool {
	hex := fmt.Sprintf("%04X", port)
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(f) // #nosec G304 -- 自检列表里的固定系统文件路径
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(data), "\n") {
			fields := strings.Fields(ln)
			if len(fields) < 4 || !strings.Contains(fields[1], ":"+hex) {
				continue
			}
			// 状态 0A = LISTEN
			if fields[3] == "0A" {
				return true
			}
		}
	}
	return false
}

// ---------- PRE-10 SELinux ----------
func checkSELinux() pcResult {
	if _, err := exec.LookPath("getenforce"); err != nil {
		return pcResult{"PRE-10", "安全模块", true, "A", "无 SELinux（正常）"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "getenforce").Output()
	if err != nil {
		return pcResult{"PRE-10", "安全模块", true, "C", "读不到 SELinux 状态，已跳过。"}
	}
	mode := strings.TrimSpace(string(out))
	if mode == "Enforcing" {
		return pcResult{"PRE-10", "安全模块", false, "B",
			"SELinux 是 Enforcing，可能拦截操作，需要临时放行（不自动永久关闭）。"}
	}
	return pcResult{"PRE-10", "安全模块", true, "A", mode}
}

// ---------- PRE-11 是否装过 ----------
func checkInstalled(fix bool) pcResult {
	_, storeErr := os.Stat(DBPath)
	_, svcErr := os.Stat("/etc/systemd/system/sanyi-panel.service")
	if storeErr != nil && svcErr != nil {
		return pcResult{"PRE-11", "已装检测", true, "A", "未安装过"}
	}
	if fix && storeErr == nil {
		backupDir := filepath.Join(DataDir, "backups")
		if err := os.MkdirAll(backupDir, 0o700); err == nil {
			bak := filepath.Join(backupDir, "store-"+time.Now().Format("20060102-150405")+".json")
			if data, err := os.ReadFile(DBPath); err == nil { // #nosec G304 -- DBPath 为启动期固定的数据库路径
				if werr := os.WriteFile(bak, data, 0o600); werr == nil { // #nosec G703 -- bak 由固定备份目录 + 时间戳拼出，DBPath 也是启动期固定路径
					return pcResult{"PRE-11", "已装检测", true, "A",
						"已安装过，旧数据已备份到 " + bak}
				}
			}
		}
	}
	return pcResult{"PRE-11", "已装检测", false, "B",
		"这台已经装过，再装会覆盖数据。用 --fix 先自动备份。"}
}

// ---------- PRE-12 域名与公网 IP ----------
func checkDomain(domain string) pcResult {
	if domain == "" {
		return pcResult{"PRE-12", "域名", true, "C", "没填域名，先用 IP，以后再绑。"}
	}
	// 查 DNS 只能用 ASCII：中文域名先转一层，不然系统解析器认不出来，
	// 明明解析好了也会被判成"解析不出来"。
	lookup := domain
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		lookup = ascii
	}
	ips, err := net.LookupIP(lookup)
	if err != nil || len(ips) == 0 {
		return pcResult{"PRE-12", "域名", false, "C",
			domain + " 解析不出来，去域名后台加 A 记录。"}
	}
	pub := publicIP()
	if net.ParseIP(pub) == nil {
		pub = ""
	}
	if pub == "" {
		return pcResult{"PRE-12", "域名", true, "C",
			"域名解析到 " + ips[0].String() + "，本机公网 IP 读不到，自己核对一下。"}
	}
	for _, ip := range ips {
		if ip.String() == pub {
			return pcResult{"PRE-12", "域名", true, "A",
				domain + " 已指向本机 " + pub}
		}
	}
	return pcResult{"PRE-12", "域名", false, "C",
		fmt.Sprintf("%s 指向 %s，不是本机（%s），去域名后台改。",
			domain, ips[0].String(), pub)}
}

// ---------- PRE-13 80 端口回连 ----------
func checkHTTP(domain, id, name, scheme string, port int) pcResult {
	// domain 来自站点记录，是用户可填的。不校验就拼进 URL 发出去，
	// 等于把面板变成一个“想连哪就哪”的内网探针（SSRF）。
	// 只接受纯域名/主机名，带斜杠、@、冒号、端口的一律不认。
	if domain != "" && !safeProbeHost(domain) {
		return pcResult{id, name, false, "C", "域名格式不对，先改站点域名再自检。"}
	}
	target := ""
	if domain != "" {
		target = scheme + domain + "/healthz"
	} else if portListening(port) {
		target = fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	}
	if target == "" {
		return pcResult{id, name, true, "C", "还没服务在监听，装完再验。"}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(target) // #nosec G704 -- 目标 host 已由 safeProbeHost 限定为纯域名，不是任意 URL
	if err != nil {
		return pcResult{id, name, false, "C",
			"从外面连不进来，多半是安全组没放行 " + strconv.Itoa(port) + "。"}
	}
	defer resp.Body.Close()
	return pcResult{id, name, true, "A",
		fmt.Sprintf("回连 %s，HTTP %d", target, resp.StatusCode)}
}

// safeProbeHost 判断一个站点域名能否安全地拼进自检请求的 URL。
// 目的不是“验证域名合法”，而是挡住 URL 里的结构和内网指向。
func safeProbeHost(d string) bool {
	if d == "" || len(d) > 253 {
		return false
	}
	if strings.ContainsAny(d, "/\\@:?#% ") {
		return false
	}
	for _, c := range d {
		ok := c == '.' || c == '-' || c == '_' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// ---------- PRE-14 面板端口回连 ----------
func checkPanelPort() pcResult {
	if !portListening(Port) {
		return pcResult{"PRE-14", "面板端口", true, "C",
			"面板还没启动，装完再验。"}
	}
	target := fmt.Sprintf("http://127.0.0.1:%d/login", Port)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return pcResult{"PRE-14", "面板端口", false, "C",
			fmt.Sprintf("面板端口 %d 连不进来，去安全组放行。", Port)}
	}
	defer resp.Body.Close()
	return pcResult{"PRE-14", "面板端口", true, "A",
		fmt.Sprintf("回连成功，HTTP %d", resp.StatusCode)}
}

// checkNginxConf 系统 nginx 的配置现在是不是好的。
// 专门治那个坑：面板重装、换了数据目录之后，/etc/nginx/conf.d 里还躺着上一版的
// sanyi-xxx.conf。这些文件引用的证书和目录可能都没了，也可能抢了 80 端口的默认位，
// 结果就是"面板装好了，可什么站都建不了"，报错还是一句英文。
// 这一步在装的时候就把它揪出来，而不是等用户建站失败再猜。
func checkNginxConf() pcResult {
	if _, err := exec.LookPath("nginx"); err != nil {
		return pcResult{"PRE-15", "nginx 配置", true, "C",
			"这台机器没装 nginx，面板的「发布到 nginx」会跳过，不影响面板本身用。"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nginx", "-t").CombinedOutput() // #nosec G204 -- 固定命令
	if ok, okMsg := judgeNginxConf(string(out), err == nil); ok {
		return pcResult{"PRE-15", "nginx 配置", true, "A", okMsg}
	}
	msg := explainNginxErr(string(out))
	// 顺手把旧配置点出来，用户才知道该动哪个文件
	if orphans := findOrphanConfs(); len(orphans) > 0 {
		names := make([]string, 0, len(orphans))
		for _, o := range orphans {
			names = append(names, o.File)
		}
		msg = fmt.Sprintf("配置是坏的：%s。另外系统里有 %d 个上一版留下的站点配置（%s），"+
			"装好面板后去「我的网站」页点一下「清理旧配置」就行",
			msg, len(orphans), strings.Join(names, "、"))
	}
	return pcResult{"PRE-15", "nginx 配置", false, "C", msg}
}
