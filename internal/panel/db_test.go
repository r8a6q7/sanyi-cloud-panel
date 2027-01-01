package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 db_trash_test.go =====
// setupDbTrash 给测试一个干净的数据目录和空台账，跑完还原回去。
func setupDbTrash(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldData, oldPath, oldDB := DataDir, DBPath, db
	DataDir = dir
	DBPath = filepath.Join(dir, "store.json")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { DataDir, DBPath, db = oldData, oldPath, oldDB })
}

// fakeDump 让 mariadb-dump 假装成功：按 --result-file= 参数写出一个小文件。
func fakeDump(t *testing.T, body string) {
	t.Helper()
	old := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		for _, a := range args {
			if strings.HasPrefix(a, "--result-file=") {
				if err := os.WriteFile(strings.TrimPrefix(a, "--result-file="), []byte(body), 0o600); err != nil {
					t.Errorf("测试里写 dump 文件失败：%v", err)
				}
			}
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = old })
}

// 压缩再解开，必须一个字不差。中文和引号最容易在编码上出事。
func TestDbTrashGzipRoundTrip(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.sql")
	content := strings.Repeat("INSERT INTO `t` VALUES (1,'中文“引号”');\n", 2000)
	if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gz := src + ".gz"
	size, err := gzipTo(src, gz)
	if err != nil {
		t.Fatalf("压缩失败：%v", err)
	}
	if size >= int64(len(content)) {
		t.Fatalf("压缩后反而更大，白忙一场：压缩 %d，原 %d", size, len(content))
	}
	out := filepath.Join(dir, "out.sql")
	if err := gunzipTo(gz, out); err != nil {
		t.Fatalf("解压失败：%v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Fatalf("解压出来的跟原文件对不上，长度 %d vs %d", len(got), len(content))
	}
}

// 坏掉的压缩包要报错，不能悄悄还原出一个空库。
func TestDbTrashGunzipBrokenFile(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.sql.gz")
	if err := os.WriteFile(bad, []byte("这根本不是 gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gunzipTo(bad, filepath.Join(dir, "out.sql")); err == nil {
		t.Fatal("坏文件应该报错，结果当成功处理了")
	}
}

// 回收站满了就不许再删库：宁可删不掉，也不能删完放不下备份。
func TestDbTrashQuotaBlocksDelete(t *testing.T) {
	setupDbTrash(t)
	fakeDump(t, "CREATE TABLE t(a int);\n")
	// 假装已经占满
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "old", Size: dbTrashQuota}}

	rec := Database{ID: 9, Name: "shop", Account: "shop", Password: "p"}
	snap, err := takeDbSnapshot(rec, "admin")
	if err == nil {
		t.Fatal("超了上限还让它存进去了")
	}
	if snap != nil {
		t.Fatal("失败时不该返回记录")
	}
	if !strings.Contains(err.Error(), "超上限") {
		t.Fatalf("提示不对：%v", err)
	}
	// 被拒之后不能留垃圾文件
	entries, _ := os.ReadDir(dbTrashRoot())
	for _, e := range entries {
		if strings.Contains(e.Name(), "shop") {
			t.Fatalf("拒绝了却留了个文件：%s", e.Name())
		}
	}
}

// 导出失败就不删——这是整套的底线。
func TestDbTrashSnapshotDumpFailLeavesNothing(t *testing.T) {
	setupDbTrash(t)
	old := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "炸了", 1, nil
	}
	t.Cleanup(func() { runRootHook = old })

	rec := Database{ID: 9, Name: "shop", Account: "shop"}
	snap, err := takeDbSnapshot(rec, "admin")
	if err == nil {
		t.Fatal("导出失败了竟然还返回成功")
	}
	if snap != nil {
		t.Fatal("导出失败不该有记录")
	}
	if !strings.Contains(err.Error(), "先不删") {
		t.Fatalf("要说清楚为什么没删：%v", err)
	}
	if entries, _ := os.ReadDir(dbTrashRoot()); len(entries) != 0 {
		t.Fatalf("留下了 %d 个垃圾文件", len(entries))
	}
}

