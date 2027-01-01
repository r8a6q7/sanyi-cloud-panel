// 内存账的测试。这一组钉住的是"账不能不平"：四家加起来不许超总内存、每个数字
// 不许是 0 或者荒谬值、机器越大算出来的值和进程数不许变小。
package panel

import (
	"strings"
	"testing"
)

func budgetSum(b memBudget) int64 {
	return b.SystemMB + b.SpareMB + b.AppMB + b.PHPTotalMB + b.DBMB
}

// 各种规格上账都要平，且都在常识范围内。
func TestSplitMemoryBudgetAcrossSizes(t *testing.T) {
	sizes := []int64{512, 960, 1963, 2048, 4096, 8192, 12288, 16384, 32768, 65536, 131072}
	for _, total := range sizes {
		b := splitMemoryBudget(total, false)
		if got := budgetSum(b); got > total {
			t.Errorf("%dMB：四家加起来 %d，超了总内存", total, got)
		}
		if b.PHPTotalMB <= 0 || b.DBMB <= 0 {
			t.Errorf("%dMB：PHP=%d 数据库=%d，不该有 0", total, b.PHPTotalMB, b.DBMB)
		}
		if b.SystemMB < 256 {
			t.Errorf("%dMB：系统只留 %d，nginx 加面板都不够", total, b.SystemMB)
		}
		if b.SpareMB < 64 {
			t.Errorf("%dMB：余量 %d 太少", total, b.SpareMB)
		}
		// PHP 不超过整机 30%，数据库不超过 60%
		if b.PHPTotalMB > total*30/100+1 {
			t.Errorf("%dMB：PHP %d 超过 30%%", total, b.PHPTotalMB)
		}
		if b.DBMB > total*60/100+1 {
			t.Errorf("%dMB：数据库 %d 超过 60%%", total, b.DBMB)
		}
		// 2G 以上的机器，数据库不该低于 20%
		if total >= 2048 && b.DBMB < total*20/100 {
			t.Errorf("%dMB：数据库只给 %d，低于 20%%", total, b.DBMB)
		}
		if len(b.Notes) == 0 {
			t.Errorf("%dMB：一句推导都没有，页面上没法解释", total)
		}
	}
}

// 机器越大，PHP 和数据库拿到的内存不许变小；能开的进程数也不许变小。
func TestBudgetMonotonic(t *testing.T) {
	var lastPHP, lastDB, lastKids int64
	for _, total := range []int64{1024, 2048, 4096, 8192, 16384, 32768, 65536} {
		b := splitMemoryBudget(total, false)
		kids := childrenFromBudget(b.PHPTotalMB, 40, 2, 512)
		if lastPHP > 0 && b.PHPTotalMB < lastPHP {
			t.Errorf("%dMB：PHP 反而比上一档少（%d < %d）", total, b.PHPTotalMB, lastPHP)
		}
		if lastDB > 0 && b.DBMB < lastDB {
			t.Errorf("%dMB：数据库反而比上一档少（%d < %d）", total, b.DBMB, lastDB)
		}
		if lastKids > 0 && kids < lastKids {
			t.Errorf("%dMB：进程数反而变少（%d < %d）", total, kids, lastKids)
		}
		lastPHP, lastDB, lastKids = b.PHPTotalMB, b.DBMB, kids
	}
}

// 不配套规格：2 核 16G、8 核 12G。账只看内存，核数不进来，所以 16G 算出来的
// PHP 预算必须明显大于 12G，不能因为"2 核"就被压成小机器的样子。
func TestBudgetIgnoresMismatchedCores(t *testing.T) {
	g16 := splitMemoryBudget(16384, false)
	g12 := splitMemoryBudget(12288, false)
	if g16.PHPTotalMB <= g12.PHPTotalMB {
		t.Fatalf("16G 的 PHP 预算（%d）该大于 12G 的（%d）", g16.PHPTotalMB, g12.PHPTotalMB)
	}
	if g16.DBMB <= g12.DBMB {
		t.Fatalf("16G 的数据库预算（%d）该大于 12G 的（%d）", g16.DBMB, g12.DBMB)
	}
}

