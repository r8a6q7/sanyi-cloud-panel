package panel

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 数据库定时备份这几条测试盯的是"到点真会跑、跑完真会删、别的东西一个都不许碰"。

func setupDBBak(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldData, oldPath, oldDB := DataDir, DBPath, db
	DataDir = dir
	DBPath = filepath.Join(dir, "store.json")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { DataDir, DBPath, db = oldData, oldPath, oldDB })
}

// ---------- cron 表达式 ----------

func TestCronMinuteMatches(t *testing.T) {
	// 每天 3:00
	at := func(h, m int) time.Time { return time.Date(2026, 12, 19, h, m, 0, 0, time.Local) }
	if !cronMinuteMatches("0 3 * * *", at(3, 0)) {
		t.Fatal("每天 3 点整应该命中")
	}
	if cronMinuteMatches("0 3 * * *", at(3, 1)) {
		t.Fatal("3:01 不该命中")
	}
	// 每 6 小时（0 6 12 18 点整）
	for _, h := range []int{0, 6, 12, 18} {
		if !cronMinuteMatches("0 */6 * * *", at(h, 0)) {
			t.Fatalf("%d 点整应该命中每 6 小时的周期", h)
		}
	}
	if cronMinuteMatches("0 */6 * * *", at(3, 0)) {
		t.Fatal("3 点不该命中每 6 小时")
	}
	// 区间 1-5 点
	if !cronMinuteMatches("30 1-5 * * *", at(4, 30)) {
		t.Fatal("区间内的 4:30 应该命中")
	}
	if cronMinuteMatches("30 1-5 * * *", at(6, 30)) {
		t.Fatal("区间外的 6:30 不该命中")
	}
}

func TestCronWeekdayZeroAndSeven(t *testing.T) {
	sunday := time.Date(2026, 12, 20, 3, 0, 0, 0, time.Local) // 2026-12-20 是周日
	if sunday.Weekday() != time.Sunday {
		t.Fatalf("测试日期选错了：%v", sunday.Weekday())
	}
	if !cronMinuteMatches("0 3 * * 0", sunday) {
		t.Fatal("周字段写 0 应该命中周日")
	}
	if !cronMinuteMatches("0 3 * * 7", sunday) {
		t.Fatal("周字段写 7 也算周日，这不能漏")
	}
	monday := time.Date(2026, 12, 21, 3, 0, 0, 0, time.Local)
	if cronMinuteMatches("0 3 * * 0", monday) {
		t.Fatal("周一不该命中周日的周期")
	}
}

func TestCronRejectsUnsupported(t *testing.T) {
	// 英文缩写不认：认一半最坑人，用户以为配上了，实际永远不跑
	for _, bad := range []string{
		"0 3 * * MON", "0 3 * JAN *", "0 3 * *", "0 60 * * *", "0 3 * * 8",
		"a 3 * * *", "0 3 * * * *", "0 3-1 * * *",
	} {
		if _, ok := cronExprParsed(bad); ok {
			t.Fatalf("这个表达式应该被拒：%q", bad)
		}
	}
	okList := []string{"0 3 * * *", "*/10 * * * *", "0 3 * * 0", "0,30 1-5 * * *", "0 3 1 * *"}
	for _, good := range okList {
		if _, ok := cronExprParsed(good); !ok {
			t.Fatalf("这个表达式应该被认：%q", good)
		}
	}
}

// ---------- 保存前校验 ----------

func TestDBBackupPlanCheck(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{
		{ID: 1, Name: "local_db"},
		{ID: 2, Name: "cloud_db", External: true, Host: "1.2.3.4"},
	}
	cases := []struct {
		name, dbName, timing string
		keep                 int
		wantErr              bool
	}{
		{"正常", "local_db", "0 3 * * *", 7, false},
		{"库不存在", "nope", "0 3 * * *", 7, true},
		{"外部库不许碰", "cloud_db", "0 3 * * *", 7, true},
		{"周期乱写", "local_db", "每天三点", 7, true},
		{"周期是五段但不认", "local_db", "0 3 * * MON", 7, true},
		{"保留份数太大", "local_db", "0 3 * * *", 999, true},
		{"保留份数太小", "local_db", "0 3 * * *", 0, true},
	}
	for _, c := range cases {
		msg := dbBackupPlanCheck(c.dbName, c.timing, c.keep)
		if c.wantErr && msg == "" {
			t.Fatalf("%s：本该拒绝，却过了", c.name)
		}
		if !c.wantErr && msg != "" {
			t.Fatalf("%s：本该通过，却报了 %q", c.name, msg)
		}
	}
}

