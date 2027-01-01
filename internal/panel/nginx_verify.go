// nginx 重载验真。
//
// 为什么需要这个文件：`systemctl reload nginx` 和 `nginx -s reload` 干的事，
// 本质上都是给 master 进程发一个 HUP 信号。信号递送成功，命令就返回 0——
// 至于 nginx 拿到新配置之后能不能绑上端口、引用的证书文件还在不在，
// 它一个字都不会告诉你。真正的失败只出现在 error.log 的 [emerg] 那一行里。
//
// 结果就是用户最容易被骗的那一类：面板说"站点创建成功"，网站却压根打不开；
// 而且这份坏配置会一直卡在那儿，之后每一次配置变更都不生效，面板照样说成功。
//
// 所以重载完必须回读一次：日志里新增了 [emerg] 就算失败；配置里独占的端口
// 没在监听也算失败。两样都过，才敢跟用户说"生效了"。
package panel

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const nginxErrorLogPath = "/var/log/nginx/error.log"

var (
	listenLineRe = regexp.MustCompile(`(?m)^\s*listen\s+([^;]+);`)
	portNumRe    = regexp.MustCompile(`[0-9]{1,5}`)
	// 端口要从「bind() to 0.0.0.0:8888 failed」这种片段里取。
	// 不能在整行里找「:数字」——日志行开头是时间 14:14:29，会先匹到 14。
	bindAddrRe = regexp.MustCompile(`bind\(\) to ([^\s]+) failed`)
	addrPortRe = regexp.MustCompile(`:([0-9]{1,5})$`)
)

// 下面几个变量是给单测留的替换口：测试机上没有真 nginx、也不该真等时间。
// 生产里它们永远是默认实现。
var (
	nginxLogMarkFn   = nginxLogMark
	nginxLogSinceFn  = nginxLogSince
	portListeningFn  = portListening
	nginxReloadSleep = time.Sleep
)

// nginxLogMark 记下重载前日志文件的大小，用来只看新增内容。
// 读不到（非 root、容器里路径不同）返回 -1，表示这一步测不了，别拿它冤枉 nginx。
func nginxLogMark() int64 {
	st, err := os.Stat(nginxErrorLogPath)
	if err != nil {
		return -1
	}
	return st.Size()
}

// nginxLogSince 读 mark 之后新增的日志。日志轮转过（现在比 mark 还小）就只读尾部。
func nginxLogSince(mark int64) string {
	if mark < 0 {
		return ""
	}
	// #nosec G304 -- 固定系统日志路径，不接受外部输入
	f, err := os.Open(nginxErrorLogPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= mark {
		return ""
	}
	const maxTail = 64 << 10
	off := mark
	if st.Size()-off > maxTail {
		off = st.Size() - maxTail
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil {
		return ""
	}
	return string(buf)
}

// listenPortsOf 从一份站点配置里取出它要监听的端口。
// 支持 listen 80; / listen 8085; / listen 0.0.0.0:8085; / listen [::]:8085 ssl;
func listenPortsOf(conf string) []int {
	if strings.TrimSpace(conf) == "" {
		return nil
	}
	var out []int
	seen := map[int]bool{}
	for _, m := range listenLineRe.FindAllStringSubmatch(conf, -1) {
		nums := portNumRe.FindAllString(m[1], -1)
		if len(nums) == 0 {
			continue
		}
		p, err := strconv.Atoi(nums[len(nums)-1])
		if err != nil || p < 1 || p > 65535 || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// explainNginxReloadFail 把 error.log 里那行 [emerg] 翻成"出了什么事、怎么办"。
// 直接把英文甩给用户等于什么都没说，他还得回来问。
func explainNginxReloadFail(tail string) string {
	// 一次重载可能吐好几行 [emerg]。先在所有行里找说得清的那条：
	// 第一行往往是泛泛的 "still could not bind()"，真正的原因在下一行。
	var lines []string
	for _, ln := range strings.Split(tail, "\n") {
		if strings.Contains(ln, "[emerg]") {
			lines = append(lines, ln)
		}
	}
	for _, ln := range lines {
		low := strings.ToLower(ln)
		switch {
		case strings.Contains(low, "address already in use") || strings.Contains(low, "could not bind"):
			if m := bindAddrRe.FindStringSubmatch(ln); len(m) == 2 {
				if pm := addrPortRe.FindStringSubmatch(m[1]); len(pm) == 2 {
					return fmt.Sprintf("端口 %s 已经被别的程序占着了，新配置没能生效（原来的网站还照常开着）。换一个端口，或者先把占着它的程序停掉再试", pm[1])
				}
				return fmt.Sprintf("%s 这个地址绑不上（端口被别的程序占着了），新配置没能生效。换一个端口再试", m[1])
			}
			return "配置里的端口已经被别的程序占着了，新配置没能生效（原来的网站还照常开着）。换一个端口再试"
		case strings.Contains(low, "cannot load certificate") || strings.Contains(low, "bio_new_file"):
			return "这个站的配置引用了证书文件，但那个文件已经不在了（重装面板后最常见）。重新申请一次证书，或者先把这个站的 HTTPS 关掉再试"
		case strings.Contains(low, "no such file or directory"):
			return "配置里指向的目录不存在，检查一下网站根目录还在不在"
		case strings.Contains(low, "unknown directive"):
			return "这台机器的 nginx 版本太老，认不出配置里的写法，先把 nginx 升到 1.18 以上再试"
		case strings.Contains(low, "duplicate default server"):
			return "有两份配置都抢着占 80 的默认位。面板自己的兜底页会自动让位，再试一次多半就过了；还不行就是机器上另有旧配置占着，把 conf.d 里 sanyi- 开头那份不认识的改名加 .off 停掉再试"
		}
	}
	// 一条都对不上常见毛病，就把第一行的原文翻出来，总比"不知道哪里错了"强。
	if len(lines) > 0 {
		ln := lines[0]
		if i := strings.Index(ln, "[emerg]"); i >= 0 {
			msg := strings.TrimSpace(ln[i+len("[emerg]"):])
			return "nginx 拒绝加载这份配置：" + firstLine(msg)
		}
	}
	return "nginx 没能加载新配置（错误日志里没有更具体的原因）"
}

// verifyNginxReload 重载之后验真。mark 是重载前的日志位置，conf 是刚发布的配置正文。
//
// 判断顺序：
//  1. error.log 新增内容里有 [emerg] → 失败（端口被占、证书缺失这类）
//  2. 配置里的独占端口（80/443 以外的）没有在监听 → 失败
//     80 和 443 是所有站共用的，多个站一起挂在上面，靠它判断等于没判断。
func verifyNginxReload(mark int64, conf string) error {
	// 平滑重载不是瞬间完成：master 读完配置、新 worker 起来、端口绑上，总得给点时间。
	// 400ms 是实测够用的值，慢机器上再复查一次就够。
	nginxReloadSleep(400 * time.Millisecond)

	if tail := nginxLogSinceFn(mark); strings.Contains(tail, "[emerg]") {
		return fmt.Errorf("%s", explainNginxReloadFail(tail))
	}

	for _, port := range listenPortsOf(conf) {
		if port == 80 || port == 443 {
			continue
		}
		if portListeningFn(port) {
			continue
		}
		// 再等一会儿复查一次，别把"还没起来"当成"起不来"。
		nginxReloadSleep(800 * time.Millisecond)
		if portListeningFn(port) {
			continue
		}
		return fmt.Errorf("配置写好了，但 %d 端口没有真正打开，这个站现在打不开。多半是配置里某个目录或证书文件不存在，去日志页看看最新那条红色报错", port)
	}
	return nil
}
