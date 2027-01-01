package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 alert_backup_test.go 的文件头注释 =====
// 「备份打不开」告警的测试。
//
// 这条告警的意义在于：备份坏了不会让网站立刻挂，没人会主动去看列表，
// 所以必须由面板主动说。测的就是——该报的报、报得准、不该报的别吵。

// ===== 原 alert_backup_test.go =====
func backupAlertEnv(t *testing.T, items []BackupItem) func() {
	t.Helper()
	oldDB, oldData := db, DataDir
	DataDir = t.TempDir()
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	db = &Store{Backups: items}
	return func() { db, DataDir = oldDB, oldData }
}

// 盘上真有一份坏包、而且它就是最新的那份：这是最要紧的状态（手里没有可用的新备份）。
func TestAlertBackupUnreadableNewest(t *testing.T) {
	done := backupAlertEnv(t, []BackupItem{
		{ID: 1, Filename: "old.tar.gz", VerifyState: backupVerifyOK},
		{ID: 2, Filename: "new-broken.tar.gz", VerifyState: backupVerifyBad, VerifyMsg: "包读到一半断了"},
	})
	defer done()
	// 两份文件都在盘上（文件不在的另一条用例单独测）
	for _, n := range []string{"old.tar.gz", "new-broken.tar.gz"} {
		if err := os.WriteFile(filepath.Join(backupsDir(), n), []byte("x"), 0o600); err != nil { // #nosec G306 -- 测试临时文件
			t.Fatal(err)
		}
	}

	got := alertBackupUnreadable()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条", len(got))
	}
	a := got[0]
	if a.Level != stError {
		t.Fatalf("最新那份坏掉该是最高级，实际 %s", a.Level)
	}
	if a.Key != "backup:unreadable" {
		t.Fatalf("key 不对：%q", a.Key)
	}
	if !strings.Contains(a.Detail, "new-broken.tar.gz") {
		t.Fatalf("没说清是哪份：%q", a.Detail)
	}
	if !strings.Contains(a.Detail, "包读到一半断了") {
		t.Fatalf("没带原因：%q", a.Detail)
	}
	if a.Page != "/backup" {
		t.Fatalf("点进去该到备份页：%q", a.Page)
	}
}

// 最新那份是好的、只是有旧包坏了：提醒但不拉最高级，免得天天红着把真故障淹了。
func TestAlertBackupUnreadableOldOnly(t *testing.T) {
	done := backupAlertEnv(t, []BackupItem{
		{ID: 1, Filename: "old-broken.tar.gz", VerifyState: backupVerifyBad, VerifyMsg: "不是压缩包"},
		{ID: 2, Filename: "new-ok.tar.gz", VerifyState: backupVerifyOK},
	})
	defer done()
	for _, n := range []string{"old-broken.tar.gz", "new-ok.tar.gz"} {
		if err := os.WriteFile(filepath.Join(backupsDir(), n), []byte("x"), 0o600); err != nil { // #nosec G306 -- 测试临时文件
			t.Fatal(err)
		}
	}

	got := alertBackupUnreadable()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条", len(got))
	}
	if got[0].Level != stWarn {
		t.Fatalf("只有旧包坏掉该是提醒级，实际 %s", got[0].Level)
	}
	if !strings.Contains(got[0].Title, "1 份") {
		t.Fatalf("标题数量不对：%q", got[0].Title)
	}
}

// 全都好好的：一个字都不要说。
func TestAlertBackupUnreadableNone(t *testing.T) {
	done := backupAlertEnv(t, []BackupItem{
		{ID: 1, Filename: "a.tar.gz", VerifyState: backupVerifyOK},
		{ID: 2, Filename: "b.tar.gz", VerifyState: backupVerifyNone},
	})
	defer done()
	if got := alertBackupUnreadable(); len(got) != 0 {
		t.Fatalf("没问题不该报警，实际 %d 条", len(got))
	}
}

// 记录说"打不开"，但文件早就不在了：那是"记录要清"，不是"备份坏了"，不该在这里报。
func TestAlertBackupUnreadableFileGone(t *testing.T) {
	done := backupAlertEnv(t, []BackupItem{
		{ID: 1, Filename: "gone.tar.gz", VerifyState: backupVerifyBad, VerifyMsg: "x"},
	})
	defer done()
	if got := alertBackupUnreadable(); len(got) != 0 {
		t.Fatalf("文件都不在了不该报这条，实际 %d 条", len(got))
	}
}

// ===== 原 alert_unrecorded_test.go =====
// 网站根目录下多出来的目录要报出来；台账里有的、点开头的都不算。
func TestAlertUnrecordedDirs(t *testing.T) {
	oldRoot, oldDB := NginxWebRoot, db
	defer func() { NginxWebRoot, db = oldRoot, oldDB }()

	root := t.TempDir()
	NginxWebRoot = root
	for _, n := range []string{"known", "stray1", "stray2", ".well-known"} {
		if err := os.MkdirAll(filepath.Join(root, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db = &Store{Sites: []Site{{Name: "known"}}}

	got := alertUnrecordedDirs()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条", len(got))
	}
	a := got[0]
	if a.Key != "site:unrecorded" {
		t.Fatalf("key 不对：%q", a.Key)
	}
	if !strings.Contains(a.Title, "2 个") {
		t.Fatalf("标题里的数量不对：%q", a.Title)
	}
	if !strings.Contains(a.Detail, "stray1") || !strings.Contains(a.Detail, "stray2") {
		t.Fatalf("没把多余目录列出来：%q", a.Detail)
	}
	if strings.Contains(a.Detail, "known") || strings.Contains(a.Detail, "well-known") {
		t.Fatalf("把不该列的也列了：%q", a.Detail)
	}
}

// 一个都不多的时候不报。
func TestAlertUnrecordedDirsClean(t *testing.T) {
	oldRoot, oldDB := NginxWebRoot, db
	defer func() { NginxWebRoot, db = oldRoot, oldDB }()

	root := t.TempDir()
	NginxWebRoot = root
	if err := os.MkdirAll(filepath.Join(root, "only"), 0o755); err != nil {
		t.Fatal(err)
	}
	db = &Store{Sites: []Site{{Name: "only"}}}
	if got := alertUnrecordedDirs(); len(got) != 0 {
		t.Fatalf("没有多余目录时不该报，实际 %+v", got)
	}
}

// 根目录本身不存在（演示模式、没装 nginx）时不能报，也不能崩。
func TestAlertUnrecordedDirsMissingRoot(t *testing.T) {
	oldRoot, oldDB := NginxWebRoot, db
	defer func() { NginxWebRoot, db = oldRoot, oldDB }()

	NginxWebRoot = filepath.Join(t.TempDir(), "nope")
	db = &Store{}
	if got := alertUnrecordedDirs(); len(got) != 0 {
		t.Fatalf("目录不存在时不该报，实际 %+v", got)
	}
}
