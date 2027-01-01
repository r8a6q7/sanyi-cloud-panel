package panel

// 手动导出数据库的测试。
// 这机器上没有 mariadb，跑不了真的 dump；所以测三类东西：
// 1) 纯函数：表清单筛选、文件名清洗、标识符转义；
// 2) 进来就被拦的分支：库不存在、外部库（这两条不该去碰数据库）；
// 3) 表名/目录校验：只认库里真有的表、目录必须规整。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 这三个 handler 要读全局台账；测试里没有 main 的加载流程，得自己铺一份空台账。
func setupExtractStore(t *testing.T) {
	t.Helper()
	oldDB, oldDir := db, DataDir
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	DataDir = t.TempDir()
	t.Cleanup(func() { db, DataDir = oldDB, oldDir })
}

func TestBaseTablesFromRows(t *testing.T) {
	rows := [][]string{
		{"wp_posts", "BASE TABLE"},
		{"wp_view", "VIEW"},
		{"wp_users", "base table"}, // 大小写不该被吃掉
		{"only_one_field"},
		{"", ""},
		{"wp_options", "BASE TABLE "},
	}
	got := baseTablesFromRows(rows)
	want := []string{"wp_posts", "wp_users", "wp_options"}
	if len(got) != len(want) {
		t.Fatalf("拿到 %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个是 %q，期望 %q", i, got[i], want[i])
		}
	}
	if n := len(baseTablesFromRows(nil)); n != 0 {
		t.Errorf("空结果应返回 0 条，实际 %d", n)
	}
}

func TestSQLIdent(t *testing.T) {
	cases := map[string]string{
		"mywp":     "`mywp`",
		"wp_posts": "`wp_posts`",
		"a`b":      "`a``b`",
		"中文库":      "`中文库`",
	}
	for in, want := range cases {
		if got := sqlIdent(in); got != want {
			t.Errorf("sqlIdent(%q)=%q，期望 %q", in, got, want)
		}
	}
}

func TestDBExportFileName(t *testing.T) {
	// 不给名字：自动生成，带库名、带 .sql
	got := dbExportFileName("mywp", "")
	if !strings.HasPrefix(got, "mywp-手动-") || !strings.HasSuffix(got, ".sql") {
		t.Errorf("自动文件名不对：%q", got)
	}
	if strings.ContainsAny(got, "/\\ ") {
		t.Errorf("自动文件名里不该有路径分隔符或空格：%q", got)
	}
	// 给了名字但不带后缀：补上
	if got := dbExportFileName("mywp", "备份1"); got != "备份1.sql" {
		t.Errorf("补后缀失败：%q", got)
	}
	// 大写 .SQL 也算带了后缀
	if got := dbExportFileName("mywp", "back.SQL"); got != "back.SQL" {
		t.Errorf("不该重复加后缀：%q", got)
	}
	// 想往外跳目录：洗掉
	for _, bad := range []string{"../../etc/passwd", "a/b.sql", `c:\x.sql`} {
		got := dbExportFileName("mywp", bad)
		if strings.ContainsAny(got, "/\\") || strings.Contains(got, "..") {
			t.Errorf("没洗干净：%q → %q", bad, got)
		}
	}
}

// 库不存在：不能去碰数据库，直接说人话
func TestAPIDBTablesUnknownDB(t *testing.T) {
	setupExtractStore(t)
	req := httptest.NewRequest(http.MethodGet, "/api/databases/9999/tables", nil)
	req.SetPathValue("id", "9999")
	w := httptest.NewRecorder()
	apiDBTables(w, req)
	body := w.Body.String()
	if !strings.Contains(body, "没有这个数据库") {
		t.Fatalf("提示不对：%s", body)
	}
}

