// 容器（Docker）模块：真实检测、真实列容器/镜像、真实启停。
// 安全口径：容器 ID/名称走白名单校验后作为独立参数传给 docker，不拼 shell；
// 安装与启动守护进程用固定命令，不接受任何用户输入。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	dockerOpTimeout    = 20 * time.Second
	dockerInstallLimit = 10 * time.Minute
	// 官方静态包：解压即用，不依赖系统包源（apt 源不通时兜底）
	dockerStaticURL = "https://download.docker.com/linux/static/stable/x86_64/docker-24.0.9.tgz"
	// 受限模式标记：内核不让改防火墙时，dockerd 只能用 host 网络跑
	dockerLimitedFlag = "/var/lib/sanyi-docker-limited"
)

// 容器名/ID 白名单：字母数字开头，允许 . _ -，最长 64
var dockerIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// ---------- 检测 ----------

func dockerBin() string {
	if dockerBinCache != "" {
		return dockerBinCache
	}
	p, err := exec.LookPath("docker")
	if err != nil {
		return ""
	}
	dockerBinCache = p
	return p
}

func dockerInstalled() bool { return dockerBin() != "" }

// dockerVerRe 版本号形如 24.0.9
var dockerVerRe = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)

// dockerDaemonOK 判断守护进程能不能连上（装了不代表跑起来了，要分开看）。
func dockerDaemonOK() (bool, string) {
	if !dockerInstalled() {
		return false, "这台机器还没装 Docker"
	}
	// 注意：docker info 在守护进程没起时退出码仍是 0，只把报错打到输出里，
	// 所以必须用 docker version 并校验输出像不像版本号。
	out, code, err := runRoot("docker", []string{"version", "--format", "{{.Server.Version}}"}, dockerOpTimeout)
	v := strings.TrimSpace(out)
	if err != nil || code != 0 || !dockerVerRe.MatchString(v) {
		return false, "Docker 装好了，但服务没启动"
	}
	if _, err := os.Stat(dockerLimitedFlag); err == nil {
		return true, "运行中（受限模式，容器只能用 host 网络）"
	}
	if v == "" {
		return true, "运行中"
	}
	return true, "运行中（版本 " + v + "）"
}

// ---------- 列表 ----------

func dockerListContainers() []map[string]any {
	rows := []map[string]any{}
	out, code, err := runRoot("docker", []string{
		"ps", "-a", "--format",
		"{{.ID}}\t{{.Image}}\t{{.Names}}\t{{.State}}\t{{.Status}}\t{{.Ports}}",
	}, dockerOpTimeout)
	if err != nil || code != 0 {
		return rows
	}
	for _, line := range strings.Split(out, "\n") {
		// 只去掉行尾回车：端口为空时行尾就是 tab，用 TrimSpace 会把字段吃没
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 6 {
			continue
		}
		name, img := f[2], f[1]
		if len(name) > 28 {
			name = name[:26] + "…"
		}
		if len(img) > 32 {
			img = img[:30] + "…"
		}
		ports := dockerFmtPorts(f[5])
		short := f[0]
		if len(short) > 12 {
			short = short[:12]
		}
		rows = append(rows, map[string]any{
			"id":      short,
			"full_id": f[0],
			"image":   img,
			"name":    name,
			"state":   f[3],
			"running": f[3] == "running",
			"status":  dockerHumanStatus(f[4]),
			"ports":   ports,
		})
	}
	return rows
}

func dockerListImages() []map[string]any {
	rows := []map[string]any{}
	out, code, err := runRoot("docker", []string{
		"images", "--format", "{{.Repository}}\t{{.Tag}}\t{{.ID}}\t{{.Size}}",
	}, dockerOpTimeout)
	if err != nil || code != 0 {
		return rows
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			continue
		}
		ref := f[0]
		if f[1] != "" && f[1] != "<none>" {
			ref += ":" + f[1]
		}
		rows = append(rows, map[string]any{
			"repo_tag": ref,
			"id":       strings.TrimPrefix(f[2], "sha256:"),
			"size":     f[3],
		})
	}
	return rows
}

// ---------- 启停 ----------

func dockerAction(id, action string) error {
	if !dockerIDRe.MatchString(id) {
		return fmt.Errorf("容器名不合法，刷新页面重试")
	}
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("不支持的操作")
	}
	out, code, err := runRoot("docker", []string{action, id}, 60*time.Second)
	if err != nil || code != 0 {
		return fmt.Errorf("%s", dockerHumanErr(out))
	}
	return nil
}

// dockerHumanErr 把 docker 的英文报错翻成一句能照着做的话。
func dockerHumanErr(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "no such container"):
		return "这个容器已经不在了，刷新页面看看"
	case strings.Contains(low, "cannot connect to the docker daemon"):
		return "Docker 服务没启动，先点上面的「启动 Docker」"
	case strings.Contains(low, "permission denied"):
		return "权限不够，确认面板是用 root 跑的"
	case strings.Contains(low, "is already running"):
		return "这个容器本来就在跑"
	case strings.Contains(low, "is not running"):
		return "这个容器本来就是停着的"
	}
	if line := firstLine(out); line != "" {
		return line
	}
	return "操作没成功，稍后重试或生成诊断包"
}

