package panel

// 系统日志（journald）的总量上限。
//
// 为什么要有这一条：面板把常驻程序的日志交给 systemd 收进 journald，而 journald
// 默认 **不限总大小**——日志一直涨，涨到把盘吃满为止。盘的剩余量降到 0 的时候不是
// 只有日志写不进去，整台机器（数据库、网站、面板自己）都开始出怪事，而且报错的方向
// 完全指不到"日志"身上。程序崩了按 Restart 规则反复拉起、每次都刷一屏日志，
// 一个晚上就能刷出几个 G，这是真会发生的。
//
// 做法上刻意保守：
//   - 不碰 /etc/systemd/journald.conf（系统文件，别的程序、别人都可能依赖它），
//     而是放一个 drop-in：/etc/systemd/journald.conf.d/50-sanyi-panel.conf。
//     drop-in 优先级高于主文件，删掉这个文件就回到系统原样，可回滚。
//   - 主文件或 drop-in 里已经写了 SystemMaxUse 的机器一律不动：人家定过的值
//     比我们拍的默认更懂他自己的盘。
//   - 只在真的新写入了才重启 journald（重读配置的唯一可靠办法）。
//     重启 journald 不影响正在跑的服务，只是日志采集断一瞬间。

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 变量而不是常量：测试要指到临时目录，不能写到真机的 /etc。
var (
	journaldMainConf = "/etc/systemd/journald.conf"
	journalCapDropin = "/etc/systemd/journald.conf.d/50-sanyi-panel.conf"
)

// journalCapDefault 200M：够存几十万行日志，够查一个崩溃现场；
// 对 20G 的小盘也只占 1%，不会因为"限制日志"反过来把盘占住。
const journalCapDefault = "200M"

// systemMaxUseIn 从一份 journald 配置文本里取 SystemMaxUse 的值。
// 注释掉的行不算——注释就是"没设"。
func systemMaxUseIn(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if !strings.HasPrefix(line, "SystemMaxUse=") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(line, "SystemMaxUse="))
		if v != "" {
			return v
		}
	}
	return ""
}

// journaldConfiguredCap 这台机器上现在的日志上限是多少，空 = 没设（不限）。
//
// 真机上验出来的坑（2026-12-29）：第一版只读了主文件和**我们自己那份** drop-in，
// 结果测试机上本来就有一份 limit.conf 写着 SystemMaxUse=200M，面板重启后照样
// 又写了一份自己的——「人家设过的不动」这句承诺当场破了。drop-in 目录里任何一份
// .conf 设了 SystemMaxUse，都得认（宝塔、云厂商镜像、运维手写的都可能放在那儿）。
//
// 取值按 systemd 的真实生效顺序：主文件先，drop-in 按文件名排序依次覆盖。
// 报告给页面的是最终生效的那个值，不是随便第一个找到的。
func journaldConfiguredCap() string {
	cap := ""
	if raw, err := os.ReadFile(journaldMainConf); err == nil {
		cap = systemMaxUseIn(string(raw))
	}
	dir := filepath.Dir(journalCapDropin)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return cap
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
			continue
		}
		files = append(files, e.Name())
	}
	sort.Strings(files)
	for _, n := range files {
		raw, err := os.ReadFile(filepath.Join(dir, n)) // #nosec G304 -- 文件名取自 os.ReadDir 的真实目录项
		if err != nil {
			continue
		}
		if v := systemMaxUseIn(string(raw)); v != "" {
			cap = v
		}
	}
	return cap
}

// ensureJournalCap 没有上限就加一个，返回（上限值，这次是不是新写的）。
// 失败一律静默返回空：这条是"锦上添花"的保护，不能因为它挡住面板启动。
func ensureJournalCap() (string, bool) {
	if v := journaldConfiguredCap(); v != "" {
		return v, false
	}
	if DemoMode {
		// 演示模式不动系统：它跑在别人的机器上，写 /etc 是越界
		return "", false
	}
	if err := os.MkdirAll(filepath.Dir(journalCapDropin), 0o755); err != nil {
		return "", false
	}
	body := "# 三亿控云面板写入：给系统日志加总大小上限，防止日志把盘吃满。\n" +
		"# 想改大小直接改下面这行；整份删掉就回到系统默认（不限）。\n" +
		"[Journal]\nSystemMaxUse=" + journalCapDefault + "\n"
	if err := os.WriteFile(journalCapDropin, []byte(body), 0o644); err != nil {
		return "", false
	}
	// 配置写了不等于生效，得让 journald 重读一遍。restart 是唯一可靠办法：
	// journald 没有 reload 子命令，SIGHUP 也不保证重读这两项。
	_, _, _ = runRoot("systemctl", []string{"restart", "systemd-journald"}, 20*time.Second)
	return journalCapDefault, true
}

// journalUsageText 说清"现在日志占了多大、上限是多少"，给人看的一句话。
// 查不出来就返回空，页面不显示这一行，不编数字。
func journalUsageText() string {
	cap := journaldConfiguredCap()
	if cap == "" {
		return ""
	}
	var size int64 = -1
	for _, d := range []string{"/var/log/journal", "/run/log/journal"} {
		if s := dirSize(d); s > 0 {
			size = s
			break
		}
	}
	if size < 0 {
		return "系统日志上限 " + cap
	}
	return "系统日志现在占 " + humanSize(size) + "，上限 " + cap
}
