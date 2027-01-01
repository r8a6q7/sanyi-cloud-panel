package panel

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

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
