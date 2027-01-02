// 容器型应用：一个应用就是一个容器。
//
// 为什么不另起一套：反代那半截和原生程序一模一样——都是 "本机某个端口，
// nginx 转进去"。差别只在"端口后面是谁"：原生程序归 systemd 或用户自己起，
// 容器归 docker 起。所以台账（App）、反代生成（renderAppConf/publishApp）、
// 端口挑选（pickFreeAppPort）、域名查重全部复用，只在这几处换实现：
// 起停、状态、日志、删除。
//
// 口径：镜像名、卷、环境变量一律作为独立参数交给 docker，不拼 shell；
// 卷的宿主机路径走应用工作目录那套白名单（/www /opt /srv /home 之下），
// 免得有人把 /etc 或面板数据目录挂进一个来路不明的镜像里。
package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// appCtrKind 台账里区分"原生程序"和"容器"。
	appCtrKind = "container"
	// appCtrRestartPolicy 面板管的容器一律这个：开机回来、崩了自己起，
	// 但用户手动停掉之后不要再自己爬起来（那才是"我让你停"的意思）。
	appCtrRestartPolicy = "unless-stopped"
	appCtrMaxVolumes    = 8
	appCtrMaxEnv        = 32
	appCtrMemMinMB      = 32
	appCtrLogTail       = 200
	// 日志上限。docker 默认是不封顶的：daemon 没配 max-size 时，一个话多的程序
	// （每秒一行访问日志那种）几天就能把磁盘写满，然后整台机器跟着出事。
	// 面板自己起的容器一律带上限，不指望用户先去改 daemon.json。
	appCtrLogMaxSize = "10m"
	appCtrLogMaxFile = "3"
)

