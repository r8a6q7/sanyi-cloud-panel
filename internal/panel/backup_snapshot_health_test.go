// 恢复前快照 + 加密体检的测试。
//
// 这两件事都是"出事时才用到"的功能，所以测试要盯着最要命的几个点：
// 快照必须真打成、真登记、打不成必须拦住恢复；体检必须在钥匙不对、
// 权限太宽、开关关掉这几种情况下都说得出人话，而不是一句"异常"。
package panel

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// snapshotTestDir 造干净数据目录，顺手把 DBPath 指到里面。
func snapshotTestDir(t *testing.T) string {
	t.Helper()
	dir := newCryptTestDir(t)
	oldDB := DBPath
	DBPath = filepath.Join(dir, "store.json")
	t.Cleanup(func() { DBPath = oldDB })
	if err := os.WriteFile(DBPath, []byte(`{"settings":{"backup_encrypt":"1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "nginx"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nginx", "site.conf"), []byte("server{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// 快照：打成包、进列表、是加密的、解开能看见台账。
func TestPreRestoreSnapshotCreated(t *testing.T) {
	dir := snapshotTestDir(t)
	item, err := makePreRestoreSnapshot("admin")
	if err != nil {
		t.Fatalf("快照没打成：%v", err)
	}
	if item.Kind != preRestoreKind {
		t.Fatalf("快照的 kind 该是 %q，实际 %q", preRestoreKind, item.Kind)
	}
	p := filepath.Join(dir, "backups", item.Filename)
	if !strings.HasPrefix(item.Filename, preRestorePrefix()) {
		t.Fatalf("文件名该带前缀 %q，实际 %q", preRestorePrefix(), item.Filename)
	}
	if !backupFileEncrypted(p) {
		t.Fatal("开着加密时，快照也该是加密的")
	}
	rc, err := openBackupPlain(p)
	if err != nil {
		t.Fatalf("快照打不开：%v", err)
	}
	defer rc.Close()
	gz, gerr := gzip.NewReader(rc)
	if gerr != nil {
		t.Fatalf("快照里的包不是 gzip：%v", gerr)
	}
	defer gz.Close()
	b, _ := io.ReadAll(gz)
	if !bytes.Contains(b, []byte("server{}")) {
		t.Fatal("快照里没有站点配置")
	}
	// 列表里能看见它，用户能下载、能拿它恢复
	found := false
	for _, it := range db.Backups {
		if it.ID == item.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("快照没登记进备份列表，用户在页面上看不到、也用不上")
	}
}

// 台账读不到时必须报错——调用方据此拦住恢复。
func TestPreRestoreSnapshotBlocksWhenNoStore(t *testing.T) {
	dir := snapshotTestDir(t)
	_ = os.Remove(DBPath)
	if _, err := makePreRestoreSnapshot("admin"); err == nil {
		t.Fatal("台账都没有还打快照，应该报错，好让恢复停下来")
	}
	// 也不许留半截文件
	if ents, _ := os.ReadDir(filepath.Join(dir, "backups")); len(ents) != 0 {
		t.Fatalf("失败以后还留了垃圾：%v", ents)
	}
}

// 只留最近 3 份，更老的连文件带记录一起清，且不碰普通备份。
func TestPreRestoreSnapshotPruned(t *testing.T) {
	dir := snapshotTestDir(t)
	// 先放一份"普通备份"当参照物，它一份都不能少
	ordinary := BackupItem{ID: db.next("backups"), Filename: "backup-normal.tar.gz", Kind: "full", CreatedAt: "2026-01-01 00:00:00"}
	if err := os.WriteFile(filepath.Join(dir, "backups", ordinary.Filename), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.Backups = append(db.Backups, ordinary)

	for i := 0; i < 5; i++ {
		if _, err := makePreRestoreSnapshot("admin"); err != nil {
			t.Fatalf("第 %d 份快照没打成：%v", i+1, err)
		}
	}
	var snaps []BackupItem
	for _, it := range db.Backups {
		if it.Kind == preRestoreKind {
			snaps = append(snaps, it)
		}
	}
	if len(snaps) != preRestoreKeep {
		t.Fatalf("快照该只留 %d 份，实际 %d 份", preRestoreKeep, len(snaps))
	}
	// 留下的三份文件都在
	for _, it := range snaps {
		if _, err := os.Stat(filepath.Join(dir, "backups", it.Filename)); err != nil {
			t.Fatalf("留下的快照文件不见了：%v", err)
		}
	}
	// 普通备份原样
	kept := false
	for _, it := range db.Backups {
		if it.ID == ordinary.ID {
			kept = true
		}
	}
	if !kept {
		t.Fatal("清快照把普通备份也删了")
	}
	if _, err := os.Stat(filepath.Join(dir, "backups", ordinary.Filename)); err != nil {
		t.Fatal("普通备份的文件被删了")
	}
	// 盘上不该还躺着更老的快照文件
	ents, _ := os.ReadDir(filepath.Join(dir, "backups"))
	preFiles := 0
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), preRestorePrefix()) {
			preFiles++
		}
	}
	if preFiles != preRestoreKeep {
		t.Fatalf("盘上快照文件该剩 %d 个，实际 %d 个", preRestoreKeep, preFiles)
	}
}

// 恢复会把台账整份换掉，快照记录跟着没；这里模拟"盘上有文件、台账里没记录"，
// 补回之后要能在列表里看见，份数超了还得按老规矩清掉最老的。
func TestAdoptPreRestoreFilesAfterRestore(t *testing.T) {
	dir := snapshotTestDir(t)
	bd := filepath.Join(dir, "backups")

	// 普通备份有记录有文件，参照物
	ordinary := BackupItem{ID: db.next("backups"), Filename: "backup-normal.tar.gz", Kind: "full", CreatedAt: "2026-01-01 00:00:00"}
	if err := os.WriteFile(filepath.Join(bd, ordinary.Filename), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.Backups = append(db.Backups, ordinary)

	// 盘上躺五份快照文件，台账里一条记录都没有（就是恢复完的样子）
	names := []string{
		"pre-restore-20260101-010101.tar.gz",
		"pre-restore-20260101-010102.tar.gz",
		"pre-restore-20260101-010103.tar.gz",
		"pre-restore-20260101-010104.tar.gz",
		"pre-restore-20260101-010105.tar.gz",
	}
	for i, n := range names {
		p := filepath.Join(bd, n)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 改一下时间，保证"最老的先删"有确定顺序
		tm := time.Date(2026, 1, 1, 1, 1, i, 0, time.Local)
		if err := os.Chtimes(p, tm, tm); err != nil {
			t.Fatal(err)
		}
	}

	n := adoptPreRestoreFiles()
	if n != len(names) {
		t.Fatalf("该补回 %d 条记录，实际 %d 条", len(names), n)
	}
	// 补回后只留最近 3 份
	kept := 0
	for _, it := range db.Backups {
		if it.Kind == preRestoreKind {
			kept++
			if _, err := os.Stat(filepath.Join(bd, it.Filename)); err != nil {
				t.Fatalf("留着的快照文件不见了：%v", err)
			}
		}
	}
	if kept != preRestoreKeep {
		t.Fatalf("补回后该只是 %d 份，实际 %d 份", preRestoreKeep, kept)
	}
	// 最新的那份必须在，最老的那份必须没了
	found := map[string]bool{}
	for _, it := range db.Backups {
		found[it.Filename] = true
	}
	if !found[names[4]] {
		t.Fatal("最新的快照不该被清掉")
	}
	if found[names[0]] {
		t.Fatal("最老的快照该被清掉")
	}
	if _, err := os.Stat(filepath.Join(bd, names[0])); !os.IsNotExist(err) {
		t.Fatal("最老的快照文件该从盘上删掉")
	}
	// 普通备份一点没动
	if _, err := os.Stat(filepath.Join(bd, ordinary.Filename)); err != nil {
		t.Fatal("普通备份的文件被删了")
	}

	// 再跑一次不该重复登记
	if again := adoptPreRestoreFiles(); again != 0 {
		t.Fatalf("第二次该补 0 条，实际 %d 条", again)
	}
}

// 体检：没有钥匙、盘上有别人的加密包、还有明文老包，都要说清楚。
func TestEncryptionHealthReports(t *testing.T) {
	dir := snapshotTestDir(t)
	// 一份明文包
	if err := os.WriteFile(filepath.Join(dir, "backups", "old-plain.tar.gz"), []byte{0x1f, 0x8b, 8, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	// 一份别的钥匙做的加密包
	other := bytes.Repeat([]byte{7}, backupKeyBytes)
	var buf bytes.Buffer
	w, err := newBackupEncWriter(&buf, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backups", "foreign.tar.gz"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	h := backupEncryptionHealth()
	if h["verdict"] != "warn" {
		t.Fatalf("这情况该给 warn，实际 %v", h["verdict"])
	}
	all := issuesText(h)
	if !strings.Contains(all, "没有钥匙") {
		t.Fatalf("该说没钥匙：%s", all)
	}
	if !strings.Contains(all, "foreign.tar.gz") {
		t.Fatalf("该点名哪份包打不开：%s", all)
	}
	if !strings.Contains(all, "明文老包") {
		t.Fatalf("该提醒还有明文老包：%s", all)
	}
	if h["plain_packages"].(int) != 1 {
		t.Fatalf("明文包该数到 1，实际 %v", h["plain_packages"])
	}
	if h["has_key"].(bool) {
		t.Fatal("还没建钥匙，has_key 该是 false")
	}
}

// 体检：钥匙权限太宽要报；一切正常时 verdict=ok，不再吓人。
func TestEncryptionHealthKeyMode(t *testing.T) {
	dir := snapshotTestDir(t)
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	// 正常 0600：不该报权限
	if h := backupEncryptionHealth(); h["verdict"] != "ok" {
		t.Fatalf("什么都没问题却报了 warn：%s", issuesText(h))
	}
	// 放宽到 0644：必须报
	if err := os.Chmod(filepath.Join(dir, "backups.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := backupEncryptionHealth()
	if !strings.Contains(issuesText(h), "权限太宽") {
		t.Fatalf("钥匙 644 该报权限太宽：%s", issuesText(h))
	}
	// 自己做的包归自己管，不该被说成别人的
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write([]byte("x"))
	_ = w.Close()
	_ = os.WriteFile(filepath.Join(dir, "backups", "mine.tar.gz"), buf.Bytes(), 0o600)
	h = backupEncryptionHealth()
	if foreign, ok := h["foreign_packages"]; ok && len(foreign.([]string)) > 0 {
		t.Fatalf("自己的包被当成别人的了：%v", foreign)
	}
}

// 关掉加密开关：体检要说"以后做的都是明文"。
func TestEncryptionHealthToggleOff(t *testing.T) {
	snapshotTestDir(t)
	db.Settings["backup_encrypt"] = "0"
	h := backupEncryptionHealth()
	if !strings.Contains(issuesText(h), "现在是关着的") {
		t.Fatalf("开关关了该说清：%s", issuesText(h))
	}
}

// 体检接口：管理员能拿到，permission 不对时不能拿到整机信息（交给路由层拦）。
func TestEncryptionCheckEndpoint(t *testing.T) {
	snapshotTestDir(t)
	r := httptest.NewRequest("GET", "/api/backups/encryption/check", nil)
	r = withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiBackupEncryptionCheck(w, r)
	body := w.Body.String()
	for _, want := range []string{`"verdict"`, `"summary"`, `"issues"`, `"packages"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("体检接口少了 %s：%s", want, body)
		}
	}
	if strings.Contains(body, "SYBK1-") {
		t.Fatal("体检接口不许吐迁移码")
	}
}

