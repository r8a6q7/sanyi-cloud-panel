// 计划任务的真实落地：把任务写入 /etc/cron.d/sanyi-cron-<id>，由系统 cron 定时执行。
// 演示模式（非 root / 无法写站点根目录）下只记录，不写系统 crontab。
package main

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
func applyCron(j CronJob) error {
	if DemoMode {
		return nil // 演示模式：仅记录
	}
	escaped := strings.ReplaceAll(j.Command, "'", `'\''`)
	content := "# 由三亿控云生成，请勿手动修改\n" +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n" +
		j.Timing + " root bash -c '" + escaped + "'\n"
	return os.WriteFile(cronFilePath(j.ID), []byte(content), 0o644)
}

// removeCron 把系统里的定时文件删掉。
// 必须把错误交出去：删不掉却当成功，台账里没这条、系统里每分钟还在跑，
// 这就是删不掉的幽灵任务——要是当初写的是删文件、清库，后果很直接。
func removeCron(id int) error {
	if DemoMode {
		return nil
	}
	err := os.Remove(cronFilePath(id))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil // 本来就不存在，等同于已经删干净
}