var (
	appCtrOpTimeout   = 90 * time.Second
	appCtrPullTimeout = 15 * time.Minute
	appCtrWaitListen  = 20 * time.Second

	// 镜像名：仓库/名字:标签，允许 registry 带端口和路径。不给空格、$、;、反引号留口子。
	appCtrImageRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]{0,199}$`)
	// 环境变量名：POSIX 那套。
	appCtrEnvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// appCtrDocker 所有容器操作都从这一个口子出去，测试里换成假的。
var appCtrDocker = func(args []string, timeout time.Duration) (string, int, error) {
	return runRoot("docker", args, timeout)
}

// appCtrPrecheck 起容器之前先确认 docker 在、服务也在跑。分开成变量是为了
// 测试能只验"拉镜像→起容器→验端口"这段顺序，不用真装 docker。
var appCtrPrecheck = func() error {
	if !dockerInstalled() {
		return fmt.Errorf("这台机器还没装 Docker。先去「容器」页把它装上，回来再点一次")
	}
	if ok, why := dockerDaemonOK(); !ok {
		return fmt.Errorf("%s。去「容器」页点「启动 Docker」，起来后再点一次", why)
	}
	return nil
}

// appCtrWaitPortUp 起完容器等端口通。替身化是为了测试不用真等 20 秒。
var appCtrWaitPortUp = appTargetUp

// appCtrName 容器名。和 systemd 单元共用 sanyi-app- 前缀：
// 孤儿扫描、备份范围、客服让人"docker ps 看一眼"都认这一个名字。
func appCtrName(name string) string { return appSvcPrefix + name }

// ---------- 校验：全部在进 docker 之前做完 ----------

func appCtrImageCheck(raw string) (string, error) {
	img := strings.TrimSpace(raw)
	if img == "" {
		return "", fmt.Errorf("要填镜像，比如 nginx:alpine、redis:7、ghcr.io/你的人/程序:v1")
	}
	if !appCtrImageRe.MatchString(img) {
		return "", fmt.Errorf("镜像名只能用字母、数字和 . _ / : @ -，中间不能有空格或引号。比如 nginx:alpine")
	}
	if strings.Contains(img, "..") {
		return "", fmt.Errorf("镜像名里不能有 ..")
	}
	return img, nil
}

// appCtrPortCheck 容器里的端口。容器内 80 是正常的（外面才是 1024 以上）。
func appCtrPortCheck(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("要填容器里那个程序听的端口：nginx 是 80、node 常见 3000、mysql 是 3306")
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("容器里的端口填 1~65535 的数字")
	}
	return p, nil
}

// appCtrHostPortCheck 本机暴露端口。留空返回 0，由调用方挑一个。
func appCtrHostPortCheck(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	p, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("本机端口只填数字，或者留空让面板挑")
	}
	// 复用反代那套：不许 1024 以下、不许 80/443、不许面板自己的端口。
	if _, err := parseAppTarget("127.0.0.1:" + strconv.Itoa(p)); err != nil {
		return 0, err
	}
	return p, nil
}

// appCtrVolumeCheck 一条卷：宿主机目录:容器里的目录。
func appCtrVolumeCheck(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("空的")
	}
	if strings.Count(s, ":") != 1 {
		return "", fmt.Errorf("数据目录要写成「宿主机目录:容器里的目录」，中间只有一个冒号，比如 /www/myapp/data:/data")
	}
	parts := strings.SplitN(s, ":", 2)
	host := filepath.Clean(strings.TrimSpace(parts[0]))
	ctr := filepath.Clean(strings.TrimSpace(parts[1]))
	// 宿主机这边用应用工作目录那套白名单，只改措辞。
	if err := appSvcValidateWorkDir(host); err != nil {
		return "", fmt.Errorf("%s", strings.ReplaceAll(err.Error(), "工作目录", "数据目录"))
	}
	if !strings.HasPrefix(ctr, "/") {
		return "", fmt.Errorf("容器里的目录要从 / 开头，比如 /data")
	}
	if ctr == "/" {
		return "", fmt.Errorf("容器里的目录不能是根目录 /，那样容器自己整个文件系统都被盖住")
	}
	if strings.Contains(ctr, "..") {
		return "", fmt.Errorf("容器里的目录里不能有 ..")
	}
	return host + ":" + ctr, nil
}

// appCtrEnvCheck 环境变量：一行一个 KEY=VALUE，# 开头的行当注释丢掉。
//
// 值只去掉行尾的回车（Windows 上复制来的会有），中间和尾部空格都原样留着：
// 有的密码就是以空格结尾，trim 掉就登不进去了。
func appCtrEnvCheck(rawText string) ([]string, error) {
	out := make([]string, 0, 4)
	for _, raw := range strings.Split(rawText, "\n") {
		ln := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(ln) == "" || strings.HasPrefix(strings.TrimSpace(ln), "#") {
			continue
		}
		eq := strings.Index(ln, "=")
		if eq <= 0 {
			return nil, fmt.Errorf("环境变量一行一个，写成 KEY=VALUE。这一行看不懂：%s", strings.TrimSpace(ln))
		}
		key := strings.TrimSpace(ln[:eq])
		val := ln[eq+1:]
		if !appCtrEnvKeyRe.MatchString(key) {
			return nil, fmt.Errorf("环境变量名只能用字母、数字和下划线，且不能以数字开头：%s", key)
		}
		if len(val) > 1024 {
			return nil, fmt.Errorf("环境变量 %s 的值太长（超过 1024 字），长的内容请写成配置文件挂进去", key)
		}
		if strings.ContainsAny(val, "\r\n\x00") {
			return nil, fmt.Errorf("环境变量 %s 的值里有换行或控制字符", key)
		}
		out = append(out, key+"="+val)
		if len(out) > appCtrMaxEnv {
			return nil, fmt.Errorf("环境变量最多 %d 条，再多就写在配置文件里挂进去", appCtrMaxEnv)
		}
	}
	return out, nil
}

// appCtrMemCheck 内存上限（MB）。0 表示不设。
func appCtrMemCheck(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	mb, err := strconv.Atoi(s)
	if err != nil || mb < appCtrMemMinMB || mb > 65536 {
		return 0, fmt.Errorf("内存上限填 %d~65536 之间的整数（MB）；拿不准就留空，留空就是不限", appCtrMemMinMB)
	}
	return mb, nil
}

// ---------- 起容器的命令行 ----------

// appCtrRunArgs 生成 docker run 的参数。纯函数，测试直接比字符串。
//
// 顺序有讲究：--restart 和 --memory 在镜像前面，镜像永远最后一个参数
// （docker 的口径就是这样，镜像后面再跟东西就变成容器里的命令了）。
func appCtrRunArgs(a App, hostPort int) []string {
	args := []string{
		"run", "-d",
		"--name", appCtrName(a.Name),
		"--restart", appCtrRestartPolicy,
		"--label", "sanyi.app=" + a.Name,
		// 只绑本机回环：外面的人必须走 nginx 才能进来，直接暴露端口
		// 等于绕过了 80/443 那套（证书、日志、限流全失效）。
		"-p", "127.0.0.1:" + strconv.Itoa(hostPort) + ":" + strconv.Itoa(a.CtrPort),
		// 日志封顶：一个容器最多 10m×3=30m，转着用，不会把盘吃光。
		"--log-opt", "max-size=" + appCtrLogMaxSize,
		"--log-opt", "max-file=" + appCtrLogMaxFile,
	}
	if a.MemMB > 0 {
		args = append(args, "--memory", strconv.Itoa(a.MemMB)+"m")
	}
	for _, v := range a.Volumes {
		args = append(args, "-v", v)
	}
	for _, e := range a.Env {
		args = append(args, "-e", e)
	}
	return append(args, a.Image)
}

// ---------- 看容器现在什么样 ----------

// appCtrState 从 docker inspect 读出来的真相（台账说什么不算）。
type appCtrState struct {
	Exists   bool
	Running  bool
	Status   string
	Restart  string
	MemMB    int64
	Binds    []string
	HostIPs  []string
	Image    string
	EnvCount int
	Ports    []string // "127.0.0.1:10020->80/tcp"，给页面直接看
}

// appCtrInspect 问 docker。容器不存在时返回零值（Exists=false）。
func appCtrInspect(name string) appCtrState {
	out, code, err := appCtrDocker([]string{"inspect", appCtrName(name)}, appCtrOpTimeout)
	if err != nil || code != 0 {
		return appCtrState{}
	}
	return appCtrParseInspect(out)
}

// appCtrParseInspect 解析 docker inspect 的 JSON。纯函数，能拿真输出喂测试。
func appCtrParseInspect(out string) appCtrState {
	var arr []struct {
		State struct {
			Running bool   `json:"Running"`
			Status  string `json:"Status"`
		} `json:"State"`
		HostConfig struct {
			RestartPolicy struct {
				Name string `json:"Name"`
			} `json:"RestartPolicy"`
			Memory int64    `json:"Memory"`
			Binds  []string `json:"Binds"`
			// PortBindings: {"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"10020"}]}
			PortBindings map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"PortBindings"`
		} `json:"HostConfig"`
		Config struct {
			Image string   `json:"Image"`
			Env   []string `json:"Env"`
		} `json:"Config"`
	}
	if err := json.Unmarshal([]byte(out), &arr); err != nil || len(arr) == 0 {
		return appCtrState{}
	}
	c := arr[0]
	st := appCtrState{
		Exists:   true,
		Running:  c.State.Running,
		Status:   c.State.Status,
		Restart:  c.HostConfig.RestartPolicy.Name,
		MemMB:    c.HostConfig.Memory / (1024 * 1024),
		Binds:    append([]string(nil), c.HostConfig.Binds...),
		Image:    c.Config.Image,
		EnvCount: len(c.Config.Env),
	}
	for key, binds := range c.HostConfig.PortBindings {
		for _, b := range binds {
			st.HostIPs = append(st.HostIPs, b.HostIP)
			st.Ports = append(st.Ports, b.HostIP+":"+b.HostPort+"->"+key)
		}
	}
	return st
}

