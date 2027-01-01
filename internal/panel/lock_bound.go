package panel

// 全局数据锁"最多等多久"。
//
// 以前是死等：只要有谁把锁占住不放手（在锁里跑外部命令、写锁套读锁自锁、
// 卡在网络上），后面的请求就跟着无限期转圈——页面一直白屏、浏览器一直转，
// 用户看不到任何提示，只能重启进程。2026-12-20 真在测试机上冻过一次，
// 冻住的时候 /healthz 还回 ok，其它接口一律没影。
//
// 现在入口处等锁有上限：等超了当场回 503"面板正忙"，并把这个耗时请求的
// 全量堆栈写进日志（谁占着锁一看就知道），面板其它部分还能回话。

import (
	"log"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// storeLockWait 等锁上限。测试里会临时改小，所以是变量不是常量。
var storeLockWait = 15 * time.Second

// dumpGuard 保证短时间只 dump 一次堆栈：一堆请求同时超时的话，
// 每个都 dump 一次能把日志刷爆。
var dumpGuard atomic.Int64

// waitStoreLock 最多等 storeLockWait：拿到了返回 true，没等到返回 false。
//
// 用 TryLock 轮询而不是直接 Lock，是因为 Go 的 RWMutex 没有超时版本。
// 轮询间隔从 200 微秒起，翻倍到上限 10 毫秒——刚抢锁的那几毫秒反应快，
// 长时间等又不空转烧 CPU。
func waitStoreLock(r *http.Request, write bool) bool {
	start := time.Now()
	deadline := start.Add(storeLockWait)
	wait := 200 * time.Microsecond
	for {
		if write {
			if storeMu.TryLock() {
				return true
			}
		} else if storeMu.TryRLock() {
			return true
		}
		if !time.Now().Before(deadline) {
			reportLockTimeout(r, write, time.Since(start))
			return false
		}
		time.Sleep(wait)
		if wait < 10*time.Millisecond {
			wait *= 2
		}
	}
}

// reportLockTimeout 记一笔"等锁超时"，并 dump 一次全量堆栈。
//
// 堆栈是给作者自己看的：它能直接指出是哪个函数拿着锁没放。
// 十秒内只 dump 一次，超时日志本身每次都记。
func reportLockTimeout(r *http.Request, write bool, waited time.Duration) {
	kind := "读锁"
	if write {
		kind = "写锁"
	}
	// 方法和路径来自请求（外部输入），写日志前先洗一遍，免得换行被拿来伪造日志行。
	log.Printf("等全局%s超时 %.1f 秒：%s %s", kind, waited.Seconds(), logSafe(r.Method), logSafe(r.URL.Path))
	// 也记进慢锁账本，`GET /api/diag/lock` 上能直接看到这一条：
	// 等锁时长记在 wait_ms 上，hold_ms 是 0（这次根本没拿到锁）。
	lockNote(r.Method, r.URL.Path, write, waited.Milliseconds(), 0)

	now := time.Now().UnixNano()
	last := dumpGuard.Load()
	if now-last < int64(10*time.Second) || !dumpGuard.CompareAndSwap(last, now) {
		return
	}
	buf := make([]byte, 1<<19)
	n := runtime.Stack(buf, true)
	if n > len(buf) {
		n = len(buf)
	}
	log.Printf("等锁超时，抓一份当前所有 goroutine 的堆栈（谁占着锁看这里）：\n%s", buf[:n])
}

// storeBusy 回"面板正忙"。接口给 JSON + 503，页面给一句人话 + 5 秒后自动重试。
//
// 用 503 而不是 200：反代、监控、浏览器都认这个码，不会被当成正常响应缓存下来。
func storeBusy(w http.ResponseWriter, r *http.Request) {
	secs := strconv.Itoa(int(storeLockWait.Seconds()))
	msg := "面板正忙：另一件活儿占着数据锁超过 " + secs +
		" 秒还没放手，这次没做成。过一会儿再点一次就行——它干完自己就通了。"
	h := w.Header()
	h.Set("Retry-After", "5")
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
		h.Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":` + itoa(codeBusy) + `,"msg":"` + msg + `","data":null}`))
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">` +
		`<meta http-equiv="refresh" content="5"><title>面板正忙</title></head>` +
		`<body style="font:16px/1.7 system-ui,sans-serif;max-width:34em;margin:18vh auto;padding:0 1.2em;color:#222">` +
		`<h1 style="font-size:1.25em">面板正忙，5 秒后自动重试</h1><p>` + msg + `</p></body></html>`))
}
