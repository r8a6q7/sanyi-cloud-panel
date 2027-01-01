// 计划任务的真实落地：把任务写入 /etc/cron.d/sanyi-cron-<id>，由系统 cron 定时执行。
// 演示模式（非 root / 无法写站点根目录）下只记录，不写系统 crontab。
package panel

import (
	"os"
	"path/filepath"
	"strings"
)

// cronTimingValid 校验 5 段 cron 表达式（分 时 日 月 周），只放行常见安全字符，
// 防止用空格/换行拼出额外的 crontab 行。
func cronTimingValid(t string) bool {
	fields := strings.Fields(t)
	if len(fields) != 5 {
		return false
	}
	for _, f := range fields {
		if f == "" || len(f) > 40 {
			return false
		}
		for _, c := range f {
			if (c >= '0' && c <= '9') || c == '*' || c == '/' || c == ',' || c == '-' || c == '?' {
				continue
			}
			// 允许英文缩写（如 mon、jan）
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				continue
			}
			return false
		}
	}
	return true
}

// cronCommandValid 拒绝换行：命令里出现换行就能往 crontab 里注入任意行（含 root 任务）。
func cronCommandValid(cmd string) bool {
	if strings.TrimSpace(cmd) == "" || len(cmd) > 1000 {
		return false
	}
	return !strings.ContainsAny(cmd, "\r\n")
}

// cronDir 抽成变量：测试要能在临时目录里造"删不掉"的情况。
// 生产上就是系统那个 /etc/cron.d。
var cronDir = "/etc/cron.d"

func cronFilePath(id int) string {
	return filepath.Join(cronDir, "sanyi-cron-"+itoa(id))
}

// applyCron 写入系统 crontab 片段。命令用单引号包裹并转义，避免 shell 解析歧义。
// escapedSingle 把一个字符串包成 bash 里安全的单引号字面量。
// 返回的片段本身就是「引号+内容+引号」，可以直接拼进 bash -c '...' 的外层单引号里：
// 内部的单引号会写成 '\”，不会提前把外层引号闭合。
func escapedSingle(s string) string {
	return `'\''` + strings.ReplaceAll(s, "'", `'\''`) + `'\''`
}

// cronLastFile / cronLastRun：系统 cron 在面板进程外面跑，跑完没法回写台账。
// 于是每条任务的命令行末尾顺手把时间写进一个小文件，列表接口再读回来。
// 不这么做的话，页面上的「上次执行」只有手动点过才有，正经到点跑的那些永远空白，
// 用户会以为定时任务根本没跑（其实跑了）。
func cronLastFile(id int) string {
	return filepath.Join(DataDir, "cron", "last-"+itoa(id))
}

func cronLastRun(id int) string {
	b, err := os.ReadFile(cronLastFile(id))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func applyCron(j CronJob) error {
	if DemoMode {
		return nil // 演示模式：仅记录
	}
	escaped := strings.ReplaceAll(j.Command, "'", `'\''`)
	lastFile := cronLastFile(j.ID)
	_ = os.MkdirAll(filepath.Dir(lastFile), 0o755)
	// crontab 里 % 会被当成换行，必须写成 \%，所以这里刻意留反斜杠。
	stamp := `; date +\%F\ \%T > ` + escapedSingle(lastFile)
	content := "# 由三亿控云生成，请勿手动修改\n" +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n" +
		j.Timing + " root bash -c '" + escaped + stamp + "'\n"
	return os.WriteFile(cronFilePath(j.ID), []byte(content), 0o644)
}

// removeCron 把系统里的定时文件删掉。
// 必须把错误交出去：删不掉却当成功，台账里没这条、系统里每分钟还在跑，
// 这就是删不掉的幽灵任务——要是当初写的是删文件、清库，后果很直接。
// resyncCronFiles 启动时把所有任务的 crontab 片段重写一遍。
// 只为给老任务补上"执行时间记录"；文件头已经写明"请勿手动修改"，重写不会吃掉用户的东西。
func resyncCronFiles() int {
	if DemoMode {
		return 0
	}
	storeMu.RLock()
	jobs := make([]CronJob, len(db.Crons))
	copy(jobs, db.Crons)
	storeMu.RUnlock()
	n := 0
	for _, j := range jobs {
		if err := applyCron(j); err == nil {
			n++
		}
	}
	return n
}

func removeCron(id int) error {
	_ = os.Remove(cronLastFile(id))
	if DemoMode {
		return nil
	}
	err := os.Remove(cronFilePath(id))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil // 本来就不存在，等同于已经删干净
}
