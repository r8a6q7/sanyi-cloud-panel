package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ===== 原 settings_lock_test.go =====
// 设置表以前是裸 map：保存设置在全局写锁里改，登录（锁外跑 bcrypt）、发信、镜像、
// 巡检读设置时不在锁里。两边撞上就是 concurrent map read and map write，
// Go 直接 abort 整个进程，recover 拦不住。以下测试钉死"谁都得走 settingGet/settingSet"。

// TestSettingsConcurrentAccessNoRace：读、整批读、写、落盘四路一起跑，-race 下必须干净。
func TestSettingsConcurrentAccessNoRace(t *testing.T) {
	testSite(t)
	db.Settings = map[string]string{"k": "v"}

	var readers, writers sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = settingGet("k")
					_ = settingSnapshot()["k"]
				}
			}
		}()
	}
	for i := 0; i < 2; i++ {
		writers.Add(1)
		go func(n int) {
			defer writers.Done()
			for j := 0; j < 200; j++ {
				settingSet("k", fmt.Sprintf("v%d-%d", n, j))
				settingUpdate(func(m map[string]string) { m["multi"] = "1" })
				db.save()
			}
		}(i)
	}
	writers.Wait() // 写够 400 轮就收工，读的随之停下；不靠"某个具体值出现"判断结束，那样会看运气卡死
	close(stop)
	readers.Wait()
}

// TestSettingHelpersHitDisk：改完落盘、重新读回来还是新的（走的是 save 的快照路径）。
func TestSettingHelpersHitDisk(t *testing.T) {
	dir := t.TempDir()
	oldPath := DBPath
	DBPath = filepath.Join(dir, "store.json")
	defer func() { DBPath = oldPath }()

	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	settingSet("panel_name", "亿晨云面板")
	settingSet("mirror_host", "10.0.0.9")
	db.save()

	raw, err := os.ReadFile(DBPath)
	if err != nil {
		t.Fatalf("数据文件没写出来：%v", err)
	}
	body := string(raw)
	if n := strings.Count(body, `"settings"`); n != 1 {
		t.Fatalf("落盘文件里 settings 字段出现 %d 次，只该有 1 次：\n%s", n, body)
	}
	if !strings.Contains(body, "亿晨云面板") {
		t.Fatalf("落盘文件里没有刚写进去的面板名：\n%s", body)
	}
	back := loadStore()
	if got := back.getSetting("panel_name"); got != "亿晨云面板" {
		t.Fatalf("读回来是 %q", got)
	}
	if got := back.getSetting("mirror_host"); got != "10.0.0.9" {
		t.Fatalf("读回来是 %q", got)
	}
}

// TestNoDirectSettingsMapAccess：谁都不许再直接摸 db.Settings，
// 只有 store.go 在加载阶段（还没并发）动它。这条是防回归的护栏——
// 以后新写一行 db.Settings[...] 就当场红，别等线上崩一次才知道。
func TestNoDirectSettingsMapAccess(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var bad []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "store.go" {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue // 注释里讲讲这张表存在哪儿不算违规
			}
			if strings.Contains(line, "db.Settings") || strings.Contains(line, ".Settings[") {
				bad = append(bad, fmt.Sprintf("%s:%d %s", name, i+1, strings.TrimSpace(line)))
			}
		}
	}
	if len(bad) > 0 {
		t.Fatalf("这些地方绕过了 settingGet/settingSet，直接用设置表（并发下会崩）：\n%s", strings.Join(bad, "\n"))
	}
}

// TestLoadStoreFirstSaveNoPanic：启动时 loadStore 自己在"还没挂到全局 db 上"就先落一次盘
// （首次密码标记、版本号迁移都在这时候写）。这里必须不崩——曾经这段拿的是全局快照，
// db 还是 nil，一开机就空指针，流水线的健康检查当场红。
func TestLoadStoreFirstSaveNoPanic(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldDB := DBPath, db
	defer func() { DBPath, db = oldPath, oldDB }()
	DBPath = filepath.Join(dir, "store.json")
	db = nil

	var got *Store
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("启动加载阶段落盘崩了：%v", r)
			}
		}()
		got = loadStore()
	}()
	if got == nil {
		t.Fatal("loadStore 没返回台账")
	}
	if _, err := os.Stat(DBPath); err != nil {
		t.Fatalf("启动时那次落盘没写出文件：%v", err)
	}
	back := loadStore()
	db = back // getSetting 读的是全局那张表，先把读回来的挂上再核对
	if got := back.getSetting("panel_version"); got != PanelVersion {
		t.Fatalf("版本号没写进去：%q", got)
	}
}

// ===== 原 settings_logs_test.go =====
// 设置页日志卡头上写的就是「最近 50 条」，接口以前把整本台账全塞给前端：
// 测试机攒到 183 条，这一张卡撑出十几屏，改个密码得先滚过一整墙日志。
// 这条测试守两件事：只给 50 条；最新的排最前。
func TestSettingsLogsCappedAndNewestFirst(t *testing.T) {
	guardStore(t, map[string]string{})
	for i := 1; i <= 120; i++ {
		db.logOp("admin", "测动作", fmt.Sprintf("第 %d 条", i))
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings/logs?type=operation", nil)
	rec := httptest.NewRecorder()
	apiSettingsLogs(rec, req)

	var resp struct {
		Data []OperationLog `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if len(resp.Data) != settingsLogRows {
		t.Fatalf("应有 %d 条，实际 %d 条", settingsLogRows, len(resp.Data))
	}
	if got := resp.Data[0].Detail; got != "第 120 条" {
		t.Fatalf("最新一条应排最前，实际第一行是 %q", got)
	}
	if got := resp.Data[len(resp.Data)-1].Detail; got != "第 71 条" {
		t.Fatalf("末尾应是第 71 条（120-50+1），实际 %q", got)
	}
}

// 登录日志走同一条路，也得截，也得新的在前。
func TestLoginLogsCappedAndNewestFirst(t *testing.T) {
	guardStore(t, map[string]string{})
	for i := 1; i <= 80; i++ {
		db.logLogin("admin", "1.2.3.4", "ok", fmt.Sprintf("第 %d 次", i))
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings/logs?type=login", nil)
	rec := httptest.NewRecorder()
	apiSettingsLogs(rec, req)

	var resp struct {
		Data []LoginLog `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if len(resp.Data) != settingsLogRows {
		t.Fatalf("应有 %d 条，实际 %d 条", settingsLogRows, len(resp.Data))
	}
	if got := resp.Data[0].Msg; got != "第 80 次" {
		t.Fatalf("最新一条应排最前，实际 %q", got)
	}
}

// 一条日志都没有时给 []，不能给 null —— 前端 rows.map() 遇 null 当场抛错。
func TestSettingsLogsEmptyIsArray(t *testing.T) {
	guardStore(t, map[string]string{})
	req := httptest.NewRequest(http.MethodGet, "/api/settings/logs?type=operation", nil)
	rec := httptest.NewRecorder()
	apiSettingsLogs(rec, req)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if string(m["data"]) != "[]" {
		t.Fatalf("空日志应输出 []，实际 %s", m["data"])
	}
}
