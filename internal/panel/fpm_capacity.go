package panel

// PHP 进程数的容量账：这台机器到底养得起几个 PHP 进程。
//
// 为什么要有这个：pm.max_children 是个"上限"，填 200 页面照样保存成功，
// 但机器只有 2G 内存——一忙起来要么开不动新进程（访客排队干等），
// 要么被系统 OOM killer 一刀砍死（网站直接 502）。
// 这种坑不该等用户自己撞，填的时候就把账算给他看。
//
// 算账的口径（很重要，算错就变成瞎管）：
//   - php-fpm 的 dynamic 模式下 max_children 只是天花板，平时不会开满，
//     所以 max_children 超了只提醒，不拦。
//   - 真正常驻占内存的是 pm=static 的 max_children、以及 start_servers /
//     min_spare_servers —— 这些是启动就分配好的，超了才是真会 OOM，必须拦。
//   - 单个进程吃多少，用 ps 实测（中位数），不用 memory_limit 硬算。
//     memory_limit 是"一个脚本最多能用多少"，不是进程实际占多少；
//     拿它乘倍数会把 2G 机器算成要 8G，反而把现状也判死。

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// fpmCapacity 一台机器能养多少 PHP 进程的账。
type fpmCapacity struct {
	TotalMB      int64 `json:"total_mb"`      // 总内存
	AvailableMB  int64 `json:"available_mb"`  // 现在还能用的
	IdleMB       int64 `json:"idle_mb"`       // 空着的时候实测占多少（跑起来会涨）
	PerWorkerMB  int64 `json:"per_worker_mb"` // 算账时用的每进程内存
	Estimated    bool  `json:"estimated"`     // true 表示没跑着的进程，是估的
	SuggestMax   int   `json:"suggest_max"`   // 建议的 max_children
	SuggestSpare int   `json:"suggest_spare"` // 建议的 start_servers / min_spare
	Workers      int   `json:"workers"`       // 现在实际有几个
	BudgetMB     int64 `json:"budget_mb"`     // 能分给 PHP 的额度（可用内存的八成）
	// PoolTotal 扣掉独立身份的站之前，这个版本的池总共能给几个进程。
	// SuggestMax 已经扣过了：它说的是"共享池还能开几个"，不是"整版能开几个"。
	PoolTotal        int             `json:"pool_total"`
	IsolatedChildren int             `json:"isolated_children"`
	IsolatedSites    []sisoSiteUsage `json:"isolated_sites,omitempty"`
}

// fpmVerdict 一次容量判断的结论。
type fpmVerdict struct {
	Level   string `json:"level"`   // ok / warn / block
	Kind    string `json:"kind"`    // resident（常驻太多）/ peak（上限偏大）/ ""
	Message string `json:"message"` // 给人看的一句话
}

// readMemInfo 从 /proc/meminfo 取总内存和可用内存（MB）。取不到返回 0。
func readMemInfo() (total, avail int64) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseInt(f[1], 10, 64) // 单位 kB
		switch f[0] {
		case "MemTotal:":
			total = n / 1024
		case "MemAvailable:":
			avail = n / 1024
		}
	}
	return total, avail
}

// phpWorkerRSS 列出所有 php-fpm 进程各自占多少内存（MB），按大小排好。
//
// 用 ps 一把抓回来自己筛，不写 shell 管道：管道里的 grep 会把 ps 自己那条
// 命令行也匹配上，偶尔就多算一个假进程。
func phpWorkerRSS() []int64 {
	out, code, err := runRoot("ps", []string{"-eo", "rss=,comm="}, 20*time.Second)
	if err != nil || code != 0 {
		return nil
	}
	var rss []int64
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if !strings.Contains(strings.ToLower(strings.Join(f[1:], " ")), "php-fpm") {
			continue
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || kb <= 0 {
			continue
		}
		rss = append(rss, kb/1024)
	}
	sort.Slice(rss, func(i, j int) bool { return rss[i] < rss[j] })
	return rss
}

// median 取中位数。取中位数不取平均：master 进程和个别跑过大脚本的进程
// 会把平均数拉高，估出来的"每进程吃多少"偏大，建议值就偏小。
func median(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	return v[len(v)/2]
}

