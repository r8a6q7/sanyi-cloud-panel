package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// 登出以后，手里攥着旧 Cookie 的人还能不能接着用？
// 这个要是能，那"登出"就是骗人的——公共电脑、共享浏览器上会出事。

func withTestDBPath(t *testing.T, fn func()) {
	t.Helper()
	oldPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldPath }()
	fn()
}

func TestLogoutKillsServerSideSession(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			u := mkUser(1, "admin", RoleAdmin)
			db.Users = []User{u}
			db.Settings["multi_user_enabled"] = "1"

			// 登录态：照真实签名流程造一份 Cookie
			r := reqAs(t, u)
			if readSession(r) == nil {
				t.Fatal("前置条件不成立：这份 Cookie 本来就是无效的")
			}

			// 点登出
			w := httptest.NewRecorder()
			handleLogout(w, r)

			// 1) 服务端令牌必须换掉
			if db.Users[0].SessToken == u.SessToken {
				t.Fatal("登出后服务端令牌没变，旧 Cookie 还能用满 12 小时")
			}
			// 2) 同一份旧 Cookie 必须当场失认
			if s := readSession(r); s != nil {
				t.Fatalf("登出后旧 Cookie 仍然有效（身份=%s），等于假登出", s.Username)
			}
			// 3) 浏览器这份 Cookie 也要被清掉
			setCookies := w.Result().Cookies()
			cleared := false
			for _, c := range setCookies {
				if c.Name == sessionCookie && c.MaxAge < 0 {
					cleared = true
				}
			}
			if !cleared {
				t.Fatal("没有下发清 Cookie 的指令，浏览器里那份还留着")
			}
		})
	})
}

func TestLogoutWithoutSessionIsHarmless(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			u := mkUser(1, "admin", RoleAdmin)
			db.Users = []User{u}

			// 没登录就点登出：不许崩，也不许把谁踢下线
			r := httptest.NewRequest("GET", "/logout", nil)
			w := httptest.NewRecorder()
			handleLogout(w, r)

			if db.Users[0].SessToken != u.SessToken {
				t.Fatal("匿名访问 /logout 竟然改掉了别人的令牌")
			}
			if w.Code != http.StatusFound {
				t.Fatalf("匿名登出应正常跳转，实际 %d", w.Code)
			}
		})
	})
}

func TestUsersUpdateRejectsSiteIDsInsteadOfPretending(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			admin := mkUser(1, "admin", RoleAdmin)
			site := mkUser(2, "siteuser", RoleSite)
			db.Users = []User{admin, site}
			db.Settings["multi_user_enabled"] = "1"
			db.Sites = []Site{mkSite(28, 0, "mine")}

			body := `{"site_ids":[28]}`
			r := httptest.NewRequest("PUT", "/api/users/2", strings.NewReader(body))
			r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{
				UID: admin.ID, Username: admin.Username, Role: admin.Role, Token: admin.SessToken,
			}))
			r.SetPathValue("id", "2")
			w := httptest.NewRecorder()
			apiUsersUpdate(w, r)

			var resp struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("返回不是 JSON：%s", w.Body.String())
			}
			if resp.Code == 0 {
				t.Fatal("传 site_ids 却回了成功，这就是假装分配成功了")
			}
			if !strings.Contains(resp.Msg, "归谁管") {
				t.Fatalf("提示没告诉他去哪改，实际：%s", resp.Msg)
			}
			// 而且不能顺手把站点改了
			if db.Sites[0].OwnerID != 0 {
				t.Fatal("被拒绝的请求却把站点归属改掉了")
			}
		})
	})
}
