package panel

import (
	"os"
	"strings"
)

// 备份做完就地验一遍。
//
// 为什么非要这一步：备份最坑人的失败不是"没做出来"——没做出来会当场报错，看得见。
// 最坑的是做出来了、盘上躺着一个大小正常的文件、列表上写着"备份成功"，
// 等真出事那天点恢复才发现它打不开（传了一半、写到一半断电、包被压坏了）。
// 那时候往往只有这一份能用，没有第二次机会。
//
// 校验走的是跟「试恢复」一模一样的那条路：顺着读整包、解出清单、数清里面有什么。
// 所以「做完时报通过」和「点试恢复看到能恢复」永远是同一个结论，不会两套标准。
//
// 代价是备份任务多读一遍自己的产物（几十 MB 通常几百毫秒，GC 级别的包也就几秒），
// 备份本来就在后台跑，值这个时间。
const (
	backupVerifyNone = 0 // 没验过：老版本做的包，或者刻意跳过
	backupVerifyOK   = 1 // 顺着读完了，能解开
	backupVerifyBad  = 2 // 打不开，别指望它
)

// verifyBackupPackage 校验一份刚落盘的备份包，返回状态和一句人话。
// 只读，不改包本身。
func verifyBackupPackage(path string) (int, string) {
	if _, err := os.Lstat(path); err != nil {
		// 刚写完就找不到，说明写的时候出事了（磁盘满、被清理抢走）
		return backupVerifyBad, "备份文件没落到盘上：" + err.Error()
	}
	res, err := analyzeBackupPackage(path)
	if err != nil {
		return backupVerifyBad, "这份包打不开：" + err.Error()
	}
	if res == nil {
		return backupVerifyBad, "这份包读不出内容"
	}
	// bad = 包里缺关键东西（比如没有清单、解压出错），这种恢复时会当场失败
	if res.Verdict == "bad" {
		msg := strings.TrimSpace(res.Text)
		if msg == "" {
			msg = "这份包能解开，但里面缺了恢复要用的东西"
		}
		return backupVerifyBad, msg
	}
	// ok 和 warn 都算"能解开"：warn 只是提醒（比如包里没台账、是明文包），
	// 恢复照样能走。这种提醒不升级成故障，免得天天报红把真故障淹了。
	return backupVerifyOK, ""
}

// backupVerifyText 把状态翻成人话，给界面和告警用。
func backupVerifyText(state int) string {
	switch state {
	case backupVerifyOK:
		return "已验：能解开"
	case backupVerifyBad:
		return "打不开"
	default:
		return "没验过"
	}
}