// ---------- 干活 ----------

// appCtrDeploy 拉镜像、起容器，等到端口真的通。
// 返回的 warn 不是错误：容器起来了但端口没通，属于"建成了要提醒你一句"。
func appCtrDeploy(a App, hostPort int, stage func(string)) (string, error) {
	if err := appCtrPrecheck(); err != nil {
		return "", err
	}
	// 数据目录先建好再挂：docker 遇到不存在的宿主目录会自动建，但建出来是 root 的、
	// 而且失败时报错很难懂。面板自己建，出问题能说清楚是哪个目录。
	for _, v := range a.Volumes {
		// 台账里的卷不一定是这次表单填的——可能是从别的机器恢复备份搬来的，
		// 所以这里按同一套规则再校验一次，不合法就拒绝部署，而不是照着它建目录。
		clean, verr := appCtrVolumeCheck(v)
		if verr != nil {
			return "", fmt.Errorf("这条应用的数据目录不合法（%s）：%s。点「改」改对了再存一次", v, verr.Error())
		}
		host := strings.SplitN(clean, ":", 2)[0] // 已经过 appSvcValidateWorkDir 白名单，只可能落在 /www /opt /srv /home 下
		if err := os.MkdirAll(host, 0o755); err != nil {
			return "", fmt.Errorf("数据目录 %s 建不出来：%s", host, err.Error())
		}
	}
	stage("拉镜像（第一次要几分钟，别关页面）")
	if out, code, err := appCtrDocker([]string{"pull", a.Image}, appCtrPullTimeout); err != nil || code != 0 {
		return "", fmt.Errorf("%s", appCtrPullErr(out))
	}
	// 同名容器先清掉：改配置就是重建，不重建改了也没用。
	appCtrRemoveQuiet(a.Name)
	stage("起容器")
	out, code, err := appCtrDocker(appCtrRunArgs(a, hostPort), appCtrOpTimeout)
	if err != nil || code != 0 {
		// 起一半失败时 docker 可能留了个停着的容器，清掉免得下次撞名
		appCtrRemoveQuiet(a.Name)
		return "", fmt.Errorf("容器没起来：%s", dockerHumanErr(out))
	}
	stage("等端口")
	deadline := time.Now().Add(appCtrWaitListen)
	for time.Now().Before(deadline) {
		if appCtrWaitPortUp("127.0.0.1:" + strconv.Itoa(hostPort)) {
			return "", nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return "容器已经起来了，但 " + strconv.Itoa(int(appCtrWaitListen.Seconds())) +
		" 秒内本机端口没通。多数是容器里的程序还没起好、或者「容器里的端口」填错了。" +
		"点「看日志」看它自己说了什么", nil
}

// appCtrPullErr 拉镜像失败的原因翻译。docker 的原话对新手等于没说。
func appCtrPullErr(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "manifest unknown"), strings.Contains(low, "not found"),
		strings.Contains(low, "repository does not exist"):
		return "仓库里没有这个镜像。检查镜像名和标签，比如 nginx:alpine 别少写末尾的字母"
	case strings.Contains(low, "pull access denied"), strings.Contains(low, "unauthorized"):
		return "这个镜像要登录才能拉（私有仓库），这台机器还没登录过它"
	case strings.Contains(low, "no space left"):
		return "磁盘满了，先清点空间再拉"
	case strings.Contains(low, "deadline exceeded"), strings.Contains(low, "timeout"):
		return "拉镜像超时了。国内直连 Docker Hub 经常这样，先给 Docker 配一个加速地址，再点一次"
	case strings.Contains(low, "cannot connect"), strings.Contains(low, "connection refused"):
		return "连不上 Docker 服务，先去「容器」页把它启动"
	case strings.Contains(low, "toomanyrequests"), strings.Contains(low, "rate limit"):
		return "Docker Hub 限流了（同一出口 IP 拉太多），过一会儿再点，或者配个镜像加速地址"
	}
	if l := firstLine(out); l != "" {
		return l
	}
	return "拉镜像没成功，点「看日志」看具体报错"
}