// 装了容器才给应用留预算；小机器不给，并且明说原因。
func TestAppReserve(t *testing.T) {
	off := splitMemoryBudget(16384, false)
	on := splitMemoryBudget(16384, true)
	if off.AppMB != 0 {
		t.Fatalf("没装容器不该留应用预算：%d", off.AppMB)
	}
	if on.AppMB <= 0 {
		t.Fatal("装容器该留一份应用预算")
	}
	if on.PHPTotalMB+on.DBMB >= off.PHPTotalMB+off.DBMB {
		t.Fatal("留了应用预算，PHP 与数据库加起来必须变小")
	}
	small := splitMemoryBudget(1963, true)
	if small.AppMB != 0 {
		t.Fatalf("2G 以下不该给容器留内存：%d", small.AppMB)
	}
	joined := strings.Join(small.Notes, " ")
	if !strings.Contains(joined, "不到 2G") {
		t.Fatalf("该说明为什么不留：%s", joined)
	}
}

// buffer pool 要先扣连接开销；连接开太多时只保底，不许是负数。
func TestDBBufferPool(t *testing.T) {
	if got := dbBufferPoolMB(1024, 20, 8); got != 864 {
		t.Fatalf("1024 减 20×8 该是 864，得到 %d", got)
	}
	if got := dbBufferPoolMB(512, 100, 8); got != 128 {
		t.Fatalf("连接开销吃穿预算时该保底 128，得到 %d", got)
	}
	if got := dbBufferPoolMB(0, 10, 8); got != 0 {
		t.Fatalf("没预算该是 0，得到 %d", got)
	}
}

// 池按挂站数分预算，加起来必须等于总预算，一兆不差。
func TestSplitPHPBudget(t *testing.T) {
	pools := []phpPoolDemand{{Name: "php74", Sites: 1}, {Name: "php83", Sites: 9}, {Name: "php82", Sites: 0}}
	shares := splitPHPBudget(1024, pools, 64)
	if len(shares) != 3 {
		t.Fatalf("池数不对：%d", len(shares))
	}
	var sum int64
	for _, s := range shares {
		sum += s.BudgetMB
		if s.BudgetMB < 64 {
			t.Errorf("%s 分到 %d，低于地板", s.Name, s.BudgetMB)
		}
	}
	if sum != 1024 {
		t.Fatalf("分完加起来该是 1024，实际 %d", sum)
	}
	by := map[string]int64{}
	for _, s := range shares {
		by[s.Name] = s.BudgetMB
	}
	if by["php83"] <= by["php74"] {
		t.Fatalf("挂 9 个站的池该比挂 1 个站的多：%d vs %d", by["php83"], by["php74"])
	}
	if by["php82"] == 0 {
		t.Fatal("空池也给地板，不然这个版本以后挂不上站")
	}

	// 只有一个池：全都给它
	one := splitPHPBudget(1000, []phpPoolDemand{{Name: "php83", Sites: 5}}, 64)
	if len(one) != 1 || one[0].BudgetMB != 1000 {
		t.Fatalf("单池该拿全部：%+v", one)
	}
	// 没有池 / 没预算：不许 panic、不许编数
	if got := splitPHPBudget(1000, nil, 64); got != nil {
		t.Fatalf("没有池该返回 nil：%+v", got)
	}
	zero := splitPHPBudget(0, []phpPoolDemand{{Name: "php83", Sites: 3}}, 64)
	if len(zero) != 1 || zero[0].BudgetMB != 0 {
		t.Fatalf("没预算该是 0：%+v", zero)
	}
	// 预算连地板都不够：平分，不能算出负数或 0
	tiny := splitPHPBudget(90, []phpPoolDemand{{Name: "a", Sites: 1}, {Name: "b", Sites: 1}}, 64)
	if tiny[0].BudgetMB != 45 || tiny[1].BudgetMB != 45 {
		t.Fatalf("预算不够地板时该平分：%+v", tiny)
	}
}

