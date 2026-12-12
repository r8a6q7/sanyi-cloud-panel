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

func cronFilePath(id int) string {
	return filepath.Join("/etc/cron.d", "sanyi-cron-"+itoa(id))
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

func removeCron(id int) {
	if DemoMode {
		return
	}
	_ = os.Remove(cronFilePath(id))
}