// appCtrRemoveQuiet 删容器，不关心结果（不存在、正忙都无所谓）。
func appCtrRemoveQuiet(name string) {
	_, _, _ = appCtrDocker([]string{"rm", "-f", appCtrName(name)}, appCtrOpTimeout)
}

// appCtrRemove 删容器并如实报错，给"删除应用"用。
func appCtrRemove(name string) error {
	out, code, err := appCtrDocker([]string{"rm", "-f", appCtrName(name)}, appCtrOpTimeout)
	if err != nil || code != 0 {
		low := strings.ToLower(out)
		if strings.Contains(low, "no such container") || strings.Contains(low, "no such object") {
			return nil // 本来就没有，算删掉了
		}
		return fmt.Errorf("%s", dockerHumanErr(out))
	}
	return nil
}

// appCtrAction 启停重启。容器名带 sanyi-app- 前缀，走的还是 docker 白名单那套。
func appCtrAction(name, action string) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("不支持的操作")
	}
	return dockerAction(appCtrName(name), action)
}

// appCtrLogsText 最近几行日志。docker logs 把容器 stdout 和 stderr 混在一起打到 stderr，
// 所以这里两路都收。
func appCtrLogsText(name string, lines int) string {
	if lines <= 0 || lines > 2000 {
		lines = appCtrLogTail
	}
	out, _, _ := appCtrDocker([]string{"logs", "--tail", strconv.Itoa(lines), appCtrName(name)}, appCtrOpTimeout)
	return strings.TrimRight(out, "\n")
}

// appCtrHostPortOf 从台账里的 Target 拿本机端口。容器型应用的 Target 就是暴露端口。
func appCtrHostPortOf(a App) int {
	t := strings.TrimSpace(a.Target)
	i := strings.LastIndex(t, ":")
	if i < 0 {
		return 0
	}
	p, _ := strconv.Atoi(t[i+1:])
	return p
}

// appCtrDataDirOf 容器型应用"东西在哪儿"。容器本身没有安装目录，
// 能指给人看的只有数据目录——备份、迁移、删了之后去哪儿找文件都指它。
func appCtrDataDirOf(a App) string {
	if len(a.Volumes) > 0 {
		return strings.SplitN(a.Volumes[0], ":", 2)[0]
	}
	return ""
}
