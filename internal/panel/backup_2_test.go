package panel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 backup_snapshot_health_test.go 的文件头注释 =====
// 恢复前快照 + 加密体检的测试。
//
// 这两件事都是"出事时才用到"的功能，所以测试要盯着最要命的几个点：
// 快照必须真打成、真登记、打不成必须拦住恢复；体检必须在钥匙不对、
// 权限太宽、开关关掉这几种情况下都说得出人话，而不是一句"异常"。

// ===== 原 backup_snapshot_health_test.go =====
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

// ===== 原 backup_restore_inplace_test.go 的文件头注释 =====
// 自选包"就地恢复"的测试。
//
// 这一组的来历是个真坑：站还在的时候点恢复，以前直接报"网站名已经有了，先改名或删掉"。
// 用户最常用的场景（把站倒回昨天那份备份）因此根本走不通。这里的用例钉住三件事：
// 同名站/库不该拦、文件要真盖回去旧的进回收站、台账一个字段都不能被自选包改动。

// ===== 原 backup_restore_inplace_test.go =====
// inPlaceEnv 造一套最小的运行环境：数据目录、站根、台账、备份目录。
func inPlaceEnv(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	oldData, oldDBPath, oldWeb, oldFree := DataDir, DBPath, NginxWebRoot, freeBytesAt
	DataDir = root
	DBPath = filepath.Join(root, "store.json")
	NginxWebRoot = filepath.Join(root, "wwwroot")
	freeBytesAt = func(string) int64 { return 1 << 30 }
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	pub := publishNginxFn
	publishNginxFn = func(name, localConf string) error {
		// 测试里没有真 nginx：只确认配置确实写出来了
		if _, err := os.Stat(localConf); err != nil {
			t.Fatalf("配置没写出来：%v", err)
		}
		return nil
	}
	t.Cleanup(func() {
		DataDir, DBPath, NginxWebRoot, freeBytesAt = oldData, oldDBPath, oldWeb, oldFree
		db = oldDB
		publishNginxFn = pub
	})
	for _, d := range []string{NginxWebRoot, filepath.Join(root, "backups"), filepath.Join(root, "nginx")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return db, root
}

// 预检：同名站点只是 warn（要说清旧文件进回收站），不是 block。
func TestPrecheckRestoreExistingSiteIsWarn(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Sites = []Site{{ID: 1, Name: "blog", Domain: "blog.example.com", RootPath: filepath.Join(root, "wwwroot", "blog"), Port: 8091, Status: 1}}
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "files", "blog"), 0o755); err != nil {
		t.Fatal(err)
	}
	man := &backupManifest{Kind: "selective"}
	man.Sites = append(man.Sites, manifestSite{Name: "blog", Domain: "blog.example.com", Port: 8091})

	issues := precheckRestore(man, pkg)
	blocked, warned := false, false
	for _, it := range issues {
		if it.Level == "block" {
			blocked = true
		}
		if it.Level == "warn" && strings.Contains(it.Text, "盖回去") {
			warned = true
		}
	}
	if blocked {
		t.Fatalf("同名站点不该拦：%v", issues)
	}
	if !warned {
		t.Fatalf("该提醒会就地盖回、旧文件进回收站：%v", issues)
	}
}

