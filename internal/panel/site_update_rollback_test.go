package panel

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 只改备注、只改归属这种台账字段，不该去碰 nginx。
// 以前是全量重发一遍配置：nginx 那边一时出错（端口被占、证书文件没了），
// 用户改个备注也会收到一堆看不懂的报错，备注还存不进去。
func TestSiteUpdateRemarkOnlySkipsNginx(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "web1")
		s.Port = 80
		s.Remark = "老备注"
		db.Sites = []Site{s}

		calls := 0
		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			calls++
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"remark":"新备注"}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("只改备注就失败了：%s", w.Body.String())
		}
		if db.Sites[0].Remark != "新备注" {
			t.Fatalf("备注没写进去：%q", db.Sites[0].Remark)
		}
		if calls != 0 {
			t.Fatalf("只改备注却调了 %d 次系统命令，不该碰 nginx", calls)
		}
	})
}

// 改端口前就要拦：面板自己占着的端口当场上报，而且台账里不能留下新端口。
// 以前是先写内存、再发布、失败直接返回，内存里已经是新端口了，
// 页面显示 8888、nginx 里还是老的 8083，两边对不上。
func TestSiteUpdatePortBlockedKeepsLedger(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "web1")
		s.Port = 80
		db.Sites = []Site{s}

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		body := `{"port":` + itoa(Port) + `}`
		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":1`) {
			t.Fatalf("用面板自己的端口竟然没拦住：%s", w.Body.String())
		}
		if db.Sites[0].Port != 80 {
			t.Fatalf("被拦住后台账还是被改了：%d", db.Sites[0].Port)
		}
	})
}

// 端口合法但发布失败：内存里的端口必须退回原值，不然页面和现实彻底脱节。
func TestSiteUpdatePublishFailRollsBack(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "web1")
		s.Port = 80
		db.Sites = []Site{s}

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "permission denied", 1, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"port":8085}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":1`) {
			t.Fatalf("发布失败却报成功：%s", w.Body.String())
		}
		if db.Sites[0].Port != 80 {
			t.Fatalf("发布失败后台账留着新端口 %d，页面会和 nginx 对不上", db.Sites[0].Port)
		}
	})
}
