package panel

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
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

// verifyPreRestoreSnapshot 校验「恢复前自动留的那份快照」。
//
// 快照不是标准备份包：里面只有 store/store.json 和 nginx/，没有 manifest.json，
// 所以套不上 verifyBackupPackage。这里要确认的事情只有两件——包能解开、
// 台账那份 JSON 在里面且解析得出来。缺了台账，这个包恢复回去什么都不会回来。
//
// 它是「倒错了救命」用的最后一份，验不过就不该让恢复继续往前冲（调用方按 bad 拦）。
func verifyPreRestoreSnapshot(path string) (int, string) {
	// 走和恢复同一条读取入口：面板开了「备份加密」时快照也是密文包，
	// 直接用 gzip 去解会报 invalid header，那就成了"能恢复的包被判成坏的"。
	rc, err := openBackupPlain(path)
	if err != nil {
		return backupVerifyBad, "快照打不开：" + err.Error()
	}
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		return backupVerifyBad, "快照不是 gzip 格式，打不开：" + err.Error()
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return backupVerifyBad, "快照读不完整（可能写到一半断了）：" + err.Error()
		}
		if hdr.Name != "store/store.json" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size <= 0 {
			return backupVerifyBad, "快照里的台账是空文件"
		}
		if hdr.Size > 64<<20 {
			return backupVerifyBad, "快照里的台账大得不像话，不敢认"
		}
		buf := make([]byte, hdr.Size)
		if _, err := io.ReadFull(tr, buf); err != nil {
			return backupVerifyBad, "快照里的台账读不全：" + err.Error()
		}
		var st Store
		if err := json.Unmarshal(buf, &st); err != nil {
			return backupVerifyBad, "快照里的台账解析不出来：" + err.Error()
		}
		return backupVerifyOK, ""
	}
	return backupVerifyBad, "快照里没有台账，恢复回去站点和账号都不会回来"
}

// verifySQLDump 校验导出的 .sql。
//
// 它不是打包文件，解不开，只能看两头：文件得非空，末尾得有 mariadb-dump
// 写完时留下的 "Dump completed" 标记。导出中途断掉（磁盘满、进程被杀）
// 最典型的样子就是「有内容但没写完」，这种文件 source 进去会导到一半报错、
// 留下半个库——比没有备份更坑，因为看着像有。
func verifySQLDump(path string) (int, string) {
	fi, err := os.Stat(path)
	if err != nil {
		return backupVerifyBad, "导出的文件不在了：" + err.Error()
	}
	if fi.Size() == 0 {
		return backupVerifyBad, "导出的是空文件"
	}
	f, err := os.Open(path)
	if err != nil {
		return backupVerifyBad, "导出的文件打不开：" + err.Error()
	}
	defer f.Close()
	const tailN = 8192
	start := fi.Size() - tailN
	if start < 0 {
		start = 0
	}
	tail := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(tail, start); err != nil && err != io.EOF {
		return backupVerifyBad, "读不到文件末尾：" + err.Error()
	}
	s := string(tail)
	if strings.Contains(s, "Dump completed") {
		return backupVerifyOK, ""
	}
	// 有些版本或参数不带那句注释：退一步看末尾是不是落在一条完整语句上。
	if strings.HasSuffix(strings.TrimSpace(s), ";") {
		return backupVerifyOK, ""
	}
	return backupVerifyBad, "文件末尾没有写完的标记，多半是导出中途断了"
}
