package panel

// 存储总览与总量上限的测试。盯三件事：
//   1. 统计数得准（子目录算进去、软链接不算、读不了的目录不炸）
//   2. 超上限只删最老的、至少留一份、只删自家文件、台账跟着走
//   3. handler 不许自己拿锁（上次自锁的坑，换个文件也不能再犯）

import (
	"context"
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

func setupStorage(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldData, oldDB := DataDir, db
	oldSisoLog := sisoLogRoot
	DataDir = dir
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 两类日志目录必须重定向到临时目录：留真机路径的话，测试读的是系统上真实日志，
	// 合计字节数随机器状态变，这条测试就永远说不清"3072 才算对"。
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(dir, "wwwlogs"))
	sisoLogRoot = filepath.Join(dir, "sites-log")
	invalidateStorageCache()
	t.Cleanup(func() {
		DataDir, db, sisoLogRoot = oldData, oldDB, oldSisoLog
		invalidateStorageCache()
	})
}

// mkfile 造一个指定大小的文件。
func mkfile(t *testing.T, path string, size int, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		_ = os.Chtimes(path, mod, mod)
	}
}

// ---------- 统计 ----------

func TestDirUsageCountsNested(t *testing.T) {
	setupStorage(t)
	root := filepath.Join(DataDir, "backups")
	mkfile(t, filepath.Join(root, "a.tar.gz"), 100, time.Time{})
	mkfile(t, filepath.Join(root, "sub", "b.tar.gz"), 200, time.Time{})
	mkfile(t, filepath.Join(root, "sub", "deep", "c.sql"), 300, time.Time{})

	n, b := dirUsage(root)
	if n != 3 || b != 600 {
		t.Fatalf("要数到 3 个文件 600 字节，实际 %d 个 %d 字节", n, b)
	}

	// 软链接不能跟：跟了就可能把整台机器数一遍
	if err := os.Symlink("/", filepath.Join(root, "rootlink")); err == nil {
		n2, b2 := dirUsage(root)
		if n2 != 3 || b2 != 600 {
			t.Fatalf("软链接被算进去了：%d 个 %d 字节", n2, b2)
		}
	}
}

func TestDirUsageMissingDir(t *testing.T) {
	setupStorage(t)
	// 目录还不存在时不能报错，返回 0 即可——新装的机器上四个目录可能一个都还没建
	n, b := dirUsage(filepath.Join(DataDir, "nope"))
	if n != 0 || b != 0 {
		t.Fatalf("不存在的目录应该返回 0/0，实际 %d/%d", n, b)
	}
}

// ---------- 上限解析 ----------

func TestCapLimitMB(t *testing.T) {
	setupStorage(t)
	// 没设过 → 默认
	if got := capLimitMB(setCapSiteMB, 2048); got != 2048 {
		t.Fatalf("没设过要用默认 2048，实际 %d", got)
	}
	// 明确 0 → 不限，不能被默认值盖掉
	db.Settings[setCapSiteMB] = "0"
	if got := capLimitMB(setCapSiteMB, 2048); got != 0 {
		t.Fatalf("填 0 应该是不限，实际 %d", got)
	}
	// 乱填 → 回默认
	db.Settings[setCapSiteMB] = "abc"
	if got := capLimitMB(setCapSiteMB, 2048); got != 2048 {
		t.Fatalf("乱填要回默认，实际 %d", got)
	}
	// 负数 → 回默认
	db.Settings[setCapSiteMB] = "-5"
	if got := capLimitMB(setCapSiteMB, 2048); got != 2048 {
		t.Fatalf("负数要回默认，实际 %d", got)
	}
	// 超天量 → 封顶
	db.Settings[setCapSiteMB] = "999999999"
	if got := capLimitMB(setCapSiteMB, 2048); got != capMaxMB {
		t.Fatalf("超上限要封到 %d，实际 %d", capMaxMB, got)
	}
	if capLimitBytes(setCapSiteMB+"x", 0) != 0 {
		t.Fatal("上限 0 要换算出 0 字节（不限）")
	}
}