// ---------- 清理旧份数 ----------

func TestPruneDBBackupsOnlyTouchesOwnFiles(t *testing.T) {
	dir := t.TempDir()
	// 造 5 份自己的备份，时间从旧到新
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, "shop-2026120"+strconv.Itoa(i)+"-0300.sql")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Add(time.Duration(i-10) * time.Hour)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	// 别人的东西：另一个库的备份、用户自己扔进来的 SQL、一个说明文件
	must := []string{"blog-20261201-0300.sql", "shop-手动导出的版本.sql", "readme.txt"}
	for _, n := range must {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := pruneDBBackups(dir, "shop", 2)
	if err != nil {
		t.Fatalf("清理报错：%v", err)
	}
	if removed != 3 {
		t.Fatalf("5 份留 2 份，应该删 3 个，实际删了 %d", removed)
	}
	// 留下的必须是最近那两份
	entries, _ := os.ReadDir(dir)
	left := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "shop-2026") {
			left++
		}
	}
	if left != 2 {
		t.Fatalf("自己的备份应该剩 2 份，实际 %d", left)
	}
	// 别人的一个都不能少
	for _, n := range must {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatalf("%s 被误删了，这绝对不行", n)
		}
	}
}

// ---------- 真跑一次 ----------

// fakeDumpOK 让 mariadb-dump 假装成功，写出指定大小的文件。
func fakeDumpOK(t *testing.T, size int) {
	t.Helper()
	old := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		for _, a := range args {
			if strings.HasPrefix(a, "--result-file=") {
				p := strings.TrimPrefix(a, "--result-file=")
				body := make([]byte, size)
				for i := range body {
					body[i] = 'a'
				}
				// 真实 mariadb-dump 结尾会写一行 "-- Dump completed ..."，
				// 落盘校验就靠它判断"导完了没"。替身得照实模拟，不然测的是假的。
				const mark = "-- Dump completed\n"
				if size >= len(mark) {
					copy(body[size-len(mark):], mark)
				}
				if err := os.WriteFile(p, body, 0o600); err != nil {
					t.Errorf("测试里写 dump 文件失败：%v", err)
				}
			}
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = old })
}

func TestRunDBBackupWritesFileAndLedger(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop", Account: "shop", Password: "x"}}
	db.DBBackupPlans = []DBBackupPlan{
		{ID: 5, DBName: "shop", Timing: "0 3 * * *", Keep: 2, Enabled: 1},
	}
	fakeDumpOK(t, 4096)

	runDBBackup(5)

	if len(db.DBBackupPlans) != 1 {
		t.Fatal("计划不该被改动结构")
	}
	p := db.DBBackupPlans[0]
	if p.Runs != 1 || p.Fails != 0 {
		t.Fatalf("跑一次的账不对：runs=%d fails=%d", p.Runs, p.Fails)
	}
	if p.LastOK == "" || p.LastFile == "" {
		t.Fatalf("成功时间或文件名没记上：%+v", p)
	}
	if p.LastSize != 4096 {
		t.Fatalf("大小记错了：%d", p.LastSize)
	}
	got := filepath.Join(dbBackupDir("shop"), p.LastFile)
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("备份文件没落盘：%v", err)
	}
	if !strings.HasSuffix(p.LastFile, ".sql") || !strings.HasPrefix(p.LastFile, "shop-") {
		t.Fatalf("文件名不合规矩：%s", p.LastFile)
	}
}

func TestRunDBBackupPrunesToKeep(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}}
	db.DBBackupPlans = []DBBackupPlan{{ID: 5, DBName: "shop", Timing: "0 3 * * *", Keep: 2, Enabled: 1}}
	dir := dbBackupDir("shop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 先造 3 份旧的
	for i := 0; i < 3; i++ {
		p := filepath.Join(dir, "shop-2026120"+strconv.Itoa(i)+"-0300.sql")
		os.WriteFile(p, []byte("old"), 0o600)
		ts := time.Now().Add(-time.Duration(72-i) * time.Hour)
		os.Chtimes(p, ts, ts)
	}
	fakeDumpOK(t, 100)

	runDBBackup(5)

	entries, _ := os.ReadDir(dir)
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "shop-") && strings.HasSuffix(e.Name(), ".sql") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("留 2 份，跑完应该正好 2 份，实际 %d", n)
	}
}

