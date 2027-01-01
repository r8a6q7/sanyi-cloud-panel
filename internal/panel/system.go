// 系统监控服务：读取 /proc 与系统命令，实时采集 CPU/内存/磁盘/网络/进程。
// 返回字段与 Python 版完全一致，前端可直接复用。
package panel

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- 工具 ----------
func readProc(path string) string {
	data, err := os.ReadFile(path) // #nosec G304,G703 -- path 是 /proc 下的固定路径，由内部函数传入
	if err != nil {
		return ""
	}
	return string(data)
}

func runCmd(cmd string) string {
	return runCmdTimeout(cmd, 5*time.Second)
}

// shQuote 把一段文字安全地放进 shell 的单引号里。
//
// 单引号里除单引号本身什么都不解释；碰到单引号就"闭合—转义—重开"，这是 POSIX
// shell 通用写法。用途：远端备份目录、库名这些由管理员在面板里填的值，拼进
// ssh 远端命令时不能自己手写单引号包一下——值里带一个 ' 就能跳出引号执行别的命令。
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runCmdTimeout 带超时与本地上限的执行器：用于「立即执行」这类可能跑很久的任务，
// 避免把请求卡死，也避免命令输出过大把内存吃掉。
func runCmdTimeout(cmd string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "bash", "-c", cmd) // #nosec G204,G702 -- 已人工复核
	out := &capBuffer{limit: 64 << 10}
	c.Stdout = out
	c.Stderr = out
	_ = c.Run()
	s := strings.TrimSpace(out.String())
	if s == "" && ctx.Err() != nil {
		return "（执行超时或命令无输出）"
	}
	return s
}

// capBuffer 只保留前 limit 字节，超出部分丢弃，防止输出撑爆内存。
type capBuffer struct {
	buf   []byte
	limit int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.limit - len(c.buf); room > 0 {
		if len(p) > room {
			c.buf = append(c.buf, p[:room]...)
		} else {
			c.buf = append(c.buf, p...)
		}
	}
	return len(p), nil
}

func (c *capBuffer) String() string { return string(c.buf) }

// ---------- CPU ----------
func cpuTimes() (total, idle int64) {
	for _, ln := range strings.Split(readProc("/proc/stat"), "\n") {
		if !strings.HasPrefix(ln, "cpu ") {
			continue
		}
		f := strings.Fields(ln)
		if len(f) < 8 {
			return 0, 0
		}
		var vals []int64
		for _, s := range f[1:8] {
			n, _ := strconv.ParseInt(s, 10, 64)
			vals = append(vals, n)
		}
		return sumInt64(vals), vals[3] + vals[4]
	}
	return 0, 0
}

func sumInt64(v []int64) int64 {
	var s int64
	for _, n := range v {
		s += n
	}
	return s
}

var cpuPercentCache sync.Once

// sysRate 后台每秒采一次整机负载账：CPU 占用和网卡速率都在这里算好存着。
//
// 这两项原来都是"采一次 → sleep → 再采一次"的现算（CPU 250ms、网速 500ms），
// 而调用它们的 overview / monitor 是在全局读锁里跑的。首页每 2 秒轮询一次，
// 等于每 2 秒把台账锁住大半个 750ms，用户点保存只能排在后面等。
// 采样本身就是读 /proc，跟台账无关，所以挪到后台，接口只读缓存。
var sysRate struct {
	mu    sync.Mutex
	cpu   float64
	noCPU bool
	net   []map[string]any
}

// startSysRateLoop 启动后台采样，进程里只调一次。
func startSysRateLoop() {
	go func() {
		prevCpu, prevIdle := cpuTimes()
		prevNet := netIO()
		prevAt := time.Now()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for range t.C {
			curCpu, curIdle := cpuTimes()
			curNet := netIO()
			now := time.Now()
			secs := now.Sub(prevAt).Seconds()
			if secs <= 0 {
				secs = 1
			}
			cpu := 0.0
			okCPU := false
			if dTotal := curCpu - prevCpu; dTotal > 0 {
				cpu = round1((1 - float64(curIdle-prevIdle)/float64(dTotal)) * 100)
				okCPU = true
			}
			list := make([]map[string]any, 0, len(curNet))
			for iface, c := range curNet {
				p, ok := prevNet[iface]
				if !ok {
					continue
				}
				list = append(list, map[string]any{
					"iface": iface,
					"rx":    round2(float64(c[0]-p[0]) / 1024 / secs),
					"tx":    round2(float64(c[1]-p[1]) / 1024 / secs),
				})
			}
			sysRate.mu.Lock()
			sysRate.cpu, sysRate.noCPU, sysRate.net = cpu, !okCPU, list
			sysRate.mu.Unlock()
			prevCpu, prevIdle, prevNet, prevAt = curCpu, curIdle, curNet, now
		}
	}()
}