// ---------- 整站备份按上限清 ----------

func TestPruneSiteBackupsTo(t *testing.T) {
	setupStorage(t)
	bd := backupsDir()
	base := time.Date(2026, 12, 19, 3, 0, 0, 0, time.Local)
	names := []string{"backup-20261217-030000.tar.gz", "backup-20261218-030000.tar.gz", "backup-20261219-030000.tar.gz"}
	for i, n := range names {
		mkfile(t, filepath.Join(bd, n), 1000, base.Add(time.Duration(i)*24*time.Hour))
		db.Backups = append(db.Backups, BackupItem{
			ID: i + 1, Filename: n, Size: 1000,
			CreatedAt: base.Add(time.Duration(i) * 24 * time.Hour).Format("2006-01-02 15:04:05"),
		})
	}
	// 目录里再塞一个台账不认的包：它不是面板做的，绝不能删
	mkfile(t, filepath.Join(bd, "手工放的.tar.gz"), 5000, base)

	// 上限 2500 字节 → 只能留 2 份（2000），删掉最老的 1 份
	rm, freed := pruneSiteBackupsTo(2500)
	if rm != 1 || freed != 1000 {
		t.Fatalf("应该删 1 个 1000 字节，实际 %d 个 %d 字节", rm, freed)
	}
	if _, err := os.Stat(filepath.Join(bd, names[0])); !os.IsNotExist(err) {
		t.Fatal("最老的那份应该被删掉")
	}
	if _, err := os.Stat(filepath.Join(bd, names[2])); err != nil {
		t.Fatal("最新的那份绝不能删")
	}
	if _, err := os.Stat(filepath.Join(bd, "手工放的.tar.gz")); err != nil {
		t.Fatal("台账不认的包不许碰")
	}
	if len(db.Backups) != 2 {
		t.Fatalf("台账要跟着删到 2 条，实际 %d 条", len(db.Backups))
	}
	for _, b := range db.Backups {
		if b.Filename == names[0] {
			t.Fatal("台账里还留着已经删掉的那条（会变成幽灵条目）")
		}
	}

	// 上限比单份还小：也至少留一份，不能删空
	rm2, _ := pruneSiteBackupsTo(1)
	if rm2 != 1 {
		t.Fatalf("应该只再删 1 个（留一份），实际 %d", rm2)
	}
	if len(db.Backups) != 1 {
		t.Fatalf("必须留最新一份，台账剩 %d 条", len(db.Backups))
	}

	// 不限（0）时一个都不动
	before := len(db.Backups)
	if rm3, _ := pruneSiteBackupsTo(0); rm3 != 0 || len(db.Backups) != before {
		t.Fatal("上限 0 表示不限，不许删")
	}
}

func TestPruneSiteBackupsTotMissingFile(t *testing.T) {
	setupStorage(t)
	// 台账里有、磁盘上没了的条目：不算进总大小，也不当场报错（孤儿有专门的地方清）
	db.Backups = []BackupItem{
		{ID: 1, Filename: "gone.tar.gz", Size: 999999, CreatedAt: "2026-12-01 00:00:00"},
		{ID: 2, Filename: "here.tar.gz", Size: 100, CreatedAt: "2026-12-02 00:00:00"},
	}
	mkfile(t, filepath.Join(backupsDir(), "here.tar.gz"), 100, time.Time{})
	rm, freed := pruneSiteBackupsTo(50)
	if rm != 0 || freed != 0 {
		t.Fatalf("只剩一份时必须留着，实际删了 %d 个", rm)
	}
	if len(db.Backups) != 2 {
		t.Fatal("不该动台账")
	}
}

// ---------- 数据库导出按上限清（跨库，每库留一份） ----------

