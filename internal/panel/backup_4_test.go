package panel

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 backup_ledger_test.go =====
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

// ===== 原 backup_export_test.go =====
func TestBackupExportZip(t *testing.T) {
	withTestDB(t, func() {
		old := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = old }()
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		// 两份能打的 + 一份"记录在、文件没了"
		write := func(name, body string) {
			if err := os.WriteFile(filepath.Join(backupsDir(), name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write("backup-20260101-010101.tar.gz", "第一份")
		write("backup-20260102-020202.tar.gz", "第二份")
		db.Backups = []BackupItem{
			{ID: 1, Filename: "backup-20260101-010101.tar.gz", Kind: "full"},
			{ID: 2, Filename: "backup-20260102-020202.tar.gz", Kind: "full"},
			{ID: 3, Filename: "backup-20260103-030303.tar.gz", Kind: "full"}, // 文件不在
		}
		db.Seq["backups"] = 3

		w := httptest.NewRecorder()
		apiBackupExport(w, testReq("GET", "/api/backups/export?ids=1,2,3", ""))
		if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
			t.Fatalf("Content-Type 不对：%q，内容：%s", ct, w.Body.String())
		}
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatalf("回的不是能打开的 zip：%v", err)
		}
		got := map[string]string{}
		for _, f := range zr.File {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			got[f.Name] = string(b)
		}
		if got["backup-20260101-010101.tar.gz"] != "第一份" || got["backup-20260102-020202.tar.gz"] != "第二份" {
			t.Fatalf("两份内容不对：%v", got)
		}
		// 文件不在的那份不能出现在 zip 里当空文件，得在一张纸上说明
		if _, ok := got["backup-20260103-030303.tar.gz"]; ok {
			t.Fatal("文件已经不在了，包里还留个空壳")
		}
		if !strings.Contains(got["缺失的备份.txt"], "backup-20260103-030303.tar.gz") {
			t.Fatalf("缺失说明没写对：%q", got["缺失的备份.txt"])
		}
	})
}

func TestBackupExportRejects(t *testing.T) {
	withTestDB(t, func() {
		old := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = old }()
		_ = os.MkdirAll(backupsDir(), 0o700)
		db.Backups = []BackupItem{{ID: 1, Filename: "backup-20260101-010101.tar.gz"}}

		cases := []struct{ name, url, want string }{
			{"没勾", "/api/backups/export", "先勾几份"},
			{"编号不是数", "/api/backups/export?ids=abc", "看不懂"},
			{"编号不存在", "/api/backups/export?ids=99", "没有编号 99"},
			{"记录在文件没了", "/api/backups/export?ids=1", "都不在本机了"},
		}
		for _, c := range cases {
			w := httptest.NewRecorder()
			apiBackupExport(w, testReq("GET", c.url, ""))
			if ct := w.Header().Get("Content-Type"); strings.Contains(ct, "zip") {
				t.Errorf("%s：不该回 zip", c.name)
				continue
			}
			if !strings.Contains(w.Body.String(), c.want) {
				t.Errorf("%s：提示不对，得到 %s", c.name, w.Body.String())
			}
		}
	})
}

// 同一个文件被两条记录指着（拉回后复用记录那种）只打一次，别在 zip 里出现两份同名。
func TestBackupExportSameFileOnce(t *testing.T) {
	withTestDB(t, func() {
		old := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = old }()
		_ = os.MkdirAll(backupsDir(), 0o700)
		_ = os.WriteFile(filepath.Join(backupsDir(), "backup-20260101-010101.tar.gz"), []byte("x"), 0o600)
		db.Backups = []BackupItem{
			{ID: 1, Filename: "backup-20260101-010101.tar.gz"},
			{ID: 2, Filename: "backup-20260101-010101.tar.gz"},
		}
		w := httptest.NewRecorder()
		apiBackupExport(w, testReq("GET", "/api/backups/export?ids=1,2", ""))
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatalf("不是 zip：%v", err)
		}
		n := 0
		for _, f := range zr.File {
			if f.Name == "backup-20260101-010101.tar.gz" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("同一个文件在包里出现了 %d 次", n)
		}
	})
}

// ===== 原 backup_import_test.go 的文件头注释 =====
// 导入预检测试。核心要求只有一条：会撞车的东西必须在动手之前拦住，
// 而不是导到一半才发现「这个域名本机已经有了」。

// ===== 原 backup_import_test.go =====
func hasBlock(issues []importIssue, sub string) bool {
	for _, it := range issues {
		if it.Level == "block" && containsStr(it.Text, sub) {
			return true
		}
	}
	return false
}

