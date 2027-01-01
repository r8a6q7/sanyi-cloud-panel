package panel

// 首页「今天要做什么」的回归测试：口径是"不硬凑、按着急程度排、认不出时间就不提醒"。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 造一个管理员请求：台账里得有这个人，currentUser 才认。
func todoAdminReq(t *testing.T) *http.Request {
	t.Helper()
	guardStore(t, map[string]string{})
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	return withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
}

func TestTodoDefaultPasswordFirst(t *testing.T) {
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "1"
	db.Sites = []Site{{ID: 1, Name: "a"}}
	db.Certs = []SSLCert{{Domain: "a.com"}}

	got, _ := buildTodos(req)
	if len(got) == 0 {
		t.Fatal("还在用出厂密码，必须有一条待办")
	}
	if got[0].Href != "/settings" || got[0].Level != stError {
		t.Errorf("第一条应该是改密码（error /settings），实际 %q %q", got[0].Level, got[0].Href)
	}
}

func TestTodoNoSiteNoCertNoBackupNags(t *testing.T) {
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "0"

	got, _ := buildTodos(req)
	for _, it := range got {
		if strings.Contains(it.Title, "https") || strings.Contains(it.Title, "备份") {
			t.Errorf("一个站都没有时不该催证书/备份，却出现 %q", it.Title)
		}
	}
}

func TestTodoCertNag(t *testing.T) {
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "0"
	db.Sites = []Site{{ID: 1, Name: "a"}}
	db.Backups = []BackupItem{{ID: 1, Kind: "full", CreatedAt: time.Now().Format("2006-01-02 15:04")}}

	got, _ := buildTodos(req)
	found := false
	for _, it := range got {
		if it.Href == "/ssl" {
			found = true
		}
	}
	if !found {
		t.Error("有站没证书，应该催一次 https")
	}
}

func TestTodoBackupOld(t *testing.T) {
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "0"
	db.Sites = []Site{{ID: 1, Name: "a"}}
	db.Certs = []SSLCert{{Domain: "a.com"}}
	old := time.Now().AddDate(0, 0, -9).Format("2006-01-02 15:04")
	db.Backups = []BackupItem{{ID: 1, Kind: "full", CreatedAt: old}}

	got, _ := buildTodos(req)
	found := false
	for _, it := range got {
		if it.Href == "/backup" && strings.Contains(it.Title, "9 天前") {
			found = true
		}
	}
	if !found {
		t.Errorf("九天没备份应该提醒，实际 %+v", got)
	}
}

func TestTodoBackupRecentQuiet(t *testing.T) {
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "0"
	db.Sites = []Site{{ID: 1, Name: "a"}}
	db.Certs = []SSLCert{{Domain: "a.com"}}
	db.Backups = []BackupItem{{ID: 1, Kind: "full", CreatedAt: time.Now().Add(-2 * time.Hour).Format("2006-01-02 15:04")}}

	got, _ := buildTodos(req)
	for _, it := range got {
		if it.Href == "/backup" {
			t.Errorf("两小时前刚备份过，不该催：%q", it.Title)
		}
	}
}

func TestTodoOnlyFullBackupCounts(t *testing.T) {
	todoAdminReq(t)
	db.Settings["default_password_in_use"] = "0"
	db.Sites = []Site{{ID: 1, Name: "a"}}
	db.Certs = []SSLCert{{Domain: "a.com"}}
	// 只有自选包和单文件包：不算"整站备份做过"
	db.Backups = []BackupItem{
		{ID: 1, Kind: "selective", CreatedAt: time.Now().Format("2006-01-02 15:04")},
		{ID: 2, Kind: "path", CreatedAt: time.Now().Format("2006-01-02 15:04")},
	}

	if _, ok := daysSinceFullBackup(); ok {
		t.Error("没有整站包，不该算做过备份")
	}
}

func TestTodoMaxThree(t *testing.T) {
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "1"
	db.Sites = []Site{{ID: 1, Name: "a"}}

	got, _ := buildTodos(req)
	if len(got) > todoMax {
		t.Errorf("待办最多 %d 条，实际 %d", todoMax, len(got))
	}
}

func TestParseBackupTime(t *testing.T) {
	ok := []string{"2026-12-22 10:08:30", "2026-12-22 10:08", "2026-12-22T10:08:30+08:00", "2026-12-22"}
	for _, s := range ok {
		if _, good := parseBackupTime(s); !good {
			t.Errorf("%q 应该认得出来", s)
		}
	}
	bad := []string{"", "刚刚", "2026/12/22 10:08:30 上午"}
	for _, s := range bad {
		if _, good := parseBackupTime(s); good {
			t.Errorf("%q 不该认成时间（宁可少提醒，也别把三天前说成三年没备份）", s)
		}
	}
}