func TestPruneDBBackupsTo(t *testing.T) {
	setupStorage(t)
	base := time.Date(2026, 12, 19, 3, 0, 0, 0, time.Local)
	// 大库 shop 三份，每份 1000
	for i, n := range []string{"shop-20261217-0300.sql", "shop-20261218-0300.sql", "shop-20261219-0300.sql"} {
		mkfile(t, filepath.Join(dbBackupDir("shop"), n), 1000, base.Add(time.Duration(i)*24*time.Hour))
	}
	// 小库 blog 只有一份，400 字节
	mkfile(t, filepath.Join(dbBackupDir("blog"), "blog-20261219-0300.sql"), 400, base)
	// blog 目录里用户手工塞的：不碰
	mkfile(t, filepath.Join(dbBackupDir("blog"), "blog-手动导出的版本.sql"), 5000, base)

	// 总 3400，上限 1500：得删到 1500 以下
	rm, freed := pruneDBBackupsTo(1500)
	if rm == 0 {
		t.Fatal("超了上限应该动手删")
	}
	if freed <= 0 {
		t.Fatal("删了就得报出腾了多少")
	}
	// blog 只剩一份，不许删
	if _, err := os.Stat(filepath.Join(dbBackupDir("blog"), "blog-20261219-0300.sql")); err != nil {
		t.Fatal("blog 只有一份，不能删——不然那个库等于没备份")
	}
	if _, err := os.Stat(filepath.Join(dbBackupDir("blog"), "blog-手动导出的版本.sql")); err != nil {
		t.Fatal("用户手工放的 SQL 不许碰")
	}
	// shop 最老的那份应该先走
	if _, err := os.Stat(filepath.Join(dbBackupDir("shop"), "shop-20261217-0300.sql")); !os.IsNotExist(err) {
		t.Fatal("shop 最老的一份应该先被删")
	}
	// 最新的一份必须还在
	if _, err := os.Stat(filepath.Join(dbBackupDir("shop"), "shop-20261219-0300.sql")); err != nil {
		t.Fatal("最新的那份不许删")
	}
}

func TestPruneDBBackupsToKeepsOneEach(t *testing.T) {
	setupStorage(t)
	base := time.Date(2026, 12, 19, 3, 0, 0, 0, time.Local)
	// 两个库各一份，总共就已经超过上限：一份都不能删，宁可超着
	mkfile(t, filepath.Join(dbBackupDir("a"), "a-20261219-0300.sql"), 1000, base)
	mkfile(t, filepath.Join(dbBackupDir("b"), "b-20261219-0300.sql"), 1000, base)
	rm, _ := pruneDBBackupsTo(10)
	if rm != 0 {
		t.Fatalf("每个库只剩一份时不许再删，实际删了 %d 个", rm)
	}
}

// ---------- 接口 ----------

func apiCall(t *testing.T, fn func(http.ResponseWriter, *http.Request), method, body string, path map[string]string) map[string]any {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, "/api/storage", rd)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	for k, v := range path {
		r.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	fn(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON：%s", w.Body.String())
	}
	return out
}

func TestAPIStorageGet(t *testing.T) {
	setupStorage(t)
	mkfile(t, filepath.Join(backupsDir(), "backup-20261219-030000.tar.gz"), 2048, time.Time{})
	mkfile(t, filepath.Join(dbBackupDir("shop"), "shop-20261219-0300.sql"), 1024, time.Time{})

	out := apiCall(t, apiStorageGet, "GET", "", nil)
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("应该成功，实际 %v", out)
	}
	data, _ := out["data"].(map[string]any)
	areas, _ := data["areas"].([]any)
	if len(areas) != 6 {
		t.Fatalf("要返回六类，实际 %d 类", len(areas))
	}
	// 六类缺一个都算错：只数个数不够，future 加一类忘了改断言就又漏过去
	want := map[string]bool{"site": false, "db": false, "dbsite": false, "trash": false, "logs": false, "phplogs": false}
	var siteBytes, dbBytes float64
	for _, a := range areas {
		m := a.(map[string]any)
		k, _ := m["key"].(string)
		if _, ok := want[k]; ok {
			want[k] = true
		}
		switch k {
		case "site":
			siteBytes, _ = m["bytes"].(float64)
		case "db":
			dbBytes, _ = m["bytes"].(float64)
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("六类里少了 %q", k)
		}
	}
	if siteBytes != 2048 || dbBytes != 1024 {
		t.Fatalf("两类的字节数不对：整站 %v、数据库 %v", siteBytes, dbBytes)
	}
	if total, _ := data["total"].(float64); total != 3072 {
		t.Fatalf("合计应该是 3072，实际 %v", total)
	}
	if _, ok := data["cap_site_mb"]; !ok {
		t.Fatal("要把当前上限一并带回来，页面才知道输入框填什么")
	}
}

