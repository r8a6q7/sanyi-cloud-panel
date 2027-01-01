package panel

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 写操作持锁期间，健康检查必须还能通。
// 否则面板开启 HTTPS 的自检会卡死在自己持有的写锁上（这是真机上踩到的坑）。
func TestHealthzNotBlockedByWriteLock(t *testing.T) {
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	storeMu.Lock()
	defer storeMu.Unlock()

	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
		done <- rec.Code
	}()

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("健康检查返回 %d，应该是 200", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("写锁被占着的时候，健康检查被堵死了——面板自检会因此超时")
	}
}
