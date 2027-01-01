package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// ===== 原 wordpress_cred_test.go =====
// WordPress 后台密码要跟着台账落盘（不然面板重启就彻底找不回来了），
// 但绝不能从站点列表漏出去——只读 API 令牌也能打那个接口。
func TestSiteWPPasswordSavedButNotListed(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			admin := mkUser(1, "admin", RoleAdmin)
			db.Users = append(db.Users, admin)
			db.Sites = append(db.Sites, Site{
				ID: 1, Name: "blog1", Domain: "blog1.example.com",
				RootPath: "/www/wwwroot/blog1", Port: 80, Status: 1,
				WPAdmin: "sanyi", WPPass: "S3cret-WP-Pass",
			})
			db.Seq["sites"] = 1
			db.save()

			// 1) 落盘：台账文件里必须能找到密码，重启才不丢
			raw, err := os.ReadFile(DBPath)
			if err != nil {
				t.Fatalf("台账文件读不出来：%v", err)
			}
			if !strings.Contains(string(raw), "S3cret-WP-Pass") {
				t.Fatal("WordPress 密码没落盘：面板一重启就找不回后台账号了")
			}

			// 2) 列表：不能带密码
			rec := httptest.NewRecorder()
			apiSitesList(rec, reqAs(t, admin))
			body := rec.Body.String()
			if strings.Contains(body, "S3cret-WP-Pass") || strings.Contains(body, "wp_password") {
				t.Fatalf("站点列表把 WordPress 密码带出去了：%s", body)
			}
			if !strings.Contains(body, "blog1") {
				t.Fatalf("列表里连站点都没了：%s", body)
			}

			// 3) 单独查那一个站：管理员能拿到密码（这是设计好的唯一出口）
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/sites/{id}/wordpress", apiWordPressStatus)
			req := httptest.NewRequest("GET", "/api/sites/1/wordpress", nil)
			req.AddCookie(reqAs(t, admin).Cookies()[0])
			rec2 := httptest.NewRecorder()
			mux.ServeHTTP(rec2, req)
			var resp struct {
				Data map[string]any `json:"data"`
			}
			_ = json.Unmarshal(rec2.Body.Bytes(), &resp)
			if pw, _ := resp.Data["wp_password"].(string); pw != "S3cret-WP-Pass" {
				t.Fatalf("单独查站点没拿到后台密码：%s", rec2.Body.String())
			}
		})
	})
}

// ===== 原 wordpress_lock_test.go =====
// storeGuard 已经按请求方法给整个请求加了全局锁（GET 读锁、POST 写锁）。
// handler 里如果为了"稳妥"再拿一次 storeMu，就是自己等自己：
// 请求永不返回，锁永不释放，整个面板连登录页都打不开，只能重启进程。
// 这个测试守的就是「装 WordPress 的这两个接口不能自锁」。
func TestWordPressHandlersDoNotSelfLock(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/sites/{id}/wordpress", apiWordPressDeploy)
			mux.HandleFunc("GET /api/sites/{id}/wordpress", apiWordPressStatus)
			h := storeGuard(mux)

			for _, method := range []string{"POST", "GET"} {
				method := method
				done := make(chan int, 1)
				go func() {
					rec := httptest.NewRecorder()
					// 用一个不存在的站点号：两个接口都该"查一下台账就回话"，
					// 不会真的去装东西，正好只测锁。
					h.ServeHTTP(rec, httptest.NewRequest(method, "/api/sites/999999/wordpress", nil))
					done <- rec.Code
				}()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatalf("%s /api/sites/{id}/wordpress 在全局锁里又拿了一次锁：面板会整个卡死", method)
				}
			}
		})
	})
}
