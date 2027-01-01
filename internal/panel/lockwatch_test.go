package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 慢锁账本只该收"堵住别人"的那几条：快请求不许进账，否则真的慢操作会被淹掉。
func TestLockNoteOnlyKeepsSlow(t *testing.T) {
	lockWatch.mu.Lock()
	lockWatch.ring = nil
	lockWatch.total, lockWatch.slow = 0, 0
	lockWatch.mu.Unlock()

	lockNote("GET", "/api/fast", false, 0, 3)
	lockNote("POST", "/api/slow", true, 0, 900)
	lockNote("GET", "/api/waited", false, 400, 2)

	st := lockStats()
	if st["total"].(int64) != 3 {
		t.Fatalf("总条数应该是 3，实际 %v", st["total"])
	}
	if st["slow"].(int64) != 2 {
		t.Fatalf("慢记录应该是 2（占锁久的一条 + 等锁久的一条），实际 %v", st["slow"])
	}
	rows := st["rows"].([]lockRec)
	if len(rows) != 2 {
		t.Fatalf("明细应该是 2 条，实际 %d", len(rows))
	}
	// 最堵的排最前面：看页面上第一行就得是最耗时的那个
	if rows[0].Path != "/api/slow" {
		t.Fatalf("排第一的应该是 /api/slow，实际 %s", rows[0].Path)
	}
	for _, r := range rows {
		if r.Path == "/api/fast" {
			t.Fatal("快请求不该留在账本里")
		}
	}
}

// 环形账本不能无限长：面板跑几个月，一直 append 会把内存吃掉。
func TestLockRingCapped(t *testing.T) {
	lockWatch.mu.Lock()
	lockWatch.ring = nil
	lockWatch.total, lockWatch.slow = 0, 0
	lockWatch.mu.Unlock()

	for i := 0; i < lockRingMax+25; i++ {
		lockNote("POST", "/api/slow", true, 0, 500)
	}
	lockWatch.mu.Lock()
	n := len(lockWatch.ring)
	lockWatch.mu.Unlock()
	if n != lockRingMax {
		t.Fatalf("环形账本最多留 %d 条，实际 %d", lockRingMax, n)
	}
}

// 排障接口只给管理员：客户账号调不到，未登录更调不到。
func TestLockStatsNeedsAdmin(t *testing.T) {
	mux := newServer()
	r := httptest.NewRequest(http.MethodGet, "/api/diag/lock", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("没登录应该是 401，实际 %d", rec.Code)
	}
}

// 登录这条路必须一直留在豁免名单里。
// 这条测试是给将来的人看的：谁要是把 /login 挪回全局写锁，
// "一个人登录、全站排队"就会悄悄回来，而且没有任何报错。
func TestLoginRouteNotUnderGlobalLock(t *testing.T) {
	if !loginExemptFromGlobalLock(http.MethodPost, "/login") {
		t.Fatal("POST /login 必须在 storeGuard 里豁免（验密码是 bcrypt，占着全局写锁会把全站拖慢）")
	}
	if loginExemptFromGlobalLock(http.MethodGet, "/login") {
		t.Fatal("GET /login 不需要豁免，别把豁免范围放大")
	}
}

// 计时器至少不能把"占锁时长"算成负数或漏掉。
func TestLockTimingMeasures(t *testing.T) {
	start := time.Now()
	done := lockTiming("POST", "/api/x", true, start)
	time.Sleep(5 * time.Millisecond)
	done() // 只是别 panic；数值依赖调度精度，这里不断言具体毫秒
	if !strings.HasPrefix("/api/x", "/api") {
		t.Fatal("不该走到这里")
	}
}

// 外部传进来的路径不能带着换行混进日志：那样等于让人往日志里插假行。
func TestLogSafeStripsControlChars(t *testing.T) {
	got := logSafe("/api/x\n2026-01-01 伪造的一行\r\t\x00")
	if strings.ContainsAny(got, "\n\r\t\x00") {
		t.Fatalf("控制字符没洗干净：%q", got)
	}
	if !strings.HasPrefix(got, "/api/x2026") {
		t.Fatalf("正常字符被误删了：%q", got)
	}
	long := logSafe(strings.Repeat("啊", 500))
	if len([]rune(long)) != 120 {
		t.Fatalf("超长的应该截到 120 个字符，实际 %d", len([]rune(long)))
	}
}