func TestRunDBBackupFailureLeavesNoHalfFile(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}}
	db.DBBackupPlans = []DBBackupPlan{{ID: 5, DBName: "shop", Timing: "0 3 * * *", Keep: 7, Enabled: 1}}

	old := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 失败前先写一个半截文件，模拟 mysqldump 写了一部分就挂
		for _, a := range args {
			if strings.HasPrefix(a, "--result-file=") {
				os.WriteFile(strings.TrimPrefix(a, "--result-file="), []byte("half"), 0o600)
			}
		}
		return "", 1, nil
	}
	t.Cleanup(func() { runRootHook = old })

	runDBBackup(5)

	p := db.DBBackupPlans[0]
	if p.Fails != 1 || p.LastErr == "" {
		t.Fatalf("失败没记账：%+v", p)
	}
	entries, _ := os.ReadDir(dbBackupDir("shop"))
	if len(entries) != 0 {
		t.Fatalf("失败必须把半截图删干净，现在还剩 %d 个文件", len(entries))
	}
}

func TestRunDBBackupAutoDisableWhenDBGone(t *testing.T) {
	setupDBBak(t)
	// 计划还在，库被删了
	db.DBBackupPlans = []DBBackupPlan{{ID: 5, DBName: "shop", Timing: "0 3 * * *", Keep: 7, Enabled: 1}}

	runDBBackup(5)

	p := db.DBBackupPlans[0]
	if p.Enabled != 0 {
		t.Fatal("库都没了，计划必须自动停用，否则每分钟白跑一次")
	}
	if p.LastErr == "" || !strings.Contains(p.LastErr, "停用") {
		t.Fatalf("自动停用要说明白：%q", p.LastErr)
	}
}

// ---------- 到点挑人 ----------

func TestDueDBBackupPlans(t *testing.T) {
	setupDBBak(t)
	db.DBBackupPlans = []DBBackupPlan{
		{ID: 1, DBName: "a", Timing: "0 3 * * *", Keep: 7, Enabled: 1},
		{ID: 2, DBName: "b", Timing: "0 3 * * *", Keep: 7, Enabled: 0}, // 停用的不跑
		{ID: 3, DBName: "c", Timing: "30 4 * * *", Keep: 7, Enabled: 1},
	}
	ids := dueDBBackupPlans(time.Date(2026, 12, 19, 3, 0, 5, 0, time.Local))
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("3 点整只该跑 a，实际 %v", ids)
	}
	ids = dueDBBackupPlans(time.Date(2026, 12, 19, 4, 30, 0, 0, time.Local))
	if len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("4:30 只该跑 c，实际 %v", ids)
	}
}

// ---------- 接口 ----------

func dbbakCall(t *testing.T, fn func(http.ResponseWriter, *http.Request), method, body, id string) map[string]any {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, "/api/db-backups", rd)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	if id != "" {
		r.SetPathValue("id", id)
	}
	w := httptest.NewRecorder()
	fn(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON：%s", w.Body.String())
	}
	return out
}

func TestApiDBBackupsSaveSameDBKeepsOneRow(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}}

	out := dbbakCall(t, apiDBBackupsSave, "POST", `{"db_name":"shop","timing":"0 3 * * *","keep":5}`, "")
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("第一次保存该成功：%v", out)
	}
	// 同一个库再存一次，应该更新而不是多一条
	out = dbbakCall(t, apiDBBackupsSave, "POST", `{"db_name":"shop","timing":"0 4 * * *","keep":9}`, "")
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("第二次保存该成功：%v", out)
	}
	if len(db.DBBackupPlans) != 1 {
		t.Fatalf("一个库只能有一条计划，现在 %d 条", len(db.DBBackupPlans))
	}
	if db.DBBackupPlans[0].Timing != "0 4 * * *" || db.DBBackupPlans[0].Keep != 9 {
		t.Fatalf("更新没生效：%+v", db.DBBackupPlans[0])
	}
}

func TestApiDBBackupsSaveRejectsBadTiming(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}}
	out := dbbakCall(t, apiDBBackupsSave, "POST", `{"db_name":"shop","timing":"0 3 * * MON","keep":5}`, "")
	if code, _ := out["code"].(float64); code != codeBadParam {
		t.Fatalf("英文缩写必须被拒，实际 code=%v msg=%v", out["code"], out["msg"])
	}
	if len(db.DBBackupPlans) != 0 {
		t.Fatal("被拒的东西不许落台账")
	}
}

func TestApiDBBackupsDeleteKeepsFiles(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}}
	db.DBBackupPlans = []DBBackupPlan{{ID: 3, DBName: "shop", Timing: "0 3 * * *", Keep: 5, Enabled: 1}}
	dir := dbBackupDir("shop")
	os.MkdirAll(dir, 0o700)
	keepFile := filepath.Join(dir, "shop-20261219-0300.sql")
	os.WriteFile(keepFile, []byte("data"), 0o600)

	out := dbbakCall(t, apiDBBackupsDelete, "DELETE", "", "3")
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("删除该成功：%v", out)
	}
	if len(db.DBBackupPlans) != 0 {
		t.Fatal("计划没删掉")
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatal("删计划把备份文件也删了，这是灾难")
	}
}