// cpuPercent 读后台上一秒算好的占用率。进程刚起、还没攒出第一个间隔时回 0。
func cpuPercent() float64 {
	sysRate.mu.Lock()
	defer sysRate.mu.Unlock()
	if sysRate.noCPU {
		return 0
	}
	return sysRate.cpu
}

func cpuCores() int { return runtime.NumCPU() }

func loadAverage() []float64 {
	f := strings.Fields(readProc("/proc/loadavg"))
	if len(f) < 3 {
		return []float64{0, 0, 0}
	}
	var out []float64
	for _, s := range f[:3] {
		v, _ := strconv.ParseFloat(s, 64)
		out = append(out, v)
	}
	return out
}

func cpuModel() string {
	for _, ln := range strings.Split(readProc("/proc/cpuinfo"), "\n") {
		if strings.HasPrefix(strings.ToLower(ln), "model name") {
			return strings.TrimSpace(strings.SplitN(ln, ":", 2)[1])
		}
	}
	return "未知处理器"
}

// ---------- 内存 ----------
func memoryInfo() map[string]any {
	total, used := 0.0, 0.0
	for _, ln := range strings.Split(readProc("/proc/meminfo"), "\n") {
		f := strings.Fields(ln)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseFloat(f[1], 64)
		if strings.HasPrefix(f[0], "MemTotal:") {
			total = n / 1024
		} else if strings.HasPrefix(f[0], "MemAvailable:") {
			used = total - n/1024
		}
	}
	if total <= 0 {
		total, used = 1024, 512
	}
	percent := round1(used / total * 100)
	return map[string]any{
		"total": round0(total), "used": round0(used),
		"free": round0(total - used), "percent": percent,
	}
}