// 预检：包里缺站文件仍然要拦（恢复过去是个空站）。
func TestPrecheckRestoreMissingFilesBlocks(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Sites = []Site{{ID: 1, Name: "blog", RootPath: filepath.Join(root, "wwwroot", "blog")}}
	man := &backupManifest{Kind: "selective"}
	man.Sites = append(man.Sites, manifestSite{Name: "blog"})
	issues := precheckRestore(man, filepath.Join(root, "nopkg"))
	found := false
	for _, it := range issues {
		if it.Level == "block" {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺文件的包该拦：%v", issues)
	}
}

// 预检：同名库存在且包里有 SQL，是"会覆盖"的 warn，不是 block。
func TestPrecheckRestoreExistingDBIsWarn(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Dbs = []Database{{ID: 1, Name: "wpdb", Account: "wp"}}
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "sql"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "sql", "wpdb.sql"), []byte("select 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	man := &backupManifest{Kind: "selective"}
	man.Databases = append(man.Databases, manifestDB{Name: "wpdb"})
	issues := precheckRestore(man, pkg)
	for _, it := range issues {
		if it.Level == "block" {
			t.Fatalf("同名库不该拦：%v", issues)
		}
		if strings.Contains(it.Text, "覆盖") {
			return
		}
	}
	t.Fatalf("该说清库里数据会被覆盖：%v", issues)
}

// 就地恢复：文件盖回、旧文件进回收站、台账不动、配置按台账重生成。
func TestRestoreSiteInPlace(t *testing.T) {
	store, root := inPlaceEnv(t)
	webRoot := filepath.Join(root, "wwwroot", "blog")
	site := Site{ID: 7, Name: "blog", Domain: "blog.example.com", RootPath: webRoot,
		Port: 8091, PHPEnabled: 0, PHPVersion: "", ForceHTTPS: 1, Status: 1, OwnerID: 3, Remark: "老备注"}
	store.Sites = []Site{site}
	store.save()

	// 现在的站：index.html 被改坏了，还多了一个 extra.txt
	if err := os.MkdirAll(webRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webRoot, "index.html"), []byte("BROKEN"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webRoot, "extra.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 包里的站：index.html 是好内容，另带一个子目录
	src := filepath.Join(root, "pkg", "files", "blog")
	if err := os.MkdirAll(filepath.Join(src, "wp-content"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>GOOD</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "wp-content", "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	ok, msg := restoreSiteInPlace(site, src, false)
	if !ok {
		t.Fatalf("就地恢复该成功：%s", msg)
	}

	got, err := os.ReadFile(filepath.Join(webRoot, "index.html"))
	if err != nil || string(got) != "<h1>GOOD</h1>" {
		t.Fatalf("index.html 没被盖回去：%q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(webRoot, "wp-content", "a.txt")); err != nil {
		t.Fatalf("子目录没恢复回来：%v", err)
	}
	// 新的还没进包、包里没有的文件按"合并"口径保留，但要说清
	if _, err := os.Stat(filepath.Join(webRoot, "extra.txt")); err != nil {
		t.Fatalf("包里没有的文件不该被删：%v", err)
	}
	// 旧 index.html 进了回收站
	foundTrash := false
	for _, it := range db.Trash {
		if strings.Contains(it.Name, "index.html") || strings.Contains(it.OriginalPath, "index.html") {
			foundTrash = true
		}
	}
	if !foundTrash {
		t.Fatalf("旧文件该进回收站：%+v", db.Trash)
	}
	// 配置按台账重生成：端口还是 8091、强制 https 还在
	conf, err := os.ReadFile(filepath.Join(root, "nginx", "blog.conf"))
	if err != nil {
		t.Fatalf("配置没写出来：%v", err)
	}
	if !strings.Contains(string(conf), "8091") || !strings.Contains(string(conf), "blog.example.com") {
		t.Fatalf("配置跟台账对不上：%s", conf)
	}
	// 台账一个字段都不许被自选包改动
	after := findSiteByName("blog")
	if after == nil {
		t.Fatal("站不见了")
	}
	if after.ID != 7 || after.OwnerID != 3 || after.Remark != "老备注" || after.Port != 8091 || after.ForceHTTPS != 1 || after.Domain != "blog.example.com" {
		t.Fatalf("台账被自选包动了：%+v", *after)
	}
}

// 走完整接口：自选包 + 同名站，以前这里会说"先改名或删掉"，现在必须成功。
func TestRestoreSelectiveOverExistingSiteEndToEnd(t *testing.T) {
	store, root := inPlaceEnv(t)
	webRoot := filepath.Join(root, "wwwroot", "blog")
	store.Sites = []Site{{ID: 1, Name: "blog", RootPath: webRoot, Port: 8091, Status: 1}}
	store.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "tk"}}
	store.Backups = []BackupItem{{ID: 5, Filename: "sel.tar.gz", Kind: "selective"}}
	store.save()

	if err := os.MkdirAll(webRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webRoot, "index.html"), []byte("BROKEN"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 搭一个自选包：files/blog/index.html + manifest.json
	pkg := filepath.Join(root, "backups", "sel.tar.gz")
	mkSelectivePkg(t, pkg, "blog", "<h1>FROM-BACKUP</h1>")

	r := restoreReqAsAdmin(t, "5")
	w := newRecorder()
	apiBackupRestore(w, r)
	if w.Code != 200 {
		t.Fatalf("同名站恢复不该失败：%d %s", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(webRoot, "index.html"))
	if err != nil || string(got) != "<h1>FROM-BACKUP</h1>" {
		t.Fatalf("文件没恢复：%q %v", got, err)
	}
	// 恢复前快照必须留
	hasSnap := false
	for _, b := range db.Backups {
		if strings.HasPrefix(b.Filename, "pre-restore-") {
			hasSnap = true
		}
	}
	if !hasSnap {
		t.Fatalf("没留恢复前快照：%+v", db.Backups)
	}
}

// mkSelectivePkg 造一个自选包：files/<站名>/index.html + manifest.json。
func mkSelectivePkg(t *testing.T, path, siteName, indexHTML string) {
	t.Helper()
	data, err := json.Marshal(backupManifest{
		Kind:  "selective",
		Sites: []manifestSite{{Name: siteName, Port: 8091}},
		Notes: []string{"测试用"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	write := func(name, body string) {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	write("files/"+siteName+"/index.html", indexHTML)
	write("manifest.json", string(data))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

// restoreReqAsAdmin 造一个管理员点"恢复"的请求。
func restoreReqAsAdmin(t *testing.T, id string) *http.Request {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/backups/"+id+"/restore", nil)
	r = withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin, Token: "tk"})
	r.SetPathValue("id", id)
	return r
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// 站这台机上已经没有了：按清单新建一个，文件就位、登记进台账。
func TestRestoreSelectiveNewSite(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "tk"}}
	store.Backups = []BackupItem{{ID: 6, Filename: "new.tar.gz", Kind: "selective"}}
	store.save()
	mkSelectivePkg(t, filepath.Join(root, "backups", "new.tar.gz"), "fresh", "<h1>FRESH</h1>")

	w := newRecorder()
	apiBackupRestore(w, restoreReqAsAdmin(t, "6"))
	if w.Code != 200 {
		t.Fatalf("新建式恢复该成功：%d %s", w.Code, w.Body.String())
	}
	if findSiteByName("fresh") == nil {
		t.Fatal("站没登记进台账")
	}
	body, err := os.ReadFile(filepath.Join(NginxWebRoot, "fresh", "index.html"))
	if err != nil || string(body) != "<h1>FRESH</h1>" {
		t.Fatalf("文件没落地：%q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(root, "nginx", "fresh.conf")); err != nil {
		t.Fatalf("配置没写出来：%v", err)
	}
}

// TestRestoreClearExtraMovesStrayFiles 站里多出来的东西：不勾就留着，勾了才挪进回收站。
// 这条是为"站被人塞了乱七八糟的文件、要回到备份那一刻"兜的底。
func TestRestoreClearExtraMovesStrayFiles(t *testing.T) {
	webRoot := testSite(t)
	site := Site{ID: 1, Name: "mysite", RootPath: filepath.Join(webRoot, "mysite"), Port: 80, Status: 1}
	dst := site.RootPath
	if err := os.MkdirAll(filepath.Join(dst, "wp-content"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "index.html"), []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 站里多出来的：根上一个野文件、一个 .well-known（证书验证要用的，永远别动）
	if err := os.WriteFile(filepath.Join(dst, "evil.php"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dst, ".well-known", "acme-challenge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, ".well-known", "acme-challenge", "t.txt"), []byte("t"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>GOOD</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".user.ini"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	ok, msg := restoreSiteInPlace(site, src, true)
	if !ok {
		t.Fatalf("就地恢复该成功：%s", msg)
	}
	got, err := os.ReadFile(filepath.Join(dst, "index.html"))
	if err != nil || string(got) != "<h1>GOOD</h1>" {
		t.Fatalf("index.html 没被盖回去：%q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "evil.php")); !os.IsNotExist(err) {
		t.Fatal("站里多出来的 evil.php 该被挪进回收站")
	}
	if _, err := os.Stat(filepath.Join(dst, ".well-known", "acme-challenge", "t.txt")); err != nil {
		t.Fatalf(".well-known 是证书验证目录，不该被动：%v", err)
	}
}

// ===== 原 backup_check_test.go 的文件头注释 =====
// 备份包体检（试恢复）的测试。
//
// 体检的价值全在"说实话"：能恢复就说能、缺东西就点出来、坏包必须当场拦。
// 所以这里的用例按"用户手上真会出现的那几种包"来造：
// 全量包、自选包、旧版本没清单的包、加密包、传坏一半的包、塞了越界路径的坏包。

// ===== 原 backup_check_test.go =====
type checkEntry struct {
	name string
	body string
	link string
	dir  bool
}

// writeCheckPackage 按条目清单造一个 tar.gz，返回路径。
func writeCheckPackage(t *testing.T, dir string, entries []checkEntry) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body))}
		if e.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if e.link != "" {
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = e.link
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if !e.dir && e.link == "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "bk.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func fullEntries() []checkEntry {
	return []checkEntry{
		{name: "files/", dir: true},
		{name: "files/site1/index.php", body: "<?php echo 1;"},
		{name: "files/site1/wp-content/a.txt", body: strings.Repeat("x", 1024)},
		{name: "files/site2/index.html", body: "<h1>hi</h1>"},
		{name: "sql/db1.sql", body: "CREATE TABLE t();"},
		{name: "nginx/site1.conf", body: "server{}"},
		{name: "ssl/example.com.crt", body: "cert"},
		{name: "ssl/example.com.key", body: "key"},
		{name: "store/store.json", body: `{"sites":[]}`},
		{name: "manifest.json", body: `{"kind":"full"}`},
	}
}

// 全量包：结论 ok，站点、库、配置、私钥都数对，体积是解开后的大小。
func TestBackupCheckFullPackage(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatalf("体检不该失败：%v", err)
	}
	if res.Verdict != "ok" {
		t.Fatalf("全量包该判 ok，实际 %s（%s）", res.Verdict, res.Text)
	}
	if res.Kind != "full" || !res.HasStore || !res.HasManifest {
		t.Fatalf("结构认错了：kind=%s store=%v manifest=%v", res.Kind, res.HasStore, res.HasManifest)
	}
	if strings.Join(res.Sites, ",") != "site1,site2" {
		t.Fatalf("站点数错：%v", res.Sites)
	}
	if strings.Join(res.Databases, ",") != "db1" {
		t.Fatalf("库数错：%v", res.Databases)
	}
	if res.Confs != 1 || res.CertKeys != 1 {
		t.Fatalf("配置/私钥数错：conf=%d key=%d", res.Confs, res.CertKeys)
	}
	if res.Files != 9 {
		t.Fatalf("文件数该是 9，实际 %d", res.Files)
	}
	if res.Bytes < 1024 {
		t.Fatalf("解开体积算小了：%d", res.Bytes)
	}
	if !strings.Contains(res.Text, "能恢复") {
		t.Fatalf("结论没说清：%s", res.Text)
	}
	if len(res.Notes) == 0 {
		t.Fatal("什么都没提示，用户不知道恢复会发生什么")
	}
}

// 自选包没带 nginx 配置：能恢复，但必须提醒"站点绑定还得手动对一下"。
func TestBackupCheckSelectiveMissingConf(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/site1/index.php", body: "x"},
		{name: "sql/db1.sql", body: "y"},
		{name: "manifest.json", body: `{"kind":"selective"}`},
	})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "warn" {
		t.Fatalf("该判 warn，实际 %s", res.Verdict)
	}
	joined := strings.Join(res.Notes, "|")
	if !strings.Contains(joined, "nginx 配置") {
		t.Fatalf("没提醒缺配置：%s", joined)
	}
	if !strings.Contains(res.Text, "能恢复") {
		t.Fatalf("能恢复却没说：%s", res.Text)
	}
}

// 只勾了应用、没勾站点的包：不许弹「站点绑定还得手动对一下」、也不许判黄灯。
// 真机验出来的（2026-12-29）：包里只有 files/app-order 加一条应用台账，
// 体检却说"站点绑定还得手动对一下"并标黄——包里根本没有站点，应用的反代配置
// 是恢复时按台账重发的，用户照这句话去手动对纯属白折腾。
func TestBackupCheckAppOnlyNoConfWarning(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/app-order/marker.txt", body: "x"},
		{name: "manifest.json", body: `{"kind":"selective","apps":[{"name":"order","kind":"proxy","domain":"order.example.com","path":"/","target":"127.0.0.1:8080"}]}`},
	})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sites) != 0 {
		t.Fatalf("应用目录被当成站点了：%v", res.Sites)
	}
	joined := strings.Join(res.Notes, "|")
	if strings.Contains(joined, "手动对一下") {
		t.Fatalf("只有应用的包不该说站点绑定要手动对：%s", joined)
	}
	if res.Verdict != "ok" {
		t.Fatalf("只有应用的包该判 ok，实际 %s（%s）", res.Verdict, res.Text)
	}
	if !strings.Contains(res.Text, "1 个应用") {
		t.Fatalf("结论里没写带应用：%s", res.Text)
	}
}

// 旧版本包（没有清单）：认不出结构，必须提醒恢复后自己核对。
func TestBackupCheckNoManifest(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{{name: "files/site1/index.php", body: "x"}})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != "unknown" || res.Verdict != "warn" {
		t.Fatalf("该判 unknown/warn，实际 %s/%s", res.Kind, res.Verdict)
	}
	if !strings.Contains(strings.Join(res.Notes, "|"), "manifest") {
		t.Fatalf("没提醒没有清单：%v", res.Notes)
	}
}

// 传坏一半的包：gzip 头还在、内容断了，必须判死而不是"能恢复"。
func TestBackupCheckTruncated(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw[:len(raw)/3], 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "bad" {
		t.Fatalf("断包该判 bad，实际 %s（%s）", res.Verdict, res.Text)
	}
	if !strings.Contains(res.Text, "不完整") && !strings.Contains(res.Text, "压缩格式") {
		t.Fatalf("没说清坏在哪：%s", res.Text)
	}
}

// 塞了越界路径的包：一个文件都不许动，直接拦。
func TestBackupCheckTraversal(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/site1/index.php", body: "x"},
		{name: "../etc/shadow", body: "root:x"},
	})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "bad" || !strings.Contains(res.Text, "越界") {
		t.Fatalf("越界包该判 bad，实际 %s（%s）", res.Verdict, res.Text)
	}
}

// 空包：恢复它等于把现有文件清空，必须拦住。
func TestBackupCheckEmpty(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, nil)
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "bad" {
		t.Fatalf("空包该判 bad，实际 %s（%s）", res.Verdict, res.Text)
	}
}