func TestApiDBBackupsListShowsFilesAndCandidates(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}, {ID: 2, Name: "cloud", External: true, Host: "1.1.1.1"}}
	db.DBBackupPlans = []DBBackupPlan{{ID: 1, DBName: "shop", Timing: "0 3 * * *", Keep: 3, Enabled: 1}}
	dir := dbBackupDir("shop")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "shop-20261219-0300.sql"), []byte("12345"), 0o600)

	out := dbbakCall(t, apiDBBackupsList, "GET", "", "")
	data, _ := out["data"].(map[string]any)
	plans, _ := data["plans"].([]any)
	if len(plans) != 1 {
		t.Fatalf("列表少了一条：%v", data)
	}
	p0, _ := plans[0].(map[string]any)
	if p0["file_cnt"].(float64) != 1 || p0["dir_bytes"].(float64) != 5 {
		t.Fatalf("磁盘现状没算对：%v", p0)
	}
	if p0["db_exists"] != true {
		t.Fatal("库还在，db_exists 该是 true")
	}
	cands, _ := data["candidates"].([]any)
	if len(cands) != 1 {
		t.Fatalf("候选里只该有本机库，外部库不能出现：%v", cands)
	}
}

func TestApiDBBackupsFilesListsNewestFirst(t *testing.T) {
	setupDBBak(t)
	db.DBBackupPlans = []DBBackupPlan{{ID: 7, DBName: "shop", Timing: "0 3 * * *", Keep: 3, Enabled: 1}}
	dir := dbBackupDir("shop")
	os.MkdirAll(dir, 0o700)
	old := filepath.Join(dir, "shop-20261218-0300.sql")
	newer := filepath.Join(dir, "shop-20261219-0300.sql")
	os.WriteFile(old, []byte("a"), 0o600)
	os.WriteFile(newer, []byte("b"), 0o600)
	t1 := time.Now().Add(-24 * time.Hour)
	os.Chtimes(old, t1, t1)

	out := dbbakCall(t, apiDBBackupsFiles, "GET", "", "7")
	data, _ := out["data"].(map[string]any)
	items, _ := data["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("该有 2 份，实际 %v", items)
	}
	first, _ := items[0].(map[string]any)
	if first["name"] != "shop-20261219-0300.sql" {
		t.Fatalf("最新的必须排第一，实际 %v", first["name"])
	}
}

// 这条是防回归的钉子：storeGuard 中间件已经替 handler 拿了全局写锁，
// handler 里要是再拿一次，就是同一把不可重入的锁自锁，整个面板卡死。
// 本地真机验证时踩过这一脚，所以这里直接模拟"进门时锁已经被拿了"。
func TestDBBackupHandlersDontRelock(t *testing.T) {
	setupDBBak(t)
	db.Dbs = []Database{{ID: 1, Name: "shop"}}
	db.DBBackupPlans = []DBBackupPlan{{ID: 3, DBName: "shop", Timing: "0 3 * * *", Keep: 5, Enabled: 1}}

	cases := []struct {
		name   string
		fn     func(http.ResponseWriter, *http.Request)
		method string
		body   string
		id     string
	}{
		{"列表", apiDBBackupsList, "GET", "", ""},
		{"保存", apiDBBackupsSave, "POST", `{"db_name":"shop","timing":"0 3 * * *","keep":5}`, ""},
		{"删除", apiDBBackupsDelete, "DELETE", "", "3"},
		{"文件清单", apiDBBackupsFiles, "GET", "", "3"},
	}

	for _, c := range cases {
		storeMu.Lock()
		done := make(chan struct{})
		go func(fn func(http.ResponseWriter, *http.Request), method, body, id string) {
			defer close(done)
			var rd io.Reader
			if body != "" {
				rd = strings.NewReader(body)
			}
			r := httptest.NewRequest(method, "/api/db-backups", rd)
			r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
			if id != "" {
				r.SetPathValue("id", id)
			}
			fn(httptest.NewRecorder(), r)
		}(c.fn, c.method, c.body, c.id)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			storeMu.Unlock()
			t.Fatalf("%s 在已持锁时又去拿锁，自锁了——面板会整个卡死到这里", c.name)
		}
		storeMu.Unlock()
	}
}