// 外部库：本机没文件，不能答应导
func TestAPIDBExportExternalRefused(t *testing.T) {
	setupExtractStore(t)
	storeMu.Lock()
	db.Dbs = append(db.Dbs, Database{ID: 9001, Name: "remote_db", External: true, Host: "10.0.0.9"})
	storeMu.Unlock()
	defer func() {
		storeMu.Lock()
		out := db.Dbs[:0]
		for _, d := range db.Dbs {
			if d.ID != 9001 {
				out = append(out, d)
			}
		}
		db.Dbs = out
		storeMu.Unlock()
	}()

	req := httptest.NewRequest(http.MethodPost, "/api/databases/9001/export", strings.NewReader(`{"tables":["t1"]}`))
	req.SetPathValue("id", "9001")
	w := httptest.NewRecorder()
	apiDBExport(w, req)
	body := w.Body.String()
	if !strings.Contains(body, "外部库") {
		t.Fatalf("外部库应该被拦下：%s", body)
	}
}

// 导出时表名不在这库里：要拦住，不能把名字拼进命令
func TestAPIDBExportUnknownTable(t *testing.T) {
	setupExtractStore(t)
	// 库里真实有哪些表要走数据库查，本机没 mariadb；
	// 这里先把台账里的库造出来，然后确认"表被改过/不存在"时不会静默导出
	storeMu.Lock()
	db.Dbs = append(db.Dbs, Database{ID: 9002, Name: "sanyi_manual_export_test_zz", External: false})
	storeMu.Unlock()
	defer func() {
		storeMu.Lock()
		out := db.Dbs[:0]
		for _, d := range db.Dbs {
			if d.ID != 9002 {
				out = append(out, d)
			}
		}
		db.Dbs = out
		storeMu.Unlock()
	}()

	req := httptest.NewRequest(http.MethodPost, "/api/databases/9002/export", strings.NewReader(`{"tables":["t1"]}`))
	req.SetPathValue("id", "9002")
	w := httptest.NewRecorder()
	apiDBExport(w, req)
	body := w.Body.String()
	// 没装 mariadb 的话，会在查表清单这一步就失败——不管哪条，都必须是非 0 code，不能回 ok
	if strings.Contains(body, `"code":0`) {
		t.Fatalf("表查不出来时不该回成功：%s", body)
	}
}