// measureCapacity 现算一份容量账。
// memoryLimitMB 只在前端没有运行中的进程时用来兜底估算。
func measureCapacity(memoryLimitMB int64) fpmCapacity {
	total, avail := readMemInfo()
	rss := phpWorkerRSS()
	c := fpmCapacity{TotalMB: total, AvailableMB: avail, Workers: len(rss)}
	if p := median(rss); p > 0 {
		c.IdleMB = p
		c.PerWorkerMB = p
		// 空着的 worker 只有七八 M，真跑起 WordPress 会涨到几十 M。
		// 拿空载的数去算，会得出"这台 2G 机器能开 146 个"这种荒唐建议——
		// 所以按 memory_limit 的一半垫一个下限，宁可按大的算。
		if floor := memoryLimitMB / 2; floor > c.PerWorkerMB {
			c.PerWorkerMB = floor
		} else if memoryLimitMB <= 0 && c.PerWorkerMB < 40 {
			c.PerWorkerMB = 40
		}
	} else {
		// 没跑着的进程就只能估。按 memory_limit 算一个偏保守的数，
		// 同时把 Estimated 标上——页面上不能把估的当成实测的报给用户。
		c.Estimated = true
		switch {
		case memoryLimitMB <= 0:
			c.PerWorkerMB = 80
		case memoryLimitMB < 64:
			c.PerWorkerMB = 48
		default:
			c.PerWorkerMB = memoryLimitMB/2 + 32
		}
	}
	if c.AvailableMB <= 0 {
		c.AvailableMB = total / 2 // 读不到 MemAvailable 时按一半算，别给出个 0 去乘
	}
	// 只拿八成可用内存给 PHP：留点余量给突发流量和系统缓存。
	// 这个额度是"账本的唯一口径"：页面上的建议值、保存时的拦截，都用它，
	// 不然账本说最多 7 个、手填 15 个却只提醒不拦，用户就被两套数搞糊涂了。
	if c.AvailableMB > 0 {
		c.BudgetMB = c.AvailableMB * 80 / 100
	}
	c.fillSuggest()
	return c
}

// fillSuggest 按额度算出建议开几个。测量和测试夹具都走这一个函数，
// 免得哪天改了算法，测试还在按老公式自说自话。
func (c *fpmCapacity) fillSuggest() {
	if c.PerWorkerMB <= 0 || c.BudgetMB <= 0 {
		return
	}
	n := int(c.BudgetMB / c.PerWorkerMB)
	if n < 5 {
		n = 5 // 再小的机器也得留几个，不然网站根本没法用
	}
	if n > 200 {
		n = 200
	}
	c.SuggestMax = n
	c.SuggestSpare = n / 4
	if c.SuggestSpare < 2 {
		c.SuggestSpare = 2
	}
	if c.SuggestSpare > 10 {
		c.SuggestSpare = 10
	}
}

// budget 能分给 PHP 的内存额度（MB）。老调用方没填 BudgetMB 时现算，保持同一口径。
func (c fpmCapacity) budget() int64 {
	if c.BudgetMB > 0 {
		return c.BudgetMB
	}
	if c.AvailableMB <= 0 {
		return 0
	}
	return c.AvailableMB * 80 / 100
}

// judgeFPM 拿用户填的进程数跟这台机器的实际内存对一下账。
// pm 是 dynamic / static / ondemand；children 是 max_children；
// start 是 start_servers（ondemand 模式不用它）；spare 是 min_spare_servers。
func judgeFPM(pm string, children, start, spare int, c fpmCapacity) fpmVerdict {
	if c.AvailableMB <= 0 || c.PerWorkerMB <= 0 || children <= 0 {
		return fpmVerdict{Level: "ok"} // 算不出来就不乱下结论
	}
	// 判定口径跟页面建议值保持一致：都按"能分给 PHP 的额度"，不是整机可用内存。
	// 留的那两成是给突发流量和系统缓存的，动了它系统自己就先卡死了。
	avail := c.budget()
	if avail <= 0 {
		return fpmVerdict{Level: "ok"}
	}
	per := c.PerWorkerMB
	// 常驻进程数：静态模式是全部，动态/按需模式只算启动时就分配的那些
	resident := children
	if pm == "dynamic" || pm == "ondemand" {
		resident = start
		if spare > resident {
			resident = spare
		}
		if pm == "ondemand" {
			resident = 1 // 按需模式平时几乎不留常驻
		}
	}
	if resident < 1 {
		resident = 1
	}
	needResident := int64(resident) * per
	needPeak := int64(children) * per

	how := "实测每个约 " + strconv.FormatInt(per, 10) + "M"
	if c.Estimated {
		how = "按配置估每个约 " + strconv.FormatInt(per, 10) + "M"
	}

	// 固定模式先单独说：它的毛病最好解释（全开全常驻），
	// 用通用文案会被说成"常驻太多"，用户看不出是"模式"选错了
	if pm == "static" && needPeak > avail {
		return fpmVerdict{Level: "block", Kind: "resident", Message: fmt.Sprintf(
			"「固定」模式是把 %d 个进程一次全开、一直占着，%s，一共要 %dM。这台机器能分给 PHP 的只有 %dM（已经给系统留了两成），会直接把内存吃光、系统杀进程。要么改成「按需增减」，要么把数量降到 %d。",
			children, how, needPeak, avail, c.SuggestMax)}
	}
	if needResident > avail {
		return fpmVerdict{Level: "block", Kind: "resident", Message: fmt.Sprintf(
			"这么设会把内存吃干：这台机器能分给 PHP 的只有 %dM（已经给系统留了两成），%s，光常驻的 %d 个就要 %dM。系统会开始杀进程，网站直接 502。建议「最多同时开」改成 %d 以内、「开始先开几个」改成 %d。",
			avail, how, resident, needResident, c.SuggestMax, c.SuggestSpare)}
	}
	if needResident > avail*85/100 {
		return fpmVerdict{Level: "warn", Kind: "resident", Message: fmt.Sprintf(
			"有点紧：能给 PHP 的额度是 %dM，%s，常驻 %d 个就要 %dM，占掉九成。建议「开始先开几个」降到 %d。",
			avail, how, resident, needResident, c.SuggestSpare)}
	}
	if needPeak > avail {
		return fpmVerdict{Level: "warn", Kind: "peak", Message: fmt.Sprintf(
			"上限填得比这台机器能撑的大：%d 个全开要 %dM，能给 PHP 的额度只有 %dM。平时没事，真忙起来开不到这么多，访客会排队等。建议上限设 %d。",
			children, needPeak, avail, c.SuggestMax)}
	}
	return fpmVerdict{Level: "ok"}
}

