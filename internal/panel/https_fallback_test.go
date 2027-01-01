package panel

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// 后台协程回滚 HTTPS 时，必须自己拿全局锁。
// 不拿的话，它会跟正在读设置的 HTTP 请求同时碰同一张 map，
// Go 的 map 并发读写不是报错，是直接把进程干掉。

func TestHTTPSFallbackTakesGlobalLock(t *testing.T) {
	oldPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	// 模拟"别的请求正当读写"：先把锁占住
	storeMu.Lock()
	done := make(chan struct{})
	go func() {
		applyHTTPSFallback(errors.New("探针不通"))
		close(done)
	}()

	select {
	case <-done:
		storeMu.Unlock()
		t.Fatal("后台回滚没拿锁就把台账改了，这会让面板随机崩")
	case <-time.After(200 * time.Millisecond):
		// 被锁挡住了，说明它确实在拿锁 —— 正确
	}
	storeMu.Unlock()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("锁放开后回滚还没跑完，可能卡死了")
	}

	if db.Settings["panel_https_enabled"] != "0" {
		t.Fatalf("没退回 HTTP，实际 enabled=%q", db.Settings["panel_https_enabled"])
	}
	if db.Settings["panel_listen_host"] != "0.0.0.0" {
		t.Fatalf("监听地址没改回来，实际 %q", db.Settings["panel_listen_host"])
	}
	if db.Settings["panel_https_error"] == "" {
		t.Fatal("没记下退回原因，用户看不到为什么 HTTPS 没了")
	}
}
