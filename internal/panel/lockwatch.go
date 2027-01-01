package panel

import (
	"log"
	"net/http"
	"sort"
	"sync"
	"time"
)

// 慢锁账本：回答"到底是谁把面板冻住了"。
//
// 面板用一把全局读写锁（storeMu）护着整本台账。写请求串行、读请求并发，
// 这么写在数据安全上最省心，代价是**任何一个写请求拖得久，整站跟着转圈**。
// 以前这种事只能靠"用户说卡了 → 人肉翻代码猜"，猜完还要怀疑是不是网络。
//
// 这里只做两件事：给每次拿锁记下"等了多久"和"占着多久"，超过阈值的留一条。
// 不开开关也是零成本（两次 time.Since），不落盘、不额外发请求，
// 面板重启就清空——它的用途是排障，不是长期监控。

const (
	lockSlowHoldMs = 200 // 占着锁超过这个数就算"把别人堵住了"
	lockSlowWaitMs = 200 // 等在锁外的超过这个数说明有人在里面磨
	lockRingMax    = 60  // 只留最近 60 条，够看规律
)

type lockRec struct {
	At     string `json:"at"`
	Method string `json:"method"`
	Path   string `json:"path"`
	WaitMs int64  `json:"wait_ms"`
	HoldMs int64  `json:"hold_ms"`
	Write  bool   `json:"write"`
}

var lockWatch struct {
	mu    sync.Mutex
	ring  []lockRec
	total int64
	slow  int64
}

func lockNote(method, path string, write bool, waitMs, holdMs int64) {
	lockWatch.mu.Lock()
	lockWatch.total++
	if holdMs < lockSlowHoldMs && waitMs < lockSlowWaitMs {
		lockWatch.mu.Unlock()
		return
	}
	lockWatch.slow++
	lockWatch.ring = append(lockWatch.ring, lockRec{
		At: now(), Method: method, Path: path,
		WaitMs: waitMs, HoldMs: holdMs, Write: write,
	})
	if len(lockWatch.ring) > lockRingMax {
		lockWatch.ring = lockWatch.ring[len(lockWatch.ring)-lockRingMax:]
	}
	lockWatch.mu.Unlock()
	// 面板日志里也留一行：用户报"卡了"的时候，日志时间点对得上就能定位。
	// 方法和路径都来自请求（外部输入），写进日志前先洗一遍：
	// 否则有人构造一个带换行的 URL，就能往日志里插一行假的记录。
	if holdMs >= lockSlowHoldMs*5 {
		// 读锁和写锁要说清楚：读锁是一群人一起进来，能并发；写锁是一个人独占，
		// 别人全得等。这里以前一律写"占着写锁"，翻日志的人会以为静态图片把全站堵死了。
		kind := "读锁"
		if write {
			kind = "写锁"
		}
		log.Printf("慢锁：%s %s 占着%s %dms（外面等了 %dms）",
			logSafe(method), logSafe(path), kind, holdMs, waitMs)
	}
}

// logSafe 洗掉要写进日志的外部字符串：去掉控制字符（换行、回车、制表等），再截到 120 个字符。
// 日志是给人排障看的，控制字符只会让它变乱，或者被人拿来伪造日志行。
func logSafe(s string) string {
	out := make([]rune, 0, 64)
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		out = append(out, r)
		if len(out) >= 120 {
			break
		}
	}
	return string(out)
}

// lockStats 返回最近一段慢记录，按"占锁时长"从大到小，最堵的排最前面。
func lockStats() map[string]any {
	lockWatch.mu.Lock()
	defer lockWatch.mu.Unlock()
	rows := make([]lockRec, len(lockWatch.ring))
	copy(rows, lockWatch.ring)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].HoldMs > rows[j].HoldMs })
	if len(rows) > 20 {
		rows = rows[:20]
	}
	return map[string]any{
		"total":        lockWatch.total,
		"slow":         lockWatch.slow,
		"hold_over_ms": lockSlowHoldMs,
		"wait_over_ms": lockSlowWaitMs,
		"rows":         rows,
	}
}

// apiLockStats：GET /api/diag/lock
// 只给管理员看。它是排障用的，不该出现在客户后台上。
func apiLockStats(w http.ResponseWriter, r *http.Request) {
	okJSON(w, lockStats(), "")
}

// lockTiming 把"拿锁 → 用完"这段包起来记账。
// 返回的函数一定要在业务跑完后调用（storeGuard 里用 defer）。
func lockTiming(method, path string, write bool, start time.Time) func() {
	heldAt := time.Now()
	waitMs := heldAt.Sub(start).Milliseconds()
	return func() {
		holdMs := time.Since(heldAt).Milliseconds()
		lockNote(method, path, write, waitMs, holdMs)
	}
}