func TestAPIStorageCapSaveRejectsBad(t *testing.T) {
	setupStorage(t)
	out := apiCall(t, apiStorageCapSave, "POST", `{"site_mb":"abc","db_mb":"512"}`, nil)
	if code, _ := out["code"].(float64); code != float64(codeBadParam) {
		t.Fatalf("乱填应该回 %d，实际 %v", codeBadParam, out["code"])
	}
	out = apiCall(t, apiStorageCapSave, "POST", `{"site_mb":"-1","db_mb":"512"}`, nil)
	if code, _ := out["code"].(float64); code != float64(codeBadParam) {
		t.Fatalf("负数应该回 %d，实际 %v", codeBadParam, out["code"])
	}
}

func TestAPIStorageCapSaveAppliesImmediately(t *testing.T) {
	setupStorage(t)
	base := time.Date(2026, 12, 19, 3, 0, 0, 0, time.Local)
	for i, n := range []string{"backup-20261218-030000.tar.gz", "backup-20261219-030000.tar.gz"} {
		mkfile(t, filepath.Join(backupsDir(), n), 600*1024, base.Add(time.Duration(i)*24*time.Hour))
		db.Backups = append(db.Backups, BackupItem{
			ID: i + 1, Filename: n, Size: 600 * 1024,
			CreatedAt: base.Add(time.Duration(i) * 24 * time.Hour).Format("2006-01-02 15:04:05"),
		})
	}
	// 设成 1MB：两份共 1.2MB，要当场删掉最老的一份
	out := apiCall(t, apiStorageCapSave, "POST", `{"site_mb":"1","db_mb":"512"}`, nil)
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("应该成功：%v", out)
	}
	data, _ := out["data"].(map[string]any)
	if n, _ := data["removed"].(float64); n != 1 {
		t.Fatalf("改小了要立刻见效，应该删 1 个，实际 %v", data["removed"])
	}
	if len(db.Backups) != 1 {
		t.Fatalf("台账要剩 1 条，实际 %d", len(db.Backups))
	}
}

// 这一条是测试机真机上抓回来的：curl 传数字 {"site_mb":5}，
// strVal 只认字符串，读到空 → 当成"没填"→ 把上限删回默认，
// 接口还回"上限存下了"。客户端传数字是最常见的情况，必须认。
func TestAPIStorageCapAcceptsNumberType(t *testing.T) {
	setupStorage(t)
	out := apiCall(t, apiStorageCapSave, "POST", `{"site_mb":5,"db_mb":64}`, nil)
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("传数字应该成功：%v", out)
	}
	if v := db.Settings[setCapSiteMB]; v != "5" {
		t.Fatalf("整站上限应该存成 5，实际 %q", v)
	}
	if v := db.Settings[setCapDBMB]; v != "64" {
		t.Fatalf("数据库上限应该存成 64，实际 %q", v)
	}
	data, _ := out["data"].(map[string]any)
	if n, _ := data["site_mb"].(float64); n != 5 {
		t.Fatalf("回显应该是生效后的 5，实际 %v", data["site_mb"])
	}
}

// 没传的字段一个字都不许动。传一半是最容易发生的事：页面只改了一个框。
func TestAPIStorageCapAbsentFieldKeepsOld(t *testing.T) {
	setupStorage(t)
	db.Settings[setCapSiteMB] = "123"
	db.Settings[setCapDBMB] = "45"
	out := apiCall(t, apiStorageCapSave, "POST", `{"site_mb":7}`, nil)
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("应该成功：%v", out)
	}
	if v := db.Settings[setCapSiteMB]; v != "7" {
		t.Fatalf("传了的要改：%q", v)
	}
	if v := db.Settings[setCapDBMB]; v != "45" {
		t.Fatalf("没传的不许动，实际 %q", v)
	}
}