// 进程数：预算除实测 RSS，夹取；实测值不靠谱时按 20M 兜底，没实测按 40M。
func TestChildrenFromBudget(t *testing.T) {
	cases := []struct {
		budget, perProc, min, max, want int64
	}{
		{1024, 40, 2, 512, 25},
		{1024, 0, 2, 512, 25},  // 没实测按 40M
		{1024, 5, 2, 512, 51},  // 5M 不可信，按 20M 算
		{1024, 40, 2, 10, 10},  // 上限夹住
		{100, 400, 2, 512, 2},  // 下限夹住
		{0, 40, 2, 512, 0},     // 没预算就是 0
		{1024, 40, 0, 512, 25}, // min 传 0 也要至少 1
		{1024, 40, 5, 3, 5},    // max < min 时以 min 为准
	}
	for _, c := range cases {
		if got := childrenFromBudget(c.budget, c.perProc, c.min, c.max); got != c.want {
			t.Errorf("budget=%d perProc=%d min=%d max=%d：要 %d，得到 %d", c.budget, c.perProc, c.min, c.max, c.want, got)
		}
	}
}

// 超预算时按"应用 → PHP → 数据库"削，系统预留和余量不动。
func TestFitIntoBudgetOrder(t *testing.T) {
	want := memBudget{TotalMB: 4096, SystemMB: 700, SpareMB: 300, AppMB: 800, PHPTotalMB: 1500, DBMB: 1200}
	got, notes := fitIntoBudget(want)
	if budgetSum(got) > got.TotalMB {
		t.Fatalf("削完还是超：%d > %d", budgetSum(got), got.TotalMB)
	}
	if want.SystemMB+want.SpareMB+want.AppMB+want.PHPTotalMB+want.DBMB-want.TotalMB != 404 {
		t.Fatal("这个用例的前提变了，重新算一遍再断言")
	}
	if got.AppMB != 800-404 {
		t.Fatalf("404 该全从应用里削：应用剩 %d", got.AppMB)
	}
	if got.PHPTotalMB != 1500 || got.DBMB != 1200 {
		t.Fatalf("应用还没削完，不该动 PHP 和数据库：%+v", got)
	}
	if got.SystemMB != 700 || got.SpareMB != 300 {
		t.Fatalf("系统预留和余量不许动：%+v", got)
	}

	// 应用削光了还不够：接着削 PHP，数据库最后
	big := memBudget{TotalMB: 4096, SystemMB: 700, SpareMB: 300, AppMB: 200, PHPTotalMB: 2000, DBMB: 1600}
	gotBig, _ := fitIntoBudget(big)
	if gotBig.AppMB != 0 {
		t.Fatalf("应用要先削光：%+v", gotBig)
	}
	if budgetSum(gotBig) > gotBig.TotalMB {
		t.Fatalf("削完还超：%+v", gotBig)
	}
	if gotBig.DBMB != 1600 && gotBig.PHPTotalMB > budgetPHPFloorMB {
		t.Fatalf("PHP 还有余量时不该动数据库：PHP=%d DB=%d", gotBig.PHPTotalMB, gotBig.DBMB)
	}
	if !strings.Contains(strings.Join(notes, " "), "应用预留") {
		t.Fatalf("削了什么要说出来：%v", notes)
	}

	// 削到地板还装不下：如实说，不假装成功
	huge := memBudget{TotalMB: 512, SystemMB: 400, SpareMB: 200, PHPTotalMB: 64, DBMB: 128}
	got2, notes2 := fitIntoBudget(huge)
	if !strings.Contains(strings.Join(notes2, " "), "装不下") {
		t.Fatalf("装不下要直说：%v", notes2)
	}
	if got2.PHPTotalMB < budgetPHPFloorMB || got2.DBMB < budgetDBFloorMB {
		t.Fatalf("削到地板以下不许再削：%+v", got2)
	}

	// 没超就一个数都不动
	same := memBudget{TotalMB: 4096, SystemMB: 700, SpareMB: 300, PHPTotalMB: 1500, DBMB: 1200}
	if got3, n3 := fitIntoBudget(same); got3.PHPTotalMB != 1500 || len(n3) != 0 {
		t.Fatalf("没超不该动：%+v %v", got3, n3)
	}
}

// 小机器上要能被兜住，不许算出 0 或负数。
func TestBudgetTinyMachine(t *testing.T) {
	b := splitMemoryBudget(256, false)
	if budgetSum(b) > 256 {
		t.Fatalf("256M 的机器账不平：%+v", b)
	}
	if b.SystemMB < 96 {
		t.Fatalf("256M 也要给系统留够：%+v", b)
	}
	if b.PHPTotalMB == 0 || b.DBMB == 0 {
		t.Fatalf("再小也要给 PHP 和数据库各一口：%+v", b)
	}
}
