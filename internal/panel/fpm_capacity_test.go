package panel

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 容量账的判定直接决定"能不能存"，判松了会把机器搞挂，判严了用户连正常值都改不了。
// 所以这里每一种组合都单独钉死。

func capOf(total, avail, per int64) fpmCapacity {
	c := fpmCapacity{TotalMB: total, AvailableMB: avail, PerWorkerMB: per}
	if avail > 0 {
		c.BudgetMB = avail * 80 / 100
	}
	c.fillSuggest() // 跟生产同一套算法，不在这里另写一份
	return c
}

func TestMedian(t *testing.T) {
	if median(nil) != 0 {
		t.Error("空表应该返回 0")
	}
	if got := median([]int64{10, 20, 30}); got != 20 {
		t.Errorf("中位数应为 20，实际 %d", got)
	}
	// 一个特别大的进程不该把结论带跑偏
	if got := median([]int64{40, 42, 44, 46, 900}); got != 44 {
		t.Errorf("中位数应为 44，实际 %d", got)
	}
}

func TestJudgeFPMDynamicOK(t *testing.T) {
	// 真机现状：2G 机器、每进程 60M、剩 1200M，dynamic 5/5/35，上限 50
	c := capOf(2000, 1200, 60)
	v := judgeFPM("dynamic", 50, 5, 5, c)
	if v.Level == "block" {
		t.Fatalf("上限只是天花板，不该拦：%s", v.Message)
	}
	if v.Level != "warn" {
		t.Fatalf("50×60=3000M 超过 1200M，应该给个提醒，实际 %s", v.Level)
	}
	if !strings.Contains(v.Message, strconv.Itoa(c.SuggestMax)) {
		t.Errorf("提醒里要给出建议值，实际：%s", v.Message)
	}
}

func TestJudgeFPMDynamicResidentTooBig(t *testing.T) {
	// 常驻 30 个 × 60M = 1800M > 能给 PHP 的 960M（可用 1200M 的八成），真会 OOM
	c := capOf(2000, 1200, 60)
	v := judgeFPM("dynamic", 60, 30, 30, c)
	if v.Level != "block" {
		t.Fatalf("常驻进程就超了必须拦，实际 %s：%s", v.Level, v.Message)
	}
	if !strings.Contains(v.Message, "960") {
		t.Errorf("要把「能给 PHP 多少」说清楚（960M），实际：%s", v.Message)
	}
}

// 口径一致性：页面账本说"最多 16 个"，手填 20 个就必须拦，
// 不能再出现"账本说 16、填 20 也照样存下去"两套数。
func TestJudgeFPMFollowsBudgetNotRawAvailable(t *testing.T) {
	c := capOf(2000, 1200, 60) // 额度 960M ÷ 60M = 16 个
	if c.SuggestMax != 16 {
		t.Fatalf("账本建议值应为 16，实际 %d", c.SuggestMax)
	}
	if v := judgeFPM("dynamic", 16, 4, 4, c); v.Level != "ok" {
		t.Errorf("按账本建议值 16 个应该放行，实际 %s：%s", v.Level, v.Message)
	}
	// 20 个常驻（start 也填 20）= 1200M：只比整机可用内存"刚好相等"，
	// 老口径会放过，新口径必须拦。
	if v := judgeFPM("dynamic", 20, 20, 20, c); v.Level != "block" {
		t.Errorf("超出 PHP 额度（960M）必须拦，实际 %s：%s", v.Level, v.Message)
	}
}

func TestJudgeFPMStaticTooBig(t *testing.T) {
	// 固定模式是全部常驻，30×60=1800M 撑不住
	c := capOf(2000, 1200, 60)
	v := judgeFPM("static", 30, 5, 5, c)
	if v.Level != "block" {
		t.Fatalf("固定模式撑不住必须拦，实际 %s：%s", v.Level, v.Message)
	}
	if !strings.Contains(v.Message, "固定") {
		t.Errorf("要说清是固定模式的问题，实际：%s", v.Message)
	}
}

func TestJudgeFPMStaticFits(t *testing.T) {
	// 固定模式但数量合适：10×60=600M，剩 1200M，够
	c := capOf(2000, 1200, 60)
	v := judgeFPM("static", 10, 5, 5, c)
	if v.Level != "ok" {
		t.Fatalf("装得下就该放行，实际 %s：%s", v.Level, v.Message)
	}
}

func TestJudgeFPMOnDemand(t *testing.T) {
	// 按需模式平时几乎不常驻，上限大也不该拦
	c := capOf(2000, 1200, 60)
	if v := judgeFPM("ondemand", 100, 5, 5, c); v.Level == "block" {
		t.Fatalf("按需模式不该拦：%s", v.Message)
	}
}