// fpmAlive 改完配置之后，PHP 还活着吗。
// reload 不像 restart，进程起不来时 systemctl 也可能报成功——
// 所以不能只看命令返回值，要真看进程还在不在、端口还在不在。
func fpmAlive(svc string) bool {
	out, code, err := runRoot("systemctl", []string{"is-active", svc}, 10*time.Second)
	if err != nil || code != 0 {
		return false
	}
	return strings.TrimSpace(out) == "active"
}

// fpmNums 进程池里所有跟"开几个"有关的数。
type fpmNums struct {
	PM       string
	Children int
	Start    int
	Spare    int
	MaxSpare int
}

// fpmNumbers 从进程池配置里读出来。
func fpmNumbers(raw string) fpmNums {
	return fpmNums{
		PM:       strings.ToLower(strings.TrimSpace(iniValue(raw, "pm"))),
		Children: atoiDefault(iniValue(raw, "pm.max_children"), 0),
		Start:    atoiDefault(iniValue(raw, "pm.start_servers"), 0),
		Spare:    atoiDefault(iniValue(raw, "pm.min_spare_servers"), 0),
		MaxSpare: atoiDefault(iniValue(raw, "pm.max_spare_servers"), 0),
	}
}

// checkFpmRelations 查这几个数之间讲不讲得通。
//
// 这几个数不是各自独立的：闲着的最少不能多于最多的，最多不能多于总上限，
// 一开头开的也不能多于总上限。填反了 php-fpm 直接起不来——而且它报的错
// 藏在 journalctl 里，用户只会看到"保存成功，然后网站 502"。
// 所以在这儿先拦，把话说在保存之前。
func checkFpmRelations(n fpmNums) string {
	if n.PM != "dynamic" {
		return "" // 固定模式不看这几个，按需模式不用它们
	}
	if n.Children > 0 && n.Start > n.Children {
		return fmt.Sprintf("「开始先开几个」填了 %d，比「最多同时开」的 %d 还大，这样 php-fpm 起不来。先开的不能多于上限。", n.Start, n.Children)
	}
	if n.Children > 0 && n.MaxSpare > n.Children {
		return fmt.Sprintf("「最多留几个闲着」填了 %d，比「最多同时开」的 %d 还大。闲着的最多也只能到上限。", n.MaxSpare, n.Children)
	}
	if n.MaxSpare > 0 && n.Spare > n.MaxSpare {
		return fmt.Sprintf("「至少留几个闲着」填了 %d，比「最多留几个闲着」的 %d 还大，讲不通。至少的数要小于最多的数。", n.Spare, n.MaxSpare)
	}
	return ""
}

// atoiDefault 转数字，转不动就给默认值。配置文件是人手写的，什么都可能有。
func atoiDefault(s string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return def
	}
	return n
}

// rollbackFiles 把改过的配置退回备份。备份是保存前一刻的 cp，
// 退回来说到底就是再 cp 一次，不做花活。
func rollbackFiles(paths []string) {
	for _, p := range paths {
		_, _, _ = runRoot("cp", []string{"-f", p + ".sanyi-bak", p}, 10*time.Second)
	}
}