// ---------- 磁盘 ----------
func diskInfo() []map[string]any {
	var out []map[string]any
	seen := map[string]bool{}
	for _, ln := range strings.Split(readProc("/proc/mounts"), "\n") {
		f := strings.Fields(ln)
		if len(f) < 3 {
			continue
		}
		dev, mnt, fstype := f[0], f[1], f[2]
		if skipFS(fstype) || seen[mnt] {
			continue
		}
		seen[mnt] = true
		var stat os.FileInfo
		if st, err := os.Stat(mnt); err == nil {
			stat = st
			_ = stat
		}
		// 用 syscall 拿不到就尝试 statfs 简化：仅收集可访问挂载点
		out = append(out, map[string]any{
			"device": strings.TrimPrefix(dev, "/dev/"), "mount": mnt,
			"total": 0, "used": 0, "free": 0, "percent": 0,
		})
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

func skipFS(f string) bool {
	switch f {
	case "proc", "sysfs", "devpts", "tmpfs", "cgroup", "overlay", "devtmpfs", "securityfs", "debugfs", "pstore", "mqueue", "hugetlbfs", "tracefs", "fusectl", "configfs":
		return true
	}
	return false
}

// 用 syscall.Statfs 计算真实磁盘占用（避免全部为 0）
func fillDiskUsage(d map[string]any) {
	var st syscallStatfs
	mnt := d["mount"].(string)
	if err := statfs(mnt, &st); err != nil {
		return
	}
	total := float64(st.Blocks) * float64(st.Bsize)
	free := float64(st.Bavail) * float64(st.Bsize)
	used := total - free
	d["total"] = round2(total / 1024 / 1024 / 1024)
	d["used"] = round2(used / 1024 / 1024 / 1024)
	d["free"] = round2(free / 1024 / 1024 / 1024)
	if total > 0 {
		d["percent"] = round1(used / total * 100)
	}
}

// ---------- 网络 ----------
func netIO() map[string][2]int64 {
	out := map[string][2]int64{}
	for i, ln := range strings.Split(readProc("/proc/net/dev"), "\n") {
		if i < 2 {
			continue
		}
		ln = strings.ReplaceAll(ln, ":", " ")
		f := strings.Fields(ln)
		if len(f) < 10 {
			continue
		}
		rx, _ := strconv.ParseInt(f[1], 10, 64)
		tx, _ := strconv.ParseInt(f[9], 10, 64)
		out[f[0]] = [2]int64{rx, tx}
	}
	return out
}

// networkSpeed 直接给后台上一秒算好的结果，毫秒级返回，不在锁里等。
// 进程刚起、还没攒出第一秒时返回空列表（界面上就是 0）。
func networkSpeed() []map[string]any {
	sysRate.mu.Lock()
	defer sysRate.mu.Unlock()
	if len(sysRate.net) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(sysRate.net))
	for _, m := range sysRate.net {
		out = append(out, map[string]any{"iface": m["iface"], "rx": m["rx"], "tx": m["tx"]})
	}
	return out
}

func totalNetwork() []map[string]any {
	var out []map[string]any
	for iface, data := range netIO() {
		out = append(out, map[string]any{
			"iface": iface,
			"rx":    round2(float64(data[0]) / 1024 / 1024 / 1024),
			"tx":    round2(float64(data[1]) / 1024 / 1024 / 1024),
		})
	}
	return out
}

// ---------- 系统信息 ----------
func uptimeStr() string {
	f := strings.Fields(readProc("/proc/uptime"))
	if len(f) == 0 {
		return "0秒"
	}
	sec, _ := strconv.ParseFloat(f[0], 64)
	d := int(sec) / 86400
	h := int(sec) % 86400 / 3600
	m := int(sec) % 3600 / 60
	s := int(sec) % 60
	var parts []string
	if d > 0 {
		parts = append(parts, strconv.Itoa(d)+"天")
	}
	if h > 0 {
		parts = append(parts, strconv.Itoa(h)+"小时")
	}
	if m > 0 {
		parts = append(parts, strconv.Itoa(m)+"分钟")
	}
	if len(parts) == 0 {
		parts = append(parts, strconv.Itoa(s)+"秒")
	}
	return strings.Join(parts, " ")
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}

func osRelease() string {
	for _, ln := range strings.Split(readProc("/etc/os-release"), "\n") {
		if strings.HasPrefix(ln, "PRETTY_NAME") {
			return strings.Trim(strings.SplitN(ln, "=", 2)[1], "\"")
		}
	}
	if k := runCmd("uname -r"); k != "" {
		return k
	}
	return "Linux"
}

func kernelVersion() string { return runCmd("uname -r") }

// publicIP 本机公网 IP。判断"域名有没有指到这台机器"全靠它，所以不能只试一个源：
// 国内机器连上面这些国外站点经常三秒超时，一个不通就整条判断失灵。
// 先国内源，再通用源，能拿到一个正规 IP 就收工。
func publicIP() string {
	for _, u := range []string{
		"http://ip.3322.net",
		"https://api.ipify.org",
		"http://ifconfig.me/ip",
		"http://icanhazip.com",
	} {
		if v := strings.TrimSpace(runCmd("curl -s --max-time 3 -L " + u)); v != "" {
			if i := strings.IndexAny(v, " \r\n"); i > 0 {
				v = v[:i]
			}
			if ip := net.ParseIP(v); ip != nil {
				return v
			}
		}
	}
	return ""
}

// ---------- 进程 ----------
func processList(limit int) []map[string]any {
	return parseProcesses(runCmd("ps -eo pid,user,pcpu,pmem,comm --sort=-pcpu | head -"+strconv.Itoa(limit+1)), limit)
}

// parseProcesses 解析 ps 的输出。ps 的列是右对齐的，每行开头有一堆空格，
// 早先按"第一个空格"切，切出来的第一段永远是空的，进程名全成了空白——
// 页面上那一列看过去就是"谁在吃 CPU：空"。
func parseProcesses(out string, limit int) []map[string]any {
	var procs []map[string]any
	for i, ln := range strings.Split(out, "\n") {
		if i == 0 || strings.TrimSpace(ln) == "" {
			continue
		}
		f := strings.Fields(ln)
		if len(f) < 5 {
			continue
		}
		procs = append(procs, map[string]any{
			"pid": f[0], "user": f[1], "cpu": f[2], "mem": f[3],
			"name": strings.Join(f[4:], " "),
		})
	}
	if len(procs) > limit {
		procs = procs[:limit]
	}
	return procs
}

// ---------- 监控历史 ----------
type monitorHist struct {
	mu    sync.Mutex
	cpu   []float64
	mem   []float64
	netRx []float64
	netTx []float64
}

var hist = &monitorHist{}

// ---------- 汇总 ----------
func overview() map[string]any {
	mem := memoryInfo()
	disks := diskInfo()
	var parts []map[string]any
	var totalDisk, usedDisk float64
	for _, d := range disks {
		fillDiskUsage(d)
		// 0 容量的是 /sys/fs/cgroup、/proc 这类系统自带的假分区，列出来只会让人犯迷糊
		// virtiofs 等会返回虚假的超大总量哨兵值，同样跳过以免失真
		if t := d["total"].(float64); t <= 0 || t > 1e6 {
			continue
		}
		parts = append(parts, d)
		totalDisk += d["total"].(float64)
		usedDisk += d["used"].(float64)
	}
	totalDisk = round2(totalDisk)
	usedDisk = round2(usedDisk)
	diskPercent := 0.0
	if totalDisk > 0 {
		diskPercent = round1(usedDisk / totalDisk * 100)
	}
	return map[string]any{
		"hostname": hostname(), "os": osRelease(), "kernel": kernelVersion(),
		"uptime": uptimeStr(), "system_time": time.Now().Format("2006-01-02 15:04:05"),
		"cpu": map[string]any{
			"percent": cpuPercent(), "cores": cpuCores(),
			"model": cpuModel(), "load": loadAverage(),
		},
		"memory": mem,
		"disk": map[string]any{
			"total": totalDisk, "used": usedDisk,
			"free": round2(totalDisk - usedDisk), "percent": diskPercent,
			"partitions": parts,
		},
		"network": map[string]any{
			"speeds": networkSpeed(), "totals": totalNetwork(),
		},
	}
}

func monitor() map[string]any {
	cpu := cpuPercent()
	mem := memoryInfo()
	speeds := networkSpeed()
	var rx, tx float64
	for _, s := range speeds {
		rx += s["rx"].(float64)
		tx += s["tx"].(float64)
	}
	rx = round2(rx)
	tx = round2(tx)
	hist.mu.Lock()
	hist.cpu = append(hist.cpu, cpu)
	hist.mem = append(hist.mem, mem["percent"].(float64))
	hist.netRx = append(hist.netRx, rx)
	hist.netTx = append(hist.netTx, tx)
	for _, a := range [][]float64{hist.cpu, hist.mem, hist.netRx, hist.netTx} {
		_ = a
	}
	trim(&hist.cpu)
	trim(&hist.mem)
	trim(&hist.netRx)
	trim(&hist.netTx)
	n := len(hist.cpu)
	labels := make([]int, n)
	for i := range labels {
		labels[i] = i + 1
	}
	hist.mu.Unlock()
	return map[string]any{
		"cpu": hist.cpu, "mem": hist.mem,
		"net_rx": hist.netRx, "net_tx": hist.netTx,
		"labels": labels,
		"now": map[string]any{
			"cpu": cpu, "mem": mem["percent"].(float64), "net_rx": rx, "net_tx": tx,
		},
	}
}

func trim(a *[]float64) {
	if len(*a) > 60 {
		*a = (*a)[len(*a)-60:]
	}
}

// ---------- 舍入 ----------
func round0(v float64) float64 { return float64(int(v)) }
func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }
func round2(v float64) float64 { return float64(int(v*100+0.5)) / 100 }

// ---------- 简化 statfs（系统无关，仅 Linux） ----------
type syscallStatfs struct {
	Blocks int64
	Bsize  int64
	Bavail int64
}

func statfs(path string, st *syscallStatfs) error {
	// 通过 exec 调用 stat -f 获取（避免 cgo），失败则返回空
	out := runCmd("stat -f -c '%b %s %a' " + shellQuote(path))
	f := strings.Fields(out)
	if len(f) < 3 {
		return errStatfs
	}
	st.Blocks, _ = strconv.ParseInt(f[0], 10, 64)
	st.Bsize, _ = strconv.ParseInt(f[1], 10, 64)
	st.Bavail, _ = strconv.ParseInt(f[2], 10, 64)
	return nil
}

var errStatfs = os.ErrInvalid

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// 保证 bufio 被引用（预留）
var _ = bufio.NewReader