// 客户端角色不该看到系统层待办（告警/备份这类）。
func TestTodoClientSeesNothingSystem(t *testing.T) {
	guardStore(t, map[string]string{"default_password_in_use": "0"})
	db.Users = []User{{ID: 2, Username: "c1", Role: RoleClient}}
	db.Sites = []Site{{ID: 1, Name: "a", CustomerID: 9}}
	req := withSession(httptest.NewRequest(http.MethodGet, "/", nil), &Session{UID: 2, Username: "c1", Role: RoleClient})

	got, _ := buildTodos(req)
	for _, it := range got {
		if it.Href == "/backup" || it.Href == "/settings" {
			t.Errorf("客户不该被指去 %s", it.Href)
		}
	}
}

// ---------- 「先不管」：收起、到期自回、一键全放 ----------

// 造一台"有证书提醒"的面板：一个站、有一份整站备份（免得备份提醒混进来）。
func todoCertCase(t *testing.T) *http.Request {
	t.Helper()
	req := todoAdminReq(t)
	db.Settings["default_password_in_use"] = "0"
	db.Sites = []Site{{ID: 1, Name: "a"}}
	db.Backups = []BackupItem{{ID: 1, Kind: "full", CreatedAt: time.Now().Format("2006-01-02 15:04")}}
	return req
}

func keysOf(list []TodoItem) []string {
	out := make([]string, 0, len(list))
	for _, it := range list {
		out = append(out, it.Key)
	}
	return out
}

func TestTodoDismissHidesAndCounts(t *testing.T) {
	req := todoCertCase(t)
	before, _ := buildTodos(req)
	if len(before) == 0 {
		t.Fatal("这个场景该有提醒")
	}
	target := before[0]

	if _, ok := todoDismiss(target.Key, target.Level); !ok {
		t.Fatal("记不下来")
	}
	after, hidden := buildTodos(req)
	if hidden != 1 {
		t.Errorf("收起条数该是 1，实际 %d", hidden)
	}
	for _, it := range after {
		if it.Key == target.Key {
			t.Errorf("%q 说了先不管，不该还出现", target.Key)
		}
	}
}

// 收起来的东西不能从"事情本身"里消失：该有的判断还在，只是首页不显示。
func TestTodoDismissKeepsData(t *testing.T) {
	req := todoCertCase(t)
	all := allTodos(req)
	if len(all) == 0 {
		t.Fatal("前提不成立")
	}
	todoDismiss(all[0].Key, all[0].Level)
	if len(allTodos(req)) != len(all) {
		t.Error("allTodos 不该受「先不管」影响，数据得照算")
	}
}

func TestTodoDismissExpiresByitself(t *testing.T) {
	req := todoCertCase(t)
	it := allTodos(req)[0]
	// 手写一条"昨天到期"的记录，模拟日子过去了
	y := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	db.setSetting(todoDismissSetting, `{"`+it.Key+`":"`+y+`"}`)

	got, hidden := buildTodos(req)
	if hidden != 0 {
		t.Errorf("过期了就不该再算收起，实际 %d", hidden)
	}
	found := false
	for _, g := range got {
		if g.Key == it.Key {
			found = true
		}
	}
	if !found {
		t.Errorf("%q 到期了该自己回来，却没出现", it.Key)
	}
}

func TestTodoDismissRestoreAll(t *testing.T) {
	req := todoCertCase(t)
	it := allTodos(req)[0]
	todoDismiss(it.Key, it.Level)
	if _, hidden := buildTodos(req); hidden == 0 {
		t.Fatal("收起来没生效")
	}
	todoRestoreAll()
	_, hidden := buildTodos(req)
	if hidden != 0 {
		t.Errorf("全放出来之后不该还有收起的，实际 %d", hidden)
	}
	if db.getSetting(todoDismissSetting) != "" {
		t.Error("台账该清干净")
	}
}

// 会出事的只压一天，该做没做的压一周：压太久等于把提示关了。
func TestTodoSnoozeDays(t *testing.T) {
	if d := todoSnoozeDays(stError); d != 1 {
		t.Errorf("红档该压 1 天，实际 %d", d)
	}
	if d := todoSnoozeDays(stWarn); d != 7 {
		t.Errorf("黄档该压 7 天，实际 %d", d)
	}
	if d := todoSnoozeDays("tip"); d != 7 {
		t.Errorf("蓝档该压 7 天，实际 %d", d)
	}
}

// 台账里被人手工改坏，不能让首页起不来。
func TestTodoDismissBrokenSetting(t *testing.T) {
	req := todoCertCase(t)
	db.setSetting(todoDismissSetting, "{这不是JSON")
	if _, hidden := buildTodos(req); hidden != 0 {
		t.Errorf("脏数据该当没有，实际收起 %d", hidden)
	}
}

// 空 key 不许记账（否则一次误点就能把一条空提示写进台账）。
func TestTodoDismissEmptyKey(t *testing.T) {
	todoAdminReq(t)
	if _, ok := todoDismiss("   ", stWarn); ok {
		t.Error("空 key 不该记下来")
	}
	if db.getSetting(todoDismissSetting) != "" {
		t.Error("空 key 不该动台账")
	}
}
