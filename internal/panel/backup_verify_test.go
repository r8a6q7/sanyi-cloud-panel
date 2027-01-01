// 备份落盘校验的测试。
//
// 这一层的价值只有一句话：**列表上说"能解开"的包，恢复时真的能解开；说"打不开"的，
// 确实是废包**。所以用例按"盘上真会遇到的那几种包"来造：
// 好包、传了一半的包、根本不是包的乱码、越界路径的坏包、文件已经不在了。
package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 好包：做完备份就该判"能解开"，而且不给人添无谓的提醒。
func TestVerifyBackupPackageOK(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyOK {
		t.Fatalf("好包该判能解开，实际 state=%d msg=%q", state, msg)
	}
	if msg != "" {
		t.Fatalf("能解开的包不该带失败原因：%q", msg)
	}
	if backupVerifyText(state) != "已验：能解开" {
		t.Fatalf("人话不对：%s", backupVerifyText(state))
	}
}

// 传了一半的包：这是最阴的一种——文件在、大小看着像，解到一半才知道废了。
func TestVerifyBackupPackageTruncated(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 40 {
		t.Fatalf("测试用的包太小，截不出有意义的样本：%d 字节", len(raw))
	}
	if err := os.WriteFile(p, raw[:len(raw)/2], 0o600); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyBad {
		t.Fatalf("截断的包必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if msg == "" {
		t.Fatal("判了打不开却不说原因，用户不知道下一步干什么")
	}
}

// 根本不是备份包：gzip 头都对不上。
func TestVerifyBackupPackageGarbage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "not-a-backup.tar.gz")
	if err := os.WriteFile(p, []byte("这不是备份包，是别的东西"), 0o600); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyBad {
		t.Fatalf("乱码文件必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if msg == "" {
		t.Fatal("判了打不开却不说原因")
	}
}

// 越界路径的坏包：体检判 bad，落盘校验也必须跟着判打不开——两处结论不能打架。
func TestVerifyBackupPackageEscapePath(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/site1/index.php", body: "x"},
		{name: "../../etc/passwd", body: "root:x:0:0"},
		{name: "manifest.json", body: `{"kind":"selective"}`},
	})
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyBad {
		t.Fatalf("越界路径的包必须判打不开，实际 state=%d msg=%q", state, msg)
	}
}

// 文件已经不在了（被手工删掉、被清理抢走）：不能当成"没问题"。
func TestVerifyBackupPackageMissingFile(t *testing.T) {
	dir := t.TempDir()
	state, msg := verifyBackupPackage(filepath.Join(dir, "不存在.tar.gz"))
	if state != backupVerifyBad {
		t.Fatalf("文件不在必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if msg == "" {
		t.Fatal("判了打不开却不说原因")
	}
}

// 三档人话都要有，界面和告警都靠它，别出现空字符串。
func TestBackupVerifyTextAllStates(t *testing.T) {
	for _, st := range []int{backupVerifyNone, backupVerifyOK, backupVerifyBad} {
		if backupVerifyText(st) == "" {
			t.Fatalf("状态 %d 没有人话说明", st)
		}
	}
	if backupVerifyText(backupVerifyNone) != "没验过" {
		t.Fatalf("未验状态说错了：%s", backupVerifyText(backupVerifyNone))
	}
	if backupVerifyText(backupVerifyBad) != "打不开" {
		t.Fatalf("坏包状态说错了：%s", backupVerifyText(backupVerifyBad))
	}
}

// 加密包只传了一半：得说"包不完整"，不能说"开头不是压缩格式"。
// 后者会让用户以为自己拿错了文件，跑去找文件，其实只是没传完。
func TestVerifyBackupPackageEncryptedTruncated(t *testing.T) {
	dir := newCryptTestDir(t)
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "files", "site1"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("站点文件内容", 2048)
	if err := os.WriteFile(filepath.Join(src, "files", "site1", "index.php"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "enc.tar.gz")
	if err := createTarGzOpt(pkg, []archiveEntry{{src: src, name: "site"}}, true); err != nil {
		t.Fatalf("加密打包失败：%v", err)
	}
	if !backupFileEncrypted(pkg) {
		t.Fatal("打出来的不是加密包，用例前提不成立")
	}
	raw, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkg, raw[:len(raw)/3], 0o600); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	state, msg := verifyBackupPackage(pkg)
	if state != backupVerifyBad {
		t.Fatalf("截断的加密包必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if strings.Contains(msg, "开头不是正常的压缩格式") {
		t.Fatalf("加密包断了却说成「不是压缩格式」，会让人以为拿错文件：%q", msg)
	}
	if !strings.Contains(msg, "断") && !strings.Contains(msg, "不完整") {
		t.Fatalf("没点出「包不完整」这个真实原因：%q", msg)
	}
}