func TestJudgeFPMUnknownMachine(t *testing.T) {
	// 读不到内存（容器里没 /proc/meminfo、ps 也没有）不能瞎下结论
	if v := judgeFPM("static", 100, 5, 5, fpmCapacity{}); v.Level != "ok" {
		t.Fatalf("算不出来就别拦，实际 %s", v.Level)
	}
	if v := judgeFPM("dynamic", 0, 0, 0, capOf(2000, 1200, 60)); v.Level != "ok" {
		t.Fatalf("没填数量不该拦，实际 %s", v.Level)
	}
}

func TestFpmNumbers(t *testing.T) {
	raw := `[www]
pm = dynamic
pm.max_children = 50
pm.start_servers = 5
pm.min_spare_servers = 5
; pm.max_spare_servers = 35
`
	n := fpmNumbers(raw)
	if n.PM != "dynamic" || n.Children != 50 || n.Start != 5 || n.Spare != 5 || n.MaxSpare != 0 {
		t.Fatalf("解析错了：%+v", n)
	}
	// 注释掉的那行不算
	if got := fpmNumbers("; pm.min_spare_servers = 99\npm.max_children=8\n"); got.Spare != 0 || got.Children != 8 {
		t.Fatalf("注释掉的项不该读出来：%+v", got)
	}
}

func TestCheckFpmRelations(t *testing.T) {
	ok := fpmNums{PM: "dynamic", Children: 50, Start: 5, Spare: 5, MaxSpare: 35}
	if why := checkFpmRelations(ok); why != "" {
		t.Fatalf("正常的配置不该拦：%s", why)
	}
	cases := []fpmNums{
		{PM: "dynamic", Children: 10, Start: 20, Spare: 5, MaxSpare: 8},
		{PM: "dynamic", Children: 10, Start: 5, Spare: 5, MaxSpare: 30},
		{PM: "dynamic", Children: 50, Start: 5, Spare: 40, MaxSpare: 35},
	}
	for i, c := range cases {
		if why := checkFpmRelations(c); why == "" {
			t.Errorf("第 %d 组填反了，必须拦下来：%+v", i+1, c)
		}
	}
	// 固定 / 按需模式不看这几个数
	if why := checkFpmRelations(fpmNums{PM: "static", Children: 10, Start: 99}); why != "" {
		t.Errorf("固定模式不该拿这几个数去拦：%s", why)
	}
}

func TestMeasureCapacityReal(t *testing.T) {
	// 本机真跑一次：读不到也得给出一份能用的账，不能是 0 去乘
	c := measureCapacity(128)
	if c.PerWorkerMB <= 0 {
		t.Fatalf("每进程内存必须有值，实际 %d", c.PerWorkerMB)
	}
	if c.AvailableMB <= 0 {
		t.Fatalf("可用内存必须有值，实际 %d", c.AvailableMB)
	}
	if c.SuggestMax < 5 || c.SuggestMax > 200 {
		t.Fatalf("建议值要在 5~200 之间，实际 %d", c.SuggestMax)
	}
}

func TestMeasureCapacityIdleFloor(t *testing.T) {
	// 空载 worker 只有几 M 时，必须按 memory_limit 垫下限，
	// 否则会算出"2G 机器能开 146 个"这种荒唐建议
	c := measureCapacity(128)
	if c.PerWorkerMB < 32 {
		t.Fatalf("每进程内存不能低于 32M，实际 %d（会算出荒唐的建议值）", c.PerWorkerMB)
	}
	// 上限不能写死成「60」：这条断言以前是照着一台 2G 机器写的，
	// 换到别的机器（比如 8G 的开发机）就跟着误报。真正要守的是——
	// 建议开这么多个，加起来不能超过这台机器能用的内存。
	if need := int64(c.SuggestMax) * c.PerWorkerMB; need > c.AvailableMB {
		t.Fatalf("建议开 %d 个 × 每个 %dM = %dM，超过可用内存 %dM，一开就把内存打爆",
			c.SuggestMax, c.PerWorkerMB, need, c.AvailableMB)
	}
}

func TestRollbackFiles(t *testing.T) {
	// 回滚就是把备份 cp 回去。真出事时就靠这一下把网站救回来，
	// 所以这条必须真跑一次文件操作，不能只测逻辑。
	dir := t.TempDir()
	live := filepath.Join(dir, "www.conf")
	bak := live + ".sanyi-bak"
	if err := os.WriteFile(bak, []byte("pm.max_children = 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("pm.max_children = 999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rollbackFiles([]string{live})
	got, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "pm.max_children = 5\n" {
		t.Fatalf("没退回备份，现在内容是：%q", got)
	}
	// 空列表不能出事
	rollbackFiles(nil)
}
