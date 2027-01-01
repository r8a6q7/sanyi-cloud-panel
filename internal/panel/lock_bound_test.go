package panel

// 等全局锁要有上限：等不到就回 503，别让整站跟着无限期转圈。
//
// 以前是死等，真机上冻过一次（2026-12-20），冻住的时候 /healthz 还回 ok、
// 其它接口一律没影，用户只能重启进程。这里钉住三件事：
// 写请求等不到要回 503、读请求等不到也要回 503、锁空着的时候不许被拖慢。

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// suppressLockDump 把"抓堆栈"的闸门先踩到当下：除了专门验证据的那条，
// 其它测试不要每次超时都往测试输出里甩 512KB 堆栈。
func suppressLockDump() {
	dumpGuard.Store(time.Now().UnixNano())
}

// withLockWait 临时改短等锁上限，出错也不忘还原（不然别的测试跟着遭殃）。
func withLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := storeLockWait
	storeLockWait = d
	t.Cleanup(func() { storeLockWait = old })
}

// 写锁被占着：写请求必须在上限到点后回 503，不能挂住。
func TestWriteRequestTurnsBusyInsteadOfHanging(t *testing.T) {
	testSite(t)
	withLockWait(t, 150*time.Millisecond)
	suppressLockDump()

	entered := make(chan struct{}, 1)
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		okJSON(w, nil, "ok")
	}))

	storeMu.Lock() // 装作有谁占着写锁不放
	w := httptest.NewRecorder()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		h.ServeHTTP(w, testReq("POST", "/api/firewall/apply", "{}"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("锁被占着，请求还在死等——等锁上限没生效")
	}
	waited := time.Since(start)
	storeMu.Unlock()

	select {
	case <-entered:
		t.Fatal("锁被占着，请求居然进到 handler 里了")
	default:
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("该回 503 面板正忙，实际 %d：%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "面板正忙") || !strings.Contains(body, itoa(codeBusy)) {
		t.Fatalf("503 的正文要说人话并带上 %d 这个码：%s", codeBusy, body)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("503 得带 Retry-After，浏览器/反代才知道过会儿再试")
	}
	if waited < 100*time.Millisecond {
		t.Fatalf("等得太快了（%v），像是根本没等就拒了", waited)
	}
}

// 写锁被占着：读请求也一样，不能读也不让读、就在那儿转圈。
func TestReadRequestTurnsBusyInsteadOfHanging(t *testing.T) {
	testSite(t)
	withLockWait(t, 150*time.Millisecond)
	suppressLockDump()

	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okJSON(w, nil, "ok")
	}))
	storeMu.Lock()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(w, testReq("GET", "/api/sites", ""))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("读请求还在死等写锁")
	}
	storeMu.Unlock()

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("该回 503，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "面板正忙") {
		t.Fatalf("正文不对：%s", w.Body.String())
	}
}

// 页面（不是 /api/）也得给人话，而不是一屏 JSON；并且 5 秒后自己重试。
func TestBusyPageIsHumanReadable(t *testing.T) {
	withLockWait(t, 150*time.Millisecond)
	suppressLockDump()
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okJSON(w, nil, "ok")
	}))
	storeMu.Lock()
	r := testReq("GET", "/sites", "")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, r); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("页面请求还在死等")
	}
	storeMu.Unlock()

	body := w.Body.String()
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(body, "面板正忙") {
		t.Fatalf("页面该回 503 加一句人话：%d %s", w.Code, body)
	}
	if !strings.Contains(body, "http-equiv=\"refresh\"") {
		t.Fatalf("页面要带自动重试：%s", body)
	}
}

// 超时要留证据：日志里写清等了多少秒、是哪个请求，并 dump 一次堆栈（谁占着锁看这里）。
func TestLockTimeoutLeavesEvidence(t *testing.T) {
	testSite(t)
	withLockWait(t, 350*time.Millisecond) // 要超过账本 200ms 的"慢"门槛，才能验到那一条
	dumpGuard.Store(0)                    // 这条就是要看堆栈，先把闸门放开

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldOut)

	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okJSON(w, nil, "ok")
	}))
	storeMu.Lock()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), testReq("POST", "/api/firewall/apply", "{}"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("还在死等")
	}
	storeMu.Unlock()

	out := buf.String()
	if !strings.Contains(out, "等全局写锁超时") || !strings.Contains(out, "/api/firewall/apply") {
		t.Fatalf("日志没记下是谁等了多久：%s", out)
	}
	// 慢锁账本里也要留一条，`/api/diag/lock` 才看得到
	st := lockStats()
	if n, _ := st["slow"].(int64); n < 1 {
		t.Fatalf("慢锁账本没记下这次超时：%+v", st)
	}
	if rows, ok := st["rows"].([]lockRec); ok {
		found := false
		for _, row := range rows {
			if row.Path == "/api/firewall/apply" && row.WaitMs >= 300 && row.HoldMs == 0 {
				found = true
			}
		}
		if !found {
			t.Fatalf("账本里没有这条等锁超时：%+v", rows)
		}
	}
	if !strings.Contains(out, "goroutine") {
		t.Fatalf("超时该抓一份堆栈，日志里没看到：%s", out[:min(len(out), 400)])
	}
}

// 锁空着的时候不能被这套轮询拖慢：正常请求必须还是毫秒级进 handler。
func TestFreeLockNotSlowedDown(t *testing.T) {
	testSite(t)
	withLockWait(t, 150*time.Millisecond)

	got := make(chan struct{}, 1)
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		okJSON(w, nil, "ok")
	}))
	start := time.Now()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("GET", "/api/sites", ""))
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("锁空着该正常回话，实际 %d", w.Code)
	}
	if elapsed > 80*time.Millisecond {
		t.Fatalf("锁空着还慢了：%v", elapsed)
	}
	<-got
}