func issuesText(h map[string]any) string {
	var sb strings.Builder
	if items, ok := h["issues"].([]backupEncHealthIssue); ok {
		for _, it := range items {
			sb.WriteString(it.Text + " / ")
		}
	}
	if s, ok := h["summary"].(string); ok {
		sb.WriteString(s)
	}
	return sb.String()
}

// 恢复旧台账之后，盘上的整站包和 SQL 也得补回列表。
//
// 这不是挑刺：恢复会拿包里那份台账整份换掉，恢复之后做的备份记录全没了，
// 包还在盘上——不补回来，用户在页面上既删不掉也恢复不了，只看见盘一天天满。
func TestAdoptOrphansCoversFullBackupsAndSQL(t *testing.T) {
	dir := snapshotTestDir(t)
	bd := filepath.Join(dir, "backups")
	if err := os.MkdirAll(bd, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"backup-20260102-030405.tar.gz":      "full",
		"mydb-手动-2026-01-02-030405.sql":      "dbexport",
		"pre-restore-20260102-030405.tar.gz": preRestoreKind,
	}
	for n := range files {
		if err := os.WriteFile(filepath.Join(bd, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 认不出来的东西不许乱收编：万一以后有人在备份目录里放了别的文件
	if err := os.WriteFile(filepath.Join(bd, "readme.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if n := adoptPreRestoreFiles(); n != len(files) {
		t.Fatalf("该补回 %d 条，实际 %d 条", len(files), n)
	}
	got := map[string]string{}
	for _, it := range db.Backups {
		got[it.Filename] = it.Kind
	}
	for n, want := range files {
		if got[n] != want {
			t.Fatalf("%s 的种类该是 %q，实际 %q", n, want, got[n])
		}
	}
	if _, ok := got["readme.txt"]; ok {
		t.Fatal("认不出来的文件不该被收编进备份列表")
	}
	// 每个补回来的记录都得能对上一个真文件，否则列表上点了就报错
	for _, it := range db.Backups {
		if _, err := os.Stat(filepath.Join(bd, it.Filename)); err != nil {
			t.Fatalf("记录对不上文件：%v", err)
		}
	}
	if again := adoptPreRestoreFiles(); again != 0 {
		t.Fatalf("第二次该补 0 条，实际 %d 条", again)
	}
}