// 传空串是"回默认"，跟"没传"不是一回事。
func TestAPIStorageCapEmptyStringResetsDefault(t *testing.T) {
	setupStorage(t)
	db.Settings[setCapSiteMB] = "123"
	out := apiCall(t, apiStorageCapSave, "POST", `{"site_mb":"","db_mb":"512"}`, nil)
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("应该成功：%v", out)
	}
	if _, ok := db.Settings[setCapSiteMB]; ok {
		t.Fatalf("空串应该回默认（删掉设置项），实际还留着 %q", db.Settings[setCapSiteMB])
	}
	data, _ := out["data"].(map[string]any)
	if n, _ := data["site_mb"].(float64); n != float64(capSiteDefaultMB) {
		t.Fatalf("回显应该是默认 %d，实际 %v", capSiteDefaultMB, data["site_mb"])
	}
}

// 小数、负数、布尔、乱七八糟的字符串，一律拒绝，不许存。
func TestAPIStorageCapRejectsWeird(t *testing.T) {
	for _, body := range []string{
		`{"site_mb":1.5}`,
		`{"site_mb":-3}`,
		`{"site_mb":true}`,
		`{"site_mb":"abc"}`,
		`{"site_mb":[1]}`,
	} {
		setupStorage(t)
		out := apiCall(t, apiStorageCapSave, "POST", body, nil)
		if code, _ := out["code"].(float64); code != float64(codeBadParam) {
			t.Fatalf("%s 应该回 %d，实际 %v", body, codeBadParam, out)
		}
		if _, ok := db.Settings[setCapSiteMB]; ok {
			t.Fatalf("%s 不许写进设置", body)
		}
	}
}

func TestAPIStorageCapNumberTooBig(t *testing.T) {
	setupStorage(t)
	out := apiCall(t, apiStorageCapSave, "POST", `{"site_mb":999999999}`, nil)
	if code, _ := out["code"].(float64); code != float64(codeBadParam) {
		t.Fatalf("超过 1TB 要拒：%v", out)
	}
}

func TestAPIStorageCleanNothingToDo(t *testing.T) {
	setupStorage(t)
	out := apiCall(t, apiStorageClean, "POST", `{"key":"all"}`, nil)
	if code, _ := out["code"].(float64); code != 0 {
		t.Fatalf("没超上限也该正常返回：%v", out)
	}
	data, _ := out["data"].(map[string]any)
	if n, _ := data["removed"].(float64); n != 0 {
		t.Fatalf("没超上限不许删东西，实际删了 %v", data["removed"])
	}
	// key 写错要挡住
	out = apiCall(t, apiStorageClean, "POST", `{"key":"what"}`, nil)
	if code, _ := out["code"].(float64); code != float64(codeBadParam) {
		t.Fatalf("类别不认识应该回 %d", codeBadParam)
	}
}

// 这三个 handler 在中间件里已经持了写锁/读锁，内部一个字都不许再拿锁。
func TestStorageHandlersDontRelock(t *testing.T) {
	setupStorage(t)
	cases := []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
		meth string
		body string
	}{
		{"总览", apiStorageGet, "GET", ""},
		{"存上限", apiStorageCapSave, "POST", `{"site_mb":"100","db_mb":"50"}`},
		{"清一次", apiStorageClean, "POST", `{"key":"all"}`},
	}
	for _, c := range cases {
		storeMu.Lock()
		done := make(chan struct{})
		go func(fn func(http.ResponseWriter, *http.Request), meth, body string) {
			defer close(done)
			var rd io.Reader
			if body != "" {
				rd = strings.NewReader(body)
			}
			r := httptest.NewRequest(meth, "/api/storage", rd)
			r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
			fn(httptest.NewRecorder(), r)
		}(c.fn, c.meth, c.body)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			storeMu.Unlock()
			t.Fatalf("%s 自己在 handler 里又拿锁了，会自锁卡死整个面板", c.name)
		}
		storeMu.Unlock()
	}
}