// 过期清理：到日子的删掉，没到日子的留着。
func TestDbTrashSweepRemovesExpiredOnly(t *testing.T) {
	setupDbTrash(t)
	if err := os.MkdirAll(dbTrashRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dbTrashRoot(), "1-live.sql.gz")
	dead := filepath.Join(dbTrashRoot(), "2-dead.sql.gz")
	for _, p := range []string{live, dead} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	layout := "2006-01-02 15:04:05"
	db.DbTrash = []DbTrashItem{
		{ID: 1, Name: "live", File: live, ExpireAt: time.Now().Add(24 * time.Hour).Format(layout)},
		{ID: 2, Name: "dead", File: dead, ExpireAt: time.Now().Add(-time.Hour).Format(layout)},
	}
	if n := dbTrashSweep(); n != 1 {
		t.Fatalf("该清 1 条，实际清了 %d 条", n)
	}
	if len(db.DbTrash) != 1 || db.DbTrash[0].Name != "live" {
		t.Fatalf("留错了：%+v", db.DbTrash)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatal("过期文件还躺在磁盘上")
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatal("没过期的文件被误删了")
	}
}

// 列表接口绝不能把密码带出去。
func TestDbTrashListHidesPassword(t *testing.T) {
	setupDbTrash(t)
	db.DbTrash = []DbTrashItem{{
		ID: 1, Name: "shop", Account: "shop", Password: "Secret-123456",
		File: "/nowhere/x.sql.gz", Size: 2048,
	}}
	w := httptest.NewRecorder()
	apiDbTrashList(w, httptest.NewRequest(http.MethodGet, "/api/db-trash", nil))
	body := w.Body.String()
	if strings.Contains(body, "Secret-123456") {
		t.Fatalf("密码漏出去了：%s", body)
	}
	if !strings.Contains(body, "shop") {
		t.Fatalf("库名该给的没给：%s", body)
	}
	if !strings.Contains(body, "2.0 KB") {
		t.Fatalf("大小没换成人看的：%s", body)
	}
}

// 库名被重新占了，不许还原——不然两边打架。
func TestDbTrashRestoreRefusesNameTaken(t *testing.T) {
	setupDbTrash(t)
	f := filepath.Join(t.TempDir(), "1-shop.sql.gz")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "shop", Account: "shop", File: f}}
	db.Dbs = []Database{{ID: 5, Name: "shop", Account: "other"}}

	req := httptest.NewRequest(http.MethodPost, "/api/db-trash/1/restore", nil)
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiDbTrashRestore(w, req)
	if !strings.Contains(w.Body.String(), "又有一个叫") {
		t.Fatalf("同名库该拦住，实际返回：%s", w.Body.String())
	}
	// 被拒了，记录和文件都该原样留着
	if len(db.DbTrash) != 1 {
		t.Fatal("被拒时不该动记录")
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("被拒时不该删文件")
	}
}

// 账号还被别的库用着，还原会把人家密码改掉，必须拦住。
func TestDbTrashRestoreRefusesAccountInUse(t *testing.T) {
	setupDbTrash(t)
	f := filepath.Join(t.TempDir(), "1-shop.sql.gz")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "shop", Account: "shared", File: f}}
	db.Dbs = []Database{{ID: 5, Name: "other", Account: "shared"}}

	req := httptest.NewRequest(http.MethodPost, "/api/db-trash/1/restore", nil)
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiDbTrashRestore(w, req)
	if !strings.Contains(w.Body.String(), "密码一起改掉") {
		t.Fatalf("账号冲突该拦住，实际返回：%s", w.Body.String())
	}
}

// 备份文件不在了，要说清楚，不能让人以为还原成功了。
func TestDbTrashRestoreMissingFile(t *testing.T) {
	setupDbTrash(t)
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "shop", Account: "shop", File: "/nowhere/gone.sql.gz"}}
	req := httptest.NewRequest(http.MethodPost, "/api/db-trash/1/restore", nil)
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiDbTrashRestore(w, req)
	if !strings.Contains(w.Body.String(), "备份文件不见了") {
		t.Fatalf("文件没了该报错，实际返回：%s", w.Body.String())
	}
}

// 彻底删：记录没了，文件也没了。
func TestDbTrashPurge(t *testing.T) {
	setupDbTrash(t)
	f := filepath.Join(t.TempDir(), "1-shop.sql.gz")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "shop", File: f}}

	req := httptest.NewRequest(http.MethodDelete, "/api/db-trash/1", nil)
	req.SetPathValue("id", "1")
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiDbTrashPurge(w, req)
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("彻底删失败了：%s", w.Body.String())
	}
	if len(db.DbTrash) != 0 {
		t.Fatal("记录没删掉")
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatal("文件没删掉")
	}
}

// 解压上限要真的算得出来：不能是 0（一字节都不让解），也不能放开了让盘被写满。
func TestGunzipLimitTakesSmallest(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "x.sql.gz")
	if err := os.WriteFile(src, make([]byte, 1024), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.sql")
	want := int64(1024 * 2000)
	if free := freeBytesAt(dir); free > 0 && free*9/10 < want {
		want = free * 9 / 10
	}
	if got := gunzipLimit(src, dst); got != want {
		t.Fatalf("上限算错了：期望 %d，实际 %d", want, got)
	}
	// 压缩包读不到时得给个能用的上限，不能返回 0 把正常还原也挡了
	if v := gunzipLimit(filepath.Join(dir, "nope.gz"), dst); v < 1 {
		t.Fatalf("读不到文件时上限不该是 %d", v)
	}
}