func TestDBExportDest(t *testing.T) {
	setupExtractStore(t)
	// 1) 留空：落面板备份目录，登记
	dest, into, why := dbExportDest("", "a.sql")
	if why != "" {
		t.Fatalf("留空不该报错：%s", why)
	}
	if !into {
		t.Error("留空时应登记进备份列表")
	}
	if !strings.HasPrefix(dest, backupsDir()) || !strings.HasSuffix(dest, "/a.sql") {
		t.Errorf("落点不对：%q（备份目录 %q）", dest, backupsDir())
	}

	// 2) 指定目录：写到那儿，不登记；目录不存在要自动建
	dir := filepath.Join(t.TempDir(), "nas", "导出")
	dest, into, why = dbExportDest(dir, "b.sql")
	if why != "" {
		t.Fatalf("正常目录不该报错：%s", why)
	}
	if into {
		t.Error("指定目录时不该登记进备份列表")
	}
	if dest != filepath.Join(dir, "b.sql") {
		t.Errorf("落点不对：%q", dest)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Errorf("目录没建出来：%v", err)
	}

	// 3) 目标文件已存在：拦住，不覆盖
	if err := os.WriteFile(dest, []byte("已有内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, why = dbExportDest(dir, "b.sql"); !strings.Contains(why, "已经有一个") {
		t.Errorf("同名文件应该被拦：%q", why)
	}
	if raw, _ := os.ReadFile(dest); string(raw) != "已有内容" {
		t.Errorf("原有文件被改了：%q", string(raw))
	}

	// 4) 各种不干净的目录：一律拦
	for _, bad := range []string{"rel/path", "/tmp/有 空格", "/tmp/x;rm", "/tmp/..", "/tmp/a:b", ""} {
		if bad == "" {
			continue // 空 = 走默认落点，单独测过
		}
		if _, _, why = dbExportDest(bad, "c.sql"); why == "" {
			t.Errorf("目录 %q 应该被拦", bad)
		}
	}
}

// 库名里的下划线必须原样带到 SQL 里。
// 这条是 2026-12-21 在测试机上抓到的真 bug：拼 SQL 时用错了函数
// （用成给站点名洗库名的 dbIdent），下划线被整片删掉，
// 于是查表清单永远报 Unknown database 'sanyiexportprobe'。
func TestDBTablesQuerySQL(t *testing.T) {
	got := dbTablesQuerySQL("sanyi_export_probe")
	want := "SHOW FULL TABLES FROM `sanyi_export_probe`;"
	if got != want {
		t.Fatalf("拼出来的 SQL 是 %q，期望 %q", got, want)
	}
	// 反引号要翻倍，不能把名字拆坏
	if q := dbTablesQuerySQL("a`b"); q != "SHOW FULL TABLES FROM `a``b`;" {
		t.Errorf("反引号没转义：%q", q)
	}
}

// 主路走一遍：挑一张表导出、落进备份目录、台账多一条 dbexport、能下载。
func TestAPIDBExportSuccessIntoBackups(t *testing.T) {
	setupExtractStore(t)
	storeMu.Lock()
	db.Dbs = append(db.Dbs, Database{ID: 9101, Name: "sanyi_export_probe"})
	storeMu.Unlock()
	t.Cleanup(func() {
		storeMu.Lock()
		out := db.Dbs[:0]
		for _, d := range db.Dbs {
			if d.ID != 9101 {
				out = append(out, d)
			}
		}
		db.Dbs = out
		storeMu.Unlock()
	})

	oldTables, oldDump := dbExportTables, dbExportDump
	dbExportTables = func(name string) ([]string, error) {
		if name != "sanyi_export_probe" {
			t.Errorf("取表用的是库名 %q", name)
		}
		return []string{"t1", "t2"}, nil
	}
	dbExportDump = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin != "mariadb-dump" {
			t.Errorf("跑的不是 mariadb-dump 而是 %q", bin)
		}
		// 参数里要能看见库名和勾的表，且都在 -- 后面
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "-- sanyi_export_probe t1") {
			t.Errorf("参数不对：%v", args)
		}
		for _, a := range args {
			if strings.HasPrefix(a, "--result-file=") {
				path := strings.TrimPrefix(a, "--result-file=")
				if err := os.WriteFile(path, []byte("-- 假 SQL\nCREATE TABLE t1 (id int);\n"), 0o600); err != nil {
					t.Fatalf("假 dump 写不进去：%v", err)
				}
			}
		}
		return "", 0, nil
	}
	t.Cleanup(func() { dbExportTables, dbExportDump = oldTables, oldDump })

	req := httptest.NewRequest(http.MethodPost, "/api/databases/9101/export", strings.NewReader(`{"tables":["t1"]}`))
	req.SetPathValue("id", "9101")
	w := httptest.NewRecorder()
	apiDBExport(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) {
		t.Fatalf("导出应该成功：%s", body)
	}

	// 文件真的落在备份目录里
	storeMu.RLock()
	found := BackupItem{}
	ok := false
	for _, b := range db.Backups {
		if b.Kind == "dbexport" {
			found, ok = b, true
		}
	}
	storeMu.RUnlock()
	if !ok {
		t.Fatalf("台账里没有 dbexport 记录：%s", body)
	}
	if !strings.HasPrefix(found.Filename, "sanyi_export_probe-手动-") {
		t.Errorf("文件名不对：%q", found.Filename)
	}
	if found.Size <= 0 {
		t.Errorf("记录的大小是 %d，应该是真文件大小", found.Size)
	}
	if found.Note != "sanyi_export_probe：1 张表" {
		t.Errorf("备注不对：%q", found.Note)
	}
	full := filepath.Join(backupsDir(), found.Filename)
	if _, err := os.Stat(full); err != nil {
		t.Errorf("文件不在备份目录里：%v", err)
	}
	if !strings.Contains(body, "/api/backups/download/") {
		t.Errorf("没给下载地址：%s", body)
	}
}

