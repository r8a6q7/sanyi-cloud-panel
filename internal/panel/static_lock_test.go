package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// 静态资源不进全局锁：说明书一开十几张大图，以前每张都在锁里读文件、写响应，
// 测试机日志里单张占锁 1.5~3.4 秒，这期间保存动作全在外面排队。
func TestStaticAssetDetection(t *testing.T) {
	cases := map[string]bool{
		"/static/css/style.css":      true,
		"/static/js/app.js":          true,
		"/static/help/go-01-登录页.png": true,
		"/favicon.ico":               true,
		"/brand/logo":                false, // 要查白标设置，得走锁
		"/dashboard":                 false,
		"/api/sites":                 false,
		"/static":                    false, // 少一条斜杠就不是静态路由
	}
	for p, want := range cases {
		if got := isStaticAsset(p); got != want {
			t.Errorf("isStaticAsset(%q)=%v，应为 %v", p, got, want)
		}
	}
}

// 真的有人在里面占着写锁时，静态资源仍然立刻能出来（不被堵、不 503）。
func TestStaticAssetsNotBlockedByWriteLock(t *testing.T) {
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))

	storeMu.Lock()
	var wg sync.WaitGroup
	wg.Add(1)
	var code int
	var elapsed time.Duration
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		st := time.Now()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/static/help/go-01-登录页.png", nil))
		elapsed = time.Since(st)
		code = rec.Code
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		storeMu.Unlock()
		t.Fatalf("写锁被占着时静态资源还在等锁，说明豁免没生效")
	}
	storeMu.Unlock()
	if code != 200 {
		t.Fatalf("静态资源应该直接 200，实际 %d", code)
	}
	if elapsed > time.Second {
		t.Fatalf("静态资源等了 %v，应该立刻返回", elapsed)
	}

	// 对照组：接口请求仍然要排队，不能因为豁免静态就把锁全放开了。
	h2 := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	storeMu.Lock()
	rec := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		h2.ServeHTTP(rec, httptest.NewRequest("GET", "/api/sites", nil))
		close(done2)
	}()
	select {
	case <-done2:
		storeMu.Unlock()
		t.Fatalf("接口不该绕开全局锁")
	case <-time.After(300 * time.Millisecond):
	}
	storeMu.Unlock()
}

// /favicon.ico 不再回 404：有些浏览器不看页面里的 <link rel="icon">，上来就要这个文件。
func TestFaviconServesLogo(t *testing.T) {
	rec := httptest.NewRecorder()
	newServer().ServeHTTP(rec, httptest.NewRequest("GET", "/favicon.ico", nil))
	if rec.Code != 200 {
		t.Fatalf("/favicon.ico 应该 200，实际 %d（body=%s）", rec.Code, strings.TrimSpace(rec.Body.String()[:min(120, rec.Body.Len())]))
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "svg") {
		t.Fatalf("favicon 的 Content-Type 不对：%s", ct)
	}
	if rec.Body.Len() < 200 {
		t.Fatalf("favicon 内容太小，可能读错了文件：%d 字节", rec.Body.Len())
	}
}