// 加密包：面板自己做的包都是密文，体检必须先解密再数，结论里要说清"钥匙对得上"。
func TestBackupCheckEncrypted(t *testing.T) {
	dir := newCryptTestDir(t)
	p := filepath.Join(dir, "enc.tar.gz")
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	gz := gzip.NewWriter(&plain)
	tw := tar.NewWriter(gz)
	body := "<?php"
	hdr := &tar.Header{Name: "files/site1/index.php", Mode: 0o644, Size: int64(len(body))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	ew, err := newBackupEncWriter(out, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write(plain.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatalf("加密包该能体检：%v", err)
	}
	if !res.Encrypted {
		t.Fatal("没认出是加密包")
	}
	if res.Files != 1 || strings.Join(res.Sites, ",") != "site1" {
		t.Fatalf("解密后没数对：files=%d sites=%v", res.Files, res.Sites)
	}
	if !strings.Contains(strings.Join(res.Notes, "|"), "加密包") {
		t.Fatalf("没说清这是加密包：%v", res.Notes)
	}
}

// 钥匙没了：加密包体检要给人话，不能一句"操作失败"。
func TestBackupCheckEncryptedNoKey(t *testing.T) {
	dir := newCryptTestDir(t)
	p := filepath.Join(dir, "enc.tar.gz")
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	ew, err := newBackupEncWriter(out, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write([]byte("whatever")); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	out.Close()
	if err := os.Remove(backupKeyPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := analyzeBackupPackage(p); err == nil {
		t.Fatal("没钥匙该报错（带人话），不能装作能看")
	}
}

// 接口层：正常包返回 200 + 结论文本；SQL 文件当场说清"这不是整站包"。
func TestAPIBackupCheck(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		oldData, oldWeb := DataDir, NginxWebRoot
		DataDir, NginxWebRoot = dir, filepath.Join(dir, "www")
		t.Cleanup(func() { DataDir, NginxWebRoot = oldData, oldWeb })
		if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		src := writeCheckPackage(t, t.TempDir(), fullEntries())
		if err := os.Rename(src, filepath.Join(backupsDir(), "bk.tar.gz")); err != nil {
			t.Fatal(err)
		}
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		db.Backups = []BackupItem{
			{ID: 1, Filename: "bk.tar.gz", Kind: "full"},
			{ID: 2, Filename: "one.sql", Kind: "dbexport"},
		}

		r := reqAs(t, admin)
		r.SetPathValue("id", "1")
		w := httptest.NewRecorder()
		apiBackupCheck(w, r)
		if w.Code != 200 {
			t.Fatalf("好的包该 200，实际 %d：%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "site1") {
			t.Fatalf("结论里没带站点信息：%s", w.Body.String())
		}

		r2 := reqAs(t, admin)
		r2.SetPathValue("id", "2")
		w2 := httptest.NewRecorder()
		apiBackupCheck(w2, r2)
		if !strings.Contains(w2.Body.String(), "不是整站包") {
			t.Fatalf("SQL 文件该说清不是整站包：%s", w2.Body.String())
		}
	})
}
