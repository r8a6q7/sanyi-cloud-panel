package panel

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 台账里的备份文件名是能被整站恢复整份换掉的（包是外部给的），
// 所以拼路径这一步必须自己复核：只认纯文件名，且必须落在备份目录里。
func TestBackupArchivePathRejectsEscape(t *testing.T) {
	dir := t.TempDir()
	oldData := DataDir
	DataDir = dir
	t.Cleanup(func() { DataDir = oldData })
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	bad := []string{
		"../../etc/cron.d/x",
		"../store.json",
		"/etc/passwd",
		"a/b.tar.gz",
		"a\\b.tar.gz",
		"..",
		"",
		"  ",
	}
	for _, n := range bad {
		if p, ok := backupArchivePath(n); ok {
			t.Errorf("这个名字该被拒：%q，实际给了 %q", n, p)
		}
	}

	good := "backup-20270101-120000.tar.gz"
	p, ok := backupArchivePath(good)
	if !ok {
		t.Fatalf("正常名字不该被拒：%q", good)
	}
	if !withinDir(p, filepath.Clean(backupsDir())) {
		t.Fatalf("拼出来的路径跑出备份目录了：%q", p)
	}
}

// 整站恢复把台账换回来之后，名字不合法的那几类必须当场处理掉。
func TestSanitizeRestoredLedger(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		oldData := DataDir
		DataDir = dir
		t.Cleanup(func() { DataDir = oldData })
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}

		db.Backups = []BackupItem{
			{ID: 1, Filename: "backup-20270101-120000.tar.gz"},
			{ID: 2, Filename: "../../etc/passwd"},
			{ID: 3, Filename: "x/../../y.tar.gz"},
		}
		db.Dbs = []Database{
			{ID: 1, Name: "shop_db"},
			{ID: 2, Name: "../../etc/cron.d/x"},
		}
		db.DBBackupPlans = []DBBackupPlan{
			{ID: 1, DBName: "shop_db", Enabled: 1},
			{ID: 2, DBName: "../../etc/cron.d/x", Enabled: 1},
			{ID: 3, DBName: "gone_db", Enabled: 1},
		}

		b1, b2, b3 := sanitizeRestoredLedger()
		if b1 != 2 {
			t.Fatalf("该丢 2 条名字不对的备份记录，实际 %d", b1)
		}
		if b2 != 1 {
			t.Fatalf("该丢 1 个库名不对的库，实际 %d", b2)
		}
		if b3 != 2 {
			t.Fatalf("该停 2 条计划（库名不对 + 库不在），实际 %d", b3)
		}
		if len(db.Backups) != 1 || db.Backups[0].ID != 1 {
			t.Fatalf("留下的备份记录不对：%+v", db.Backups)
		}
		if len(db.Dbs) != 1 || db.Dbs[0].Name != "shop_db" {
			t.Fatalf("留下的库不对：%+v", db.Dbs)
		}
		if db.DBBackupPlans[0].Enabled != 1 {
			t.Fatalf("正常那条计划不该被停")
		}
		for _, i := range []int{1, 2} {
			if db.DBBackupPlans[i].Enabled != 0 || db.DBBackupPlans[i].LastErr == "" {
				t.Fatalf("第 %d 条计划该停用并写原因：%+v", i, db.DBBackupPlans[i])
			}
		}
	})
}

// 「试恢复」碰到台账里写着越界文件名的那一条，必须直接拒，不能去读外面的文件。
func TestAPIBackupCheckRejectsEscapedFilename(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		oldData, oldWeb := DataDir, NginxWebRoot
		DataDir, NginxWebRoot = dir, filepath.Join(dir, "www")
		t.Cleanup(func() { DataDir, NginxWebRoot = oldData, oldWeb })
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		db.Backups = []BackupItem{{ID: 9, Filename: "../../etc/passwd", Kind: "full"}}

		r := reqAs(t, admin)
		r.SetPathValue("id", "9")
		w := httptest.NewRecorder()
		apiBackupCheck(w, r)
		body := w.Body.String()
		if strings.Contains(body, "root:") {
			t.Fatalf("把系统文件读出来了：%s", body)
		}
		if !strings.Contains(body, "不对劲") {
			t.Fatalf("该明确说不收这个名字：%s", body)
		}
	})
}

// 定时备份：库名不合法就不跑，别拿它去拼目录。
func TestRunDBBackupRefusesBadDbName(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "../../etc/cron.d/x"}}
	db.DBBackupPlans = []DBBackupPlan{{ID: 6, DBName: "../../etc/cron.d/x", Timing: "0 3 * * *", Keep: 3, Enabled: 1}}
	fakeDumpOK(t, 100) // 真跑了就会写文件；这条测试要求它根本没跑

	runDBBackup(6)

	// 账上会记一次"跑了但失败"（runs=1/fails=1 是 finishDBBackupPlan 的记账方式），
	// 关键是：计划被停用、原因写清、且一个文件都没往盘上写。
	p := db.DBBackupPlans[0]
	if p.Enabled != 0 {
		t.Fatalf("库名不合法该停用，实际 enabled=%d", p.Enabled)
	}
	if p.Fails != 1 || !strings.Contains(p.LastErr, "库名") {
		t.Fatalf("该记一次失败并写清原因：%+v", p)
	}
	if p.LastFile != "" || p.LastSize != 0 {
		t.Fatalf("不该落下任何文件：%+v", p)
	}
}