func hasWarn(issues []importIssue, sub string) bool {
	for _, it := range issues {
		if it.Level == "warn" && containsStr(it.Text, sub) {
			return true
		}
	}
	return false
}

func containsStr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestPrecheckImportBlocksDuplicateSiteName(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Name: "shop", Domain: "shop.example.com"}}
		xdir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(xdir, "files", "shop"), 0o755)

		man := &backupManifest{Kind: "selective", Sites: []manifestSite{{Name: "shop", Domain: "shop.example.com"}}}
		issues := precheckImport(man, xdir)
		if !hasBlock(issues, "已经有了") {
			t.Fatalf("重名站没拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportBlocksDomainClash(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Name: "old", Domain: "www.shop.example.com"}}
		xdir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(xdir, "files", "shop"), 0o755)

		// 域名只是大小写/www 不同，也算撞车——nginx 会把它当同一个
		man := &backupManifest{Kind: "selective", Sites: []manifestSite{{Name: "shop", Domain: "shop.example.com"}}}
		issues := precheckImport(man, xdir)
		if !hasBlock(issues, "域名") {
			t.Fatalf("域名冲突没拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportBlocksExistingDB(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{{Name: "shopdb"}}
		man := &backupManifest{Kind: "selective", Databases: []manifestDB{{Name: "shopdb"}}}
		issues := precheckImport(man, t.TempDir())
		if !hasBlock(issues, "数据库") {
			t.Fatalf("同名库没拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportMissingSiteFiles(t *testing.T) {
	withTestDB(t, func() {
		man := &backupManifest{Kind: "selective", Sites: []manifestSite{{Name: "empty"}}}
		issues := precheckImport(man, t.TempDir())
		if !hasBlock(issues, "没有") {
			t.Fatalf("包里没文件应当拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportCleanPackagePasses(t *testing.T) {
	withTestDB(t, func() {
		xdir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(xdir, "files", "shop"), 0o755)
		_ = os.MkdirAll(filepath.Join(xdir, "sql"), 0o755)
		_ = os.WriteFile(filepath.Join(xdir, "sql", "shopdb.sql"), []byte("select 1"), 0o600)

		man := &backupManifest{Kind: "selective",
			Sites:     []manifestSite{{Name: "shop", Domain: "shop.example.com"}},
			Databases: []manifestDB{{Name: "shopdb", Account: "shopdb", Password: "x", SiteName: "shop"}},
			Crons:     []manifestCron{{Name: "备份", Timing: "0 3 * * *", Command: "/bin/true", Status: 1}},
		}
		for _, it := range precheckImport(man, xdir) {
			if it.Level == "block" {
				t.Fatalf("干净的包不该被拦：%s", it.Text)
			}
		}
	})
}

func TestPrecheckImportBadCronTimingWarns(t *testing.T) {
	withTestDB(t, func() {
		man := &backupManifest{Kind: "selective",
			Crons: []manifestCron{{Name: "坏任务", Timing: "每天三点", Command: "/bin/true"}}}
		issues := precheckImport(man, t.TempDir())
		if !hasWarn(issues, "时间格式") {
			t.Fatalf("坏的时间表达式应当只是警告并跳过：%+v", issues)
		}
	})
}

// ===== 原 backup_orphan_test.go =====
// 删备份记录时文件删不掉，不能把记录抹掉还说「备份已删」——
// 那样列表上看不见了，盘上还占着，用户永远不知道空间去哪了。

func withBackupsDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	oldData, oldDB := DataDir, db
	DataDir = root
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "t"}}
	t.Cleanup(func() { DataDir, db = oldData, oldDB })
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func adminReq(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	return r.WithContext(context.WithValue(r.Context(), sessKey, &Session{UID: 1, Username: "admin", Role: RoleAdmin, Token: "t"}))
}

func TestDeleteBackupKeepsRecordWhenFileStuck(t *testing.T) {
	withBackupsDir(t)

	// 拿一个删不掉的当目标：Filename 指到一个非空目录，os.Remove 会报 ENOTEMPTY
	sub := filepath.Join(backupsDir(), "stuck")
	if err := os.MkdirAll(filepath.Join(sub, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	db.Backups = []BackupItem{{ID: 1, Filename: "stuck", Kind: "full"}}

	r := adminReq("DELETE", "/api/backups/1")
	r.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiBackupDelete(w, r)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)

	if resp.Code == 0 {
		t.Fatalf("文件没删掉却报了成功：%s", w.Body.String())
	}
	if len(db.Backups) != 1 {
		t.Fatal("文件还在盘上，记录却被抹了，用户再也看不到它占着空间")
	}
	if _, err := os.Stat(sub); err != nil {
		t.Fatal("文件被删掉了，可记录还留着，前后不一致")
	}
}

func TestOrphanBackupsFound(t *testing.T) {
	withBackupsDir(t)

	if err := os.WriteFile(filepath.Join(backupsDir(), "known.tar.gz"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupsDir(), "orphan.tar.gz"), []byte("bb"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 其它文件不算孤儿
	if err := os.WriteFile(filepath.Join(backupsDir(), "store-backup.json"), []byte("c"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.Backups = []BackupItem{{ID: 1, Filename: "known.tar.gz"}}

	got := orphanBackups()
	if len(got) != 1 {
		t.Fatalf("孤儿包数不对，应是 1 个，实际 %d 个：%v", len(got), got)
	}
	if got[0]["filename"] != "orphan.tar.gz" {
		t.Fatalf("认错了孤儿：%v", got[0])
	}
}

func TestBackupCleanupRemovesOnlyOrphans(t *testing.T) {
	withBackupsDir(t)

	keep := filepath.Join(backupsDir(), "known.tar.gz")
	orph := filepath.Join(backupsDir(), "orphan.tar.gz")
	for _, p := range []string{keep, orph} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db.Backups = []BackupItem{{ID: 1, Filename: "known.tar.gz"}}

	w := httptest.NewRecorder()
	apiBackupCleanup(w, adminReq("POST", "/api/backups/cleanup"))

	var resp struct {
		Code int `json:"code"`
		Data struct {
			Removed int `json:"removed"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Code != 0 {
		t.Fatalf("清理失败：%s", w.Body.String())
	}
	if resp.Data.Removed != 1 {
		t.Fatalf("应清掉 1 个，实际 %d：%s", resp.Data.Removed, w.Body.String())
	}
	if _, err := os.Stat(orph); !os.IsNotExist(err) {
		t.Fatal("孤儿包还在")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("把有记录的备份包也删了，这是数据丢失")
	}
}

// ===== 原 backup_app_restore_test.go =====
// 备份包是外部文件（别人给的、可能被改过）。清单里的相对段、工作目录、
// 程序文件位置都不能照单全信，否则恢复时会在网站目录外面建目录、写文件。
func TestSafeSubJoinRejectsEscape(t *testing.T) {
	base := t.TempDir()
	for _, bad := range []string{"", "   ", "..", "../x", "../../etc", "/etc", "/", "a/../../b"} {
		if _, ok := safeSubJoin(base, bad); ok {
			t.Fatalf("%q 本该被拒，却当成了包里的合法位置", bad)
		}
	}
	for _, good := range []string{"shop", "shop/public", "a.b/c"} {
		p, ok := safeSubJoin(base, good)
		if !ok {
			t.Fatalf("%q 是正常相对段，却被拒了", good)
		}
		if !withinDir(p, base) {
			t.Fatalf("%q 拼出来跑到 base 外面了：%q", good, p)
		}
	}
}

func TestAppRestoreDirNeverEscapesSiteRoot(t *testing.T) {
	old := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = old }()

	cases := []struct {
		name string
		m    manifestApp
	}{
		{"正常的相对段", manifestApp{Name: "shop", WebSub: "shop/public"}},
		{"相对段往上跑", manifestApp{Name: "shop", WebSub: "../../etc/cron.d"}},
		{"相对段是绝对路径", manifestApp{Name: "shop", WebSub: "/etc"}},
		{"名字里带上级目录", manifestApp{Name: "../../evil", WorkDir: ""}},
		{"工作目录指到 /etc", manifestApp{Name: "shop", WorkDir: "/etc"}},
		{"工作目录指到 /etc 的子目录", manifestApp{Name: "shop", WorkDir: "/etc/cron.d"}},
		{"什么都没有", manifestApp{Name: "../.."}},
	}
	for _, c := range cases {
		got := appRestoreDir(c.m)
		if !withinDir(got, NginxWebRoot) {
			t.Fatalf("%s：恢复目录跑到网站目录外面去了：%q", c.name, got)
		}
		if strings.Contains(got, "..") {
			t.Fatalf("%s：恢复目录里还带着 ..：%q", c.name, got)
		}
	}
	// 白名单根下面的工作目录仍然照用（换机器时程序还得在原来的位置跑）
	if got := appRestoreDir(manifestApp{Name: "shop", WorkDir: "/opt/order"}); got != "/opt/order" {
		t.Fatalf("白名单根下的工作目录该照用，却变成了 %q", got)
	}
}
