package main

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

	got := buildTodos(req)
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

	got := buildTodos(req)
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

	got := buildTodos(req)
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

	got := buildTodos(req)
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

	got := buildTodos(req)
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

	got := buildTodos(req)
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

	got := buildTodos(req)
	for _, it := range got {
		if it.Href == "/backup" || it.Href == "/settings" {
			t.Errorf("客户不该被指去 %s", it.Href)
		}
	}
}