// 填了目录：写到那儿，不登记；同名再导一次要被拦；dump 失败不能留半截文件。
func TestAPIDBExportToCustomDir(t *testing.T) {
	setupExtractStore(t)
	storeMu.Lock()
	db.Dbs = append(db.Dbs, Database{ID: 9102, Name: "sanyi_export_probe"})
	storeMu.Unlock()
	t.Cleanup(func() {
		storeMu.Lock()
		out := db.Dbs[:0]
		for _, d := range db.Dbs {
			if d.ID != 9102 {
				out = append(out, d)
			}
		}
		db.Dbs = out
		storeMu.Unlock()
	})

	oldTables, oldDump := dbExportTables, dbExportDump
	dbExportTables = func(string) ([]string, error) { return []string{"t1"}, nil }
	failNext := false
	dbExportDump = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		for _, a := range args {
			if strings.HasPrefix(a, "--result-file=") {
				path := strings.TrimPrefix(a, "--result-file=")
				if failNext {
					_ = os.WriteFile(path, []byte("半截"), 0o600) // 装成导了一半的样子
					return "ERROR 2020: Got packet bigger", 2, nil
				}
				_ = os.WriteFile(path, []byte("-- sql\nCREATE TABLE t1 (id int);\n-- Dump completed\n"), 0o600)
			}
		}
		return "", 0, nil
	}
	t.Cleanup(func() { dbExportTables, dbExportDump = oldTables, oldDump })

	dir := filepath.Join(t.TempDir(), "导出")
	body := strings.NewReader(`{"tables":["t1"],"dir":"` + dir + `","name":"手工.sql"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/databases/9102/export", body)
	req.SetPathValue("id", "9102")
	w := httptest.NewRecorder()
	apiDBExport(w, req)
	resp := w.Body.String()
	if !strings.Contains(resp, `"code":0`) {
		t.Fatalf("指定目录应该能导：%s", resp)
	}
	if _, err := os.Stat(filepath.Join(dir, "手工.sql")); err != nil {
		t.Errorf("文件没写到指定目录：%v", err)
	}
	storeMu.RLock()
	n := 0
	for _, b := range db.Backups {
		if b.Kind == "dbexport" {
			n++
		}
	}
	storeMu.RUnlock()
	if n != 0 {
		t.Errorf("指定目录的导出不该登记进备份列表，实际登记了 %d 条", n)
	}
	if strings.Contains(resp, "/api/backups/download/") {
		t.Errorf("没登记就不该给下载地址：%s", resp)
	}

	// 同名再导一次：拦住
	req2 := httptest.NewRequest(http.MethodPost, "/api/databases/9102/export", strings.NewReader(`{"tables":["t1"],"dir":"`+dir+`","name":"手工.sql"}`))
	req2.SetPathValue("id", "9102")
	w2 := httptest.NewRecorder()
	apiDBExport(w2, req2)
	if !strings.Contains(w2.Body.String(), "已经有一个") {
		t.Errorf("同名没拦住：%s", w2.Body.String())
	}

	// dump 失败：报错、并且把半截文件删掉
	failNext = true
	req3 := httptest.NewRequest(http.MethodPost, "/api/databases/9102/export", strings.NewReader(`{"tables":["t1"],"dir":"`+dir+`","name":"失败.sql"}`))
	req3.SetPathValue("id", "9102")
	w3 := httptest.NewRecorder()
	apiDBExport(w3, req3)
	if strings.Contains(w3.Body.String(), `"code":0`) {
		t.Errorf("dump 失败却回成功：%s", w3.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "失败.sql")); !os.IsNotExist(err) {
		t.Errorf("半截文件没删掉：%v", err)
	}
}