// ---------- 数据库异地 ----------

func TestDBMirrorNameRejectsInjection(t *testing.T) {
	for _, bad := range []string{"", "a b", "a'b", "a;rm -rf /", "../x", "a$(id)", "中文库"} {
		if dbMirrorNameRe.MatchString(bad) {
			t.Fatalf("这个库名必须拒掉：%q", bad)
		}
	}
	for _, ok := range []string{"shop", "shop_db", "wp-1", "a1"} {
		if !dbMirrorNameRe.MatchString(ok) {
			t.Fatalf("这个库名应该放过：%q", ok)
		}
	}
}

func TestDBMirrorPushDirAndPrune(t *testing.T) {
	setupStorage(t)
	mirror := filepath.Join(DataDir, "mirror")
	src := filepath.Join(dbBackupDir("shop"), "shop-20261219-0300.sql")
	mkfile(t, src, 1234, time.Time{})

	cfg := mirrorCfg{Mode: mirrorModeDir, Dir: mirror, Keep: 2}
	if err := dbBackupMirrorPush(cfg, src, "shop", 2); err != nil {
		t.Fatalf("推送到目录失败：%v", err)
	}
	dst := filepath.Join(mirror, "dbbackups", "shop", "shop-20261219-0300.sql")
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("异地没有这个文件：%v", err)
	}
	if fi.Size() != 1234 {
		t.Fatalf("异地大小对不上：%d", fi.Size())
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("库里是客户数据，权限要 0600，实际 %v", fi.Mode().Perm())
	}

	// 再送三份，只留最近 2 份
	base := time.Date(2026, 12, 19, 4, 0, 0, 0, time.Local)
	for i := 0; i < 3; i++ {
		n := "shop-20261219-040" + itoa(i) + ".sql"
		p := filepath.Join(dbBackupDir("shop"), n)
		mkfile(t, p, 100, base.Add(time.Duration(i)*time.Minute))
		if err := dbBackupMirrorPush(cfg, p, "shop", 2); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(mirror, "dbbackups", "shop"))
	var sqls []string
	for _, e := range ents {
		sqls = append(sqls, e.Name())
	}
	if len(sqls) != 2 {
		t.Fatalf("异地只该留 2 份，实际 %d 份：%v", len(sqls), sqls)
	}
	// 没留下 .part 半截文件
	for _, n := range sqls {
		if strings.HasSuffix(n, ".part") {
			t.Fatalf("留下了半截文件：%s", n)
		}
	}
	// 用户手工放在异地目录的 SQL 不许被清
	foreign := filepath.Join(mirror, "dbbackups", "shop", "shop-别人给我的.sql")
	mkfile(t, foreign, 10, time.Time{})
	if err := dbBackupMirrorPush(cfg, src, "shop", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("不是面板生成的 SQL 不许删")
	}
}

func TestDBMirrorPushDirMissingTarget(t *testing.T) {
	setupStorage(t)
	src := filepath.Join(dbBackupDir("shop"), "shop-20261219-0300.sql")
	mkfile(t, src, 10, time.Time{})
	// 目标目录不存在时要自己建出来（U 盘挂载点这类常见）
	cfg := mirrorCfg{Mode: mirrorModeDir, Dir: filepath.Join(DataDir, "newdisk", "bk"), Keep: 3}
	if err := dbBackupMirrorPush(cfg, src, "shop", 3); err != nil {
		t.Fatalf("目标目录不存在应该自己建：%v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, "dbbackups", "shop", "shop-20261219-0300.sql")); err != nil {
		t.Fatal("文件没落到新建的目录里")
	}
}

func TestDBMirrorOffIsNoop(t *testing.T) {
	setupStorage(t)
	src := filepath.Join(dbBackupDir("shop"), "shop-20261219-0300.sql")
	mkfile(t, src, 10, time.Time{})
	if err := dbBackupMirrorPush(mirrorCfg{Mode: mirrorModeOff}, src, "shop", 7); err != nil {
		t.Fatalf("没开异地时不该报错：%v", err)
	}
}