// ---------- 安装与启动 ----------

// dockerInstall 装 Docker（固定命令，无用户输入）。
// 两条路：系统包最省事；系统包不行就用官方静态包（解压即用）。
func dockerInstall() error {
	if dockerInstalled() {
		return fmt.Errorf("已经装过了")
	}
	// 按系统走：dnf 系（OpenCloudOS / Rocky / Alma / CentOS Stream）优先 docker-ce，
	// 仓库里没有就退到 moby-engine。只写 apt 的话，国内大量云主机上这个按钮等于坏的。
	pm := detectPkgManager()
	var lastErr error
	installed := false
	switch pm {
	case pmApt:
		if err := pkgInstall(10*time.Minute, "docker.io"); err != nil {
			lastErr = err
		} else {
			installed = true
		}
	case pmDnf, pmYum:
		for _, name := range []string{"docker-ce", "moby-engine", "docker"} {
			if err := pkgInstall(10*time.Minute, name); err == nil {
				installed = true
				break
			} else {
				lastErr = err
			}
		}
	}
	if !installed {
		// 包管理器这条路走不通再上官方静态包
		if err := dockerInstallStatic(); err != nil {
			if lastErr != nil {
				return fmt.Errorf("装不上 Docker。包管理器报错：%v；静态包也失败：%v", lastErr, err)
			}
			return fmt.Errorf("装不上 Docker：%v", err)
		}
	}
	dockerBinCache = ""
	if err := startDockerDaemon(); err != nil {
		return err
	}
	dockerMirrorSetup()
	return nil
}

// dockerInstallApt 走系统包（Ubuntu/Debian 的标准做法）。
func dockerInstallApt() error {
	// 包索引可能是空的，先更新；更新失败不代表装不了（索引或许已存在）
	_, _, _ = runRoot("apt-get", []string{"update", "-qq"}, 3*time.Minute)
	out, code, err := runRoot("apt-get", []string{"install", "-y", "docker.io"}, dockerInstallLimit)
	if err != nil || code != 0 {
		return fmt.Errorf("%s", firstLine(out))
	}
	return nil
}

// dockerInstallStatic 官方静态包：不碰 apt，下载解压放进 /usr/local/bin。
func dockerInstallStatic() error {
	if err := os.MkdirAll("/tmp/sanyi-docker", 0o755); err != nil {
		return fmt.Errorf("建不了临时目录")
	}
	out, code, err := runRoot("curl", []string{"-fsSL", "-o", "/tmp/sanyi-docker.tgz", dockerStaticURL}, dockerInstallLimit)
	if err != nil || code != 0 {
		return fmt.Errorf("下载失败（检查服务器能不能连外网）")
	}
	if out, code, err = runRoot("tar", []string{"-xzf", "/tmp/sanyi-docker.tgz", "-C", "/tmp/sanyi-docker"}, dockerInstallLimit); err != nil || code != 0 {
		return fmt.Errorf("解压失败：%s", firstLine(out))
	}
	// 固定文件清单，不含任何用户输入
	out, code, err = runRoot("sh", []string{"-c",
		"cp -f /tmp/sanyi-docker/docker/* /usr/local/bin/ && " +
			"chmod +x /usr/local/bin/docker /usr/local/bin/dockerd /usr/local/bin/containerd " +
			"/usr/local/bin/runc /usr/local/bin/ctr /usr/local/bin/docker-init " +
			"/usr/local/bin/docker-proxy /usr/local/bin/containerd-shim-runc-v2"}, 2*time.Minute)
	if err != nil || code != 0 {
		return fmt.Errorf("装不上：%s", firstLine(out))
	}
	return nil
}

// dockerBinCache 缓存 docker 路径（装完要清掉）
var dockerBinCache string

// startDockerDaemon 三级尝试：systemd → 裸起 dockerd → 受限模式（关防火墙/桥接）。
func startDockerDaemon() error {
	_ = os.Remove(dockerLimitedFlag)

	// 一：正常服务器都有 systemd
	if _, code, err := runRoot("systemctl", []string{"start", "docker"}, 90*time.Second); err == nil && code == 0 {
		if dockerWaitReady(15) {
			return nil
		}
	}
	// 二：没有 systemd（精简系统/容器）就直接后台起
	_, _, _ = runRoot("sh", []string{"-c", "nohup dockerd >/var/log/dockerd.log 2>&1 &"}, 5*time.Second)
	if dockerWaitReady(10) {
		return nil
	}
	// 三：内核不给改防火墙（机器本身跑在容器/受限虚拟化里）——关掉这些才能起
	_, _, _ = runRoot("sh", []string{"-c",
		"nohup dockerd --iptables=false --ip6tables=false --ip-forward=false " +
			"--bridge=none --storage-driver=vfs >/var/log/dockerd.log 2>&1 &"}, 5*time.Second)
	if dockerWaitReady(20) {
		_ = os.WriteFile(dockerLimitedFlag, []byte("1"), 0o644)
		return nil
	}
	return fmt.Errorf("服务起不来：%s", dockerLogHint())
}