// 彻底删掉一条库备份：删不掉就不许摘台账，否则几百兆的 .sql.gz
// 就成了"磁盘上占着、页面里看不到、也没法再删"的东西。
func TestDbTrashPurgeKeepsRecordWhenRemoveFails(t *testing.T) {
	setupDbTrash(t)
	dir := t.TempDir()
	f := filepath.Join(dir, "x.sql.gz")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "x", File: f}}
	// 换成一条"删不掉"的路径：把文件放在一个不存在的父目录里，Remove 会回 ENOTDIR/ENOENT，
	// 这里要的是非 IsNotExist 的错，用目录当文件删（Remove 对非空目录报错）造出来。
	bad := filepath.Join(dir, "notempty")
	if err := os.MkdirAll(filepath.Join(bad, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	db.DbTrash[0].File = bad
	if err := dbTrashPurge(1, "admin"); err == nil {
		t.Fatal("删不掉却回成功了")
	}
	if len(db.DbTrash) != 1 {
		t.Fatal("文件没删掉，台账却摘了——那份备份就再也找不到")
	}
	if _, err := os.Stat(bad); err != nil {
		t.Fatal("磁盘上不该被删掉")
	}
}

// 记录还在、文件被人手删了：允许把记录摘掉。
func TestDbTrashPurgeAllowsMissingFile(t *testing.T) {
	setupDbTrash(t)
	db.DbTrash = []DbTrashItem{{ID: 1, Name: "x", File: filepath.Join(t.TempDir(), "gone.sql.gz")}}
	if err := dbTrashPurge(1, "admin"); err != nil {
		t.Fatalf("文件本来就不在，不该报错：%v", err)
	}
	if len(db.DbTrash) != 0 {
		t.Fatalf("记录没摘掉：%+v", db.DbTrash)
	}
}

// ===== 原 db_delete_test.go =====
func TestDeleteDbWhenMissingOnServer(t *testing.T) {
	withTestStore(t)
	oldDir := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldDir }()
	oldExists := dbExistsOnServerFn
	dbExistsOnServerFn = func(string) bool { return false }
	defer func() { dbExistsOnServerFn = oldExists }()

	db.Dbs = []Database{{ID: 1, Name: "gone", Account: "sanyi_gone", Password: "p"}}
	req := httptest.NewRequest(http.MethodDelete, "/api/databases/1", nil)
	req.SetPathValue("id", "1")
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	// 不在全局锁里调：这条路径本来就不该由 storeGuard 持锁进来
	apiDatabasesDelete(w, r)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("库里已经没有这个库，记录该能删掉，实际 code=%v msg=%v", resp["code"], resp["msg"])
	}
	if msg, _ := resp["msg"].(string); !strings.Contains(msg, "已经没有了") || !strings.Contains(msg, "没东西可备") {
		t.Fatalf("要说清库在服务器上已经没了、所以没备份，实际：%q", msg)
	}
	if len(db.Dbs) != 0 {
		t.Fatalf("台账那条该摘掉，实际还剩 %d 条", len(db.Dbs))
	}
	if len(db.DbTrash) != 0 {
		t.Fatalf("没东西可备，回收站不该多出记录，实际 %d 条", len(db.DbTrash))
	}
}

func TestDeleteExternalDbOnlyForgets(t *testing.T) {
	withTestStore(t)
	oldDir := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldDir }()

	db.Dbs = []Database{{ID: 2, Name: "clouddb", Account: "u", Password: "p",
		Host: "10.0.0.9", Port: 3307, External: true}}
	req := httptest.NewRequest(http.MethodDelete, "/api/databases/2", nil)
	req.SetPathValue("id", "2")
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	apiDatabasesDelete(w, r)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("外部库该能忘掉，实际 code=%v msg=%v", resp["code"], resp["msg"])
	}
	if msg, _ := resp["msg"].(string); !strings.Contains(msg, "还在") {
		t.Fatalf("要告诉用户人家机器上的库还在，实际：%q", msg)
	}
	if len(db.Dbs) != 0 {
		t.Fatalf("记录该摘掉，实际还剩 %d 条", len(db.Dbs))
	}
	if len(db.DbTrash) != 0 {
		t.Fatalf("外部库不做什么备份，实际 %d 条", len(db.DbTrash))
	}
}
