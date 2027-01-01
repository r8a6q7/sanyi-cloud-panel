package panel

// handler 与外层全局锁的关系，之前只在"改站点"上踩过一次（PUT 自锁，整站排队），
// 后来又埋了四处一模一样的：加账号、多人使用开关、客户邮件开关、邮件接口读。
// 这一组测试专门在"外层已经拿着全局写锁"的环境里调这些 handler：
// 只要谁再自己 storeMu.Lock()/RLock()，就会卡在这条 5 秒超时上。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// callUnderWriteLock 模拟 storeGuard：先拿住全局写锁，再调 handler。
// 正常情况毫秒级返回；返回 nil 表示卡住了（锁重入）。
func callUnderWriteLock(fn func()) bool {
	done := make(chan struct{})
	go func() {
		storeMu.Lock()
		defer storeMu.Unlock()
		fn()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func TestHandlersDoNotReacquireGlobalLock(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		sess := &Session{UID: admin.ID, Username: admin.Username, Role: admin.Role}

		mkReq := func(method, target, body string) *http.Request {
			r := httptest.NewRequest(method, target, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			return r.WithContext(withSession(r, sess).Context())
		}

		cases := []struct {
			name string
			call func()
		}{
			{"加账号", func() {
				w := httptest.NewRecorder()
				apiUsersAdd(w, mkReq("POST", "/api/users", `{"username":"newbie","password":"Pass-1234","role":"site"}`))
				if w.Code != 200 {
					t.Errorf("加账号失败：%s", w.Body.String())
				}
			}},
			{"多人使用开关", func() {
				w := httptest.NewRecorder()
				apiMultiUserToggle(w, mkReq("POST", "/api/settings/multi_user", `{"enabled":"1"}`))
				if w.Code != 200 {
					t.Errorf("开关失败：%s", w.Body.String())
				}
			}},
			{"客户邮件开关", func() {
				w := httptest.NewRecorder()
				apiMailNotifySave(w, mkReq("POST", "/api/mail/notify", `{"on":true}`))
				if w.Code != 200 {
					t.Errorf("邮件开关失败：%s", w.Body.String())
				}
			}},
			{"邮件状态", func() {
				apiMailNotifyGet(httptest.NewRecorder(), mkReq("GET", "/api/mail/notify", ""))
			}},
			{"发信台账", func() {
				apiMailLogs(httptest.NewRecorder(), mkReq("GET", "/api/mail/logs", ""))
			}},
			{"流量汇总", func() {
				apiTrafficSummary(httptest.NewRecorder(), mkReq("GET", "/api/traffic/summary", ""))
			}},
		}

		for _, c := range cases {
			ok := callUnderWriteLock(c.call)
			if !ok {
				t.Fatalf("%s：handler 自己又拿了全局锁，真机上点这一下整个面板就卡死", c.name)
			}
		}
	})
}