// dockerWaitReady 轮询等守护进程就绪（timeout 为秒）
func dockerWaitReady(timeoutSec int) bool {
	for i := 0; i < timeoutSec*2; i++ {
		if ok, _ := dockerDaemonOK(); ok {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// dockerLogHint 从 dockerd 日志里抓一句能听懂的话，别让用户自己看英文日志。
func dockerLogHint() string {
	out, _, _ := runRoot("tail", []string{"-n", "40", "/var/log/dockerd.log"}, 8*time.Second)
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "operation not permitted") || strings.Contains(low, "permission denied") && strings.Contains(low, "iptables"):
		return "这台机器的内核不让 Docker 建网络（多半它自己就跑在容器里）。换成普通 KVM 云服务器就行"
	case strings.Contains(low, "read-only file system"):
		return "系统关键目录是只读的，这台机器装不了 Docker，换普通云服务器"
	case strings.Contains(low, "address already in use"):
		return "端口被别的程序占了，先停掉占用的程序再启动"
	case strings.Contains(low, "no space left"):
		return "磁盘满了，先清理空间再启动"
	}
	return "原因看 /var/log/dockerd.log 最后几行"
}

// ---------- 给小白看的格式化 ----------

// dockerFmtPorts 把 0.0.0.0:8080->80/tcp, :::8080->80/tcp 变成 8080→80
func dockerFmtPorts(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "没开端口"
	}
	seen := map[string]bool{}
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, ":::") {
			continue // IPv6 那条和 IPv4 是同一个端口，重复
		}
		p = strings.TrimPrefix(p, "0.0.0.0:")
		p = strings.TrimPrefix(p, "[::]:")
		p = strings.TrimSuffix(p, "/tcp")
		p = strings.TrimSuffix(p, "/udp")
		p = strings.Replace(p, "->", "→", 1)
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return "没开端口"
	}
	return strings.Join(out, "，")
}

// dockerHumanStatus 把 Up 2 hours / Exited (0) 3 hours ago 翻成中文
func dockerHumanStatus(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, "Up "):
		return "已运行 " + dockerZhDur(strings.TrimPrefix(s, "Up "))
	case strings.HasPrefix(s, "Exited ("):
		if i := strings.Index(s, ") "); i > 0 {
			return "已停 " + dockerZhDur(s[i+2:])
		}
		return "已停"
	case strings.HasPrefix(s, "Created"):
		return "建好了，还没启动过"
	case strings.HasPrefix(s, "Restarting"):
		return "正在重启"
	case strings.HasPrefix(s, "Paused"):
		return "已暂停"
	case strings.HasPrefix(s, "Dead"):
		return "坏了，建议删掉重建"
	}
	return s
}

var dockerDurReplacer = strings.NewReplacer(
	"Less than a second", "不到 1 秒",
	"About a minute", "约 1 分钟",
	"About an hour", "约 1 小时",
	" seconds", " 秒", " minutes", " 分钟", " hours", " 小时",
	" days", " 天", " weeks", " 周", " months", " 个月", " years", " 年",
	"second", "秒", "minute", "分钟", "hour", "小时", "day", "天",
	"week", "周", "month", "个月", "year", "年",
	" ago", "前",
	"(healthy)", "（正常）", "(unhealthy)", "（异常）", "(health: starting)", "（检查中）",
)

func dockerZhDur(s string) string {
	s = strings.TrimSpace(s)
	s = dockerDurReplacer.Replace(s)
	return strings.TrimSpace(s)
}

// dockerMirrorSetup 给国内机器配上镜像加速。
// 不加这一步，「Docker 装好了」也是半成品：docker.io 在国内基本拉不动，
// 用户点开容器页永远只能看到报错。只在没有 daemon.json 时写，不覆盖用户自己的配置。
func dockerMirrorSetup() {
	const path = "/etc/docker/daemon.json"
	if _, err := os.Stat(path); err == nil {
		return // 用户已经配过，尊重原样
	}
	_ = os.MkdirAll("/etc/docker", 0o755)
	if err := os.WriteFile(path, []byte(dockerDaemonDefault), 0o644); err != nil {
		return
	}
	// 配置要重启守护进程才生效；失败不打断安装流程，后面 dockerReady 会如实反馈
	_, _, _ = runRoot("systemctl", []string{"restart", "docker"}, 120*time.Second)
}

const dockerDaemonDefault = `{
  "registry-mirrors": [
    "https://mirror.ccs.tencentyun.com",
    "https://docker.m.daocloud.io",
    "https://docker.1panel.live"
  ],
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "20m",
    "max-file": "3"
  }
}
`
