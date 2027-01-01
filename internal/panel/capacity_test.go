package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ===== 原 capacity_plan_test.go =====
// 台账里只有开了 PHP 的站才算进池；版本号写空的要能认出来，不能悄悄丢掉。
func TestPoolDemandsFromSites(t *testing.T) {
	sites := []Site{
		{ID: 1, PHPEnabled: 1, PHPVersion: "8.3"},
		{ID: 2, PHPEnabled: 1, PHPVersion: "8.3"},
		{ID: 3, PHPEnabled: 1, PHPVersion: "7.4"},
		{ID: 4, PHPEnabled: 0, PHPVersion: "8.3"}, // 纯静态站，不占 PHP
		{ID: 5, PHPEnabled: 1, PHPVersion: ""},    // 配置错误，但要看得见
		{ID: 6, PHPEnabled: 1, PHPVersion: "8.1"}, // 装了没装都得算，它确实在抢资源
	}
	installed := []phpVersion{{Version: "7.4"}, {Version: "8.3"}}
	got := poolDemandsFrom(sites, installed)

	want := []phpPoolDemand{{Name: "7.4", Sites: 1}, {Name: "8.3", Sites: 2},
		{Name: "8.1", Sites: 1}, {Name: "未指定", Sites: 1}}
	if len(got) != len(want) {
		t.Fatalf("池数不对：%+v", got)
	}
	// 装着的版本先按机器顺序，其余按名字排序，结果要稳定
	for i := range want {
		if got[i].Name != want[i].Name || got[i].Sites != want[i].Sites {
			t.Fatalf("第 %d 个池对不上：想要 %+v，实际 %+v", i, want[i], got[i])
		}
	}
}

// 一个 PHP 站都没有时也要给一个池的位置，否则页面上的「PHP 合计」没有落处。
func TestPoolDemandsEmpty(t *testing.T) {
	got := poolDemandsFrom(nil, nil)
	if len(got) != 1 || got[0].Sites != 0 {
		t.Fatalf("空机器应给一个 0 站的占位池，实际 %+v", got)
	}
}

// 分池的钱一分不能多、一分不能少；每个池的进程数要落在自己的预算里。
func TestBuildCapacityPlanSharesBudget(t *testing.T) {
	demand := []phpPoolDemand{{Name: "7.4", Sites: 2}, {Name: "8.3", Sites: 6}}
	p := buildCapacityPlan(16384, 8, 40, true, "", demand, false)

	var sum int64
	for _, s := range p.Pools {
		sum += s.BudgetMB
		if s.BudgetMB < s.Children*p.PerProcMB {
			t.Fatalf("%s 池超支：预算 %d，%d 个进程按 %d 算要 %d",
				s.Name, s.BudgetMB, s.Children, p.PerProcMB, s.Children*p.PerProcMB)
		}
		if s.Children < 2 {
			t.Fatalf("%s 池的进程数低到没法干活：%d", s.Name, s.Children)
		}
	}
	if sum != p.PHPTotalMB {
		t.Fatalf("池预算加起来 %d，PHP 那份是 %d，对不上就是超分或白扣", sum, p.PHPTotalMB)
	}
	// 站点多的池该拿更多钱：这是「按挂站数加权」的全部意义
	if p.Pools[1].BudgetMB <= p.Pools[0].BudgetMB {
		t.Fatalf("挂 6 个站的池该比挂 2 个拿得多：%+v", p.Pools)
	}
	// 四份账加上应用要正好是整机内存，不能凭空多出来
	if p.SystemMB+p.SpareMB+p.AppMB+p.PHPTotalMB+p.DBMB != p.TotalMB {
		t.Fatalf("账不平：%d+%d+%d+%d+%d != %d", p.SystemMB, p.SpareMB, p.AppMB,
			p.PHPTotalMB, p.DBMB, p.TotalMB)
	}
}

// 没实测值时按 40M 估，并且必须标成「估的」——不能让用户以为是量出来的。
func TestBuildCapacityPlanEstimatesPerProc(t *testing.T) {
	p := buildCapacityPlan(4096, 2, 0, false, "", []phpPoolDemand{{Name: "8.3", Sites: 3}}, false)
	if p.PerProcMB != 40 || p.Measured {
		t.Fatalf("没实测该按 40M 估并标记，实际 %d / %v", p.PerProcMB, p.Measured)
	}
	// 实测低得离谱（空进程）时要抬到 20M，不然会算出几百个进程
	p = buildCapacityPlan(4096, 2, 6, true, "", []phpPoolDemand{{Name: "8.3", Sites: 3}}, false)
	if p.PerProcMB != 20 {
		t.Fatalf("6M 这种明显是空进程，该抬到 20M，实际 %d", p.PerProcMB)
	}
	joined := strings.Join(p.Notes, "\n")
	if !strings.Contains(joined, "空进程") {
		t.Fatalf("抬到 20M 这件事要在推导链里说清，实际：%s", joined)
	}
}

// 小机器上两个池不能把 PHP 那份钱分穿，每个池至少留地板。
func TestBuildCapacityPlanTinyMachine(t *testing.T) {
	p := buildCapacityPlan(1024, 1, 40, true, "",
		[]phpPoolDemand{{Name: "7.4", Sites: 1}, {Name: "8.3", Sites: 1}}, false)
	var sum int64
	for _, s := range p.Pools {
		sum += s.BudgetMB
		if s.Children < 2 {
			t.Fatalf("1G 机器上 %s 池也得能开 2 个，实际 %d", s.Name, s.Children)
		}
	}
	if sum != p.PHPTotalMB {
		t.Fatalf("小机器上池预算也得分完不超：%d vs %d", sum, p.PHPTotalMB)
	}
	if p.DBPoolMB <= 0 {
		t.Fatalf("1G 机器上数据库也得有 buffer pool，实际 %d", p.DBPoolMB)
	}
}

// 连接数按核数走，但有上下限：40 打底（后台任务也要连），500 封顶（再多缓存就被吃穿）。
func TestCapacityPlanDBConns(t *testing.T) {
	small := buildCapacityPlan(8192, 1, 40, true, "", []phpPoolDemand{{Name: "8.3", Sites: 1}}, false)
	if small.DBConns != 40 {
		t.Fatalf("1 核该按 40 个连接打底，实际 %d", small.DBConns)
	}
	big := buildCapacityPlan(262144, 128, 40, true, "", []phpPoolDemand{{Name: "8.3", Sites: 50}}, false)
	if big.DBConns != 500 {
		t.Fatalf("128 核该封在 500，实际 %d", big.DBConns)
	}
	if big.DBPoolMB <= 0 || big.DBPoolMB > big.DBMB {
		t.Fatalf("缓存大小越界：pool %d / db %d", big.DBPoolMB, big.DBMB)
	}
}

// 页面拿到的结构里该有的人话都得在，别给前端一串数字让它自己拼。
func TestPHPBudgetPayload(t *testing.T) {
	p := buildCapacityPlan(32768, 16, 30, true, "",
		[]phpPoolDemand{{Name: "8.3", Sites: 5}}, false)
	out := phpBudgetPayload(p)
	for _, k := range []string{"total_str", "system_str", "spare_str", "php_str",
		"db_str", "db_pool_str", "per_proc", "per_proc_how", "notes", "pools", "children"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("返回里缺了 %s", k)
		}
	}
	if out["measured"] != true {
		t.Fatalf("实测值要如实标成实测")
	}
	pools, _ := out["pools"].([]map[string]any)
	if len(pools) != 1 || pools[0]["note"] == "" {
		t.Fatalf("每个池都要带一句人话：%+v", pools)
	}
}

// 每进程内存的来路要原样传到页面上：真机常见「空载 11M，按上限一半垫到 64M」，
// 这种说成"实测"就是把保守值冒充成量出来的值。
func TestPerProcHowIsHonest(t *testing.T) {
	how := "空载实测 12.0 MB，真跑起网站会涨，按 php.ini 内存上限的一半垫到 64.0 MB"
	p := buildCapacityPlan(1963, 2, 64, true, how,
		[]phpPoolDemand{{Name: "8.3", Sites: 0}}, false)
	out := phpBudgetPayload(p)
	if got, _ := out["per_proc_how"].(string); got != how {
		t.Fatalf("来路被改了：%q", got)
	}
	// 没给来路的纯估算，必须自己落成"估的"，不能借 measured 冒充实测
	p2 := buildCapacityPlan(8192, 4, 0, false, "",
		[]phpPoolDemand{{Name: "8.3", Sites: 0}}, false)
	got2, _ := phpBudgetPayload(p2)["per_proc_how"].(string)
	if !strings.Contains(got2, "估的") {
		t.Fatalf("没实测该标成估的，实际 %q", got2)
	}
}

func TestCapacityPreviewAPI(t *testing.T) {
	body := strings.NewReader(`{"total_gb":64,"cores":32,"sites":10}`)
	req := httptest.NewRequest(http.MethodPost, "/api/capacity/preview", body)
	w := httptest.NewRecorder()
	apiCapacityPreview(w, req)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("64G 该能算出来，实际：%s", w.Body.String())
	}
	data, _ := resp["data"].(map[string]any)
	if got, _ := data["total_mb"].(float64); int64(got) != 65536 {
		t.Fatalf("64G 该是 65536M，实际 %v", data["total_mb"])
	}
	if got, _ := data["children"].(float64); got <= 0 {
		t.Fatalf("64G 上进程数不该是 0：%s", w.Body.String())
	}
	if got, _ := data["db_conns"].(float64); got < 40 {
		t.Fatalf("连接数不能少于 40，实际 %v", data["db_conns"])
	}
	if data["simulated"] != true {
		t.Fatalf("模拟结果要标明是模拟的")
	}
}

// 参数乱就直说，不许瞎算：0 和 5PB 都该被拦。
func TestCapacityPreviewBadParam(t *testing.T) {
	for _, payload := range []string{`{}`, `{"total_gb":0}`, `{"total_mb":9999999999}`, `{"total_gb":16,"sites":99999}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/capacity/preview", strings.NewReader(payload))
		w := httptest.NewRecorder()
		apiCapacityPreview(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s 这是业务错误，不该是 HTTP %d", payload, w.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if code, _ := resp["code"].(float64); code == 0 {
			t.Fatalf("%s 该被拦下来，实际算过了：%s", payload, w.Body.String())
		}
	}
}

// 只填内存不填核数时按每 4G 一核估，结果仍要能出一份完整账。
func TestCapacityPreviewGuessesCores(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/capacity/preview",
		strings.NewReader(`{"total_gb":16}`))
	w := httptest.NewRecorder()
	apiCapacityPreview(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	data, _ := resp["data"].(map[string]any)
	if got, _ := data["cores"].(float64); got != 4 {
		t.Fatalf("16G 没填核数该按 4 核估，实际 %v", data["cores"])
	}
	if data["total_str"] == "" || data["notes"] == nil {
		t.Fatalf("账要能完整给出来：%s", w.Body.String())
	}
}

// ===== 原 capacity_budget_test.go 的文件头注释 =====
// 内存账的测试。这一组钉住的是"账不能不平"：四家加起来不许超总内存、每个数字
// 不许是 0 或者荒谬值、机器越大算出来的值和进程数不许变小。

// ===== 原 capacity_budget_test.go =====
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

// ===== 原 capacity_apply_test.go =====
// 改配置这件事只有两个纯函数能测（写盘、重启得有真机），但恰恰是这两个最容易出错：
// 一个是"改哪、怎么改"，一个是"读回来对不对"。都钉死。
func TestDBCapRenderReplaceInPlace(t *testing.T) {
	raw := `[client]
socket = /var/lib/mysql/mysql.sock

[mysqld]
datadir = /var/lib/mysql
innodb_buffer_pool_size = 128M
max_connections = 151
bind-address = 127.0.0.1

[mysqldump]
quick
`
	got := dbCapRender(raw, 410, 40)

	if !strings.Contains(got, "innodb_buffer_pool_size = 410M") {
		t.Fatalf("buffer pool 没换成 410M：\n%s", got)
	}
	if !strings.Contains(got, "max_connections = 40") {
		t.Fatalf("连接数没换成 40：\n%s", got)
	}
	// 别人的东西一行都不许动
	for _, keep := range []string{"datadir = /var/lib/mysql", "bind-address = 127.0.0.1", "socket = /var/lib/mysql/mysql.sock", "[mysqldump]", "quick"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("原有配置被改丢了：%q\n%s", keep, got)
		}
	}
	// 旧值不许残留（否则两条同名键，读的人以为没生效）
	if strings.Contains(got, "128M") || strings.Contains(got, "151") {
		t.Fatalf("旧值还在：\n%s", got)
	}
}

func TestDBCapRenderAppendIntoSection(t *testing.T) {
	// 段里两个键都没有：必须加到 [mysqld] 段尾、下一个段头之前，不能跑到别的段里
	raw := `[mysqld]
datadir = /var/lib/mysql

[client]
socket = /tmp/mysql.sock
`
	got := dbCapRender(raw, 256, 40)
	idxMysqld := strings.Index(got, "[mysqld]")
	idxClient := strings.Index(got, "[client]")
	idxPool := strings.Index(got, "innodb_buffer_pool_size = 256M")
	if idxPool < 0 {
		t.Fatalf("没写进去：\n%s", got)
	}
	if !(idxMysqld < idxPool && idxPool < idxClient) {
		t.Fatalf("写错段了：pool 在 %d，mysqld 在 %d，client 在 %d\n%s", idxPool, idxMysqld, idxClient, got)
	}
}

func TestDBCapRenderNoSection(t *testing.T) {
	// 整份文件连 [mysqld] 都没有：补一段出来，而不是把键丢在文件顶层当垃圾
	got := dbCapRender("!includedir /etc/my.cnf.d\n", 512, 60)
	if !strings.Contains(got, "[mysqld]") {
		t.Fatalf("没补 [mysqld] 段：\n%s", got)
	}
	if !strings.Contains(got, "innodb_buffer_pool_size = 512M") || !strings.Contains(got, "max_connections = 60") {
		t.Fatalf("键没写进去：\n%s", got)
	}
	if !strings.Contains(got, "!includedir /etc/my.cnf.d") {
		t.Fatalf("原有内容被吃掉了：\n%s", got)
	}
}

// 幂等：用户手欠点两下"写进去"，配置里不该多出两份注释和两行重复键。
func TestDBCapRenderIdempotent(t *testing.T) {
	raw := "[mysqld]\ndatadir = /var/lib/mysql\n"
	once := dbCapRender(raw, 410, 40)
	twice := dbCapRender(once, 410, 40)
	if once != twice {
		t.Fatalf("跑两遍结果不一样（不幂等）：\n第一次：\n%s\n第二次：\n%s", once, twice)
	}
	if n := strings.Count(twice, dbCapMark); n != 1 {
		t.Fatalf("注释标记出现了 %d 次，应该只有 1 次", n)
	}
	if n := strings.Count(twice, dbCapPoolKey+" ="); n != 1 {
		t.Fatalf("buffer pool 出现了 %d 行，应该只有 1 行", n)
	}
}

// 同一个键在段里写了两遍（发行版配置里真会有）：改完只留一行，
// 否则 INI 后者覆盖前者，用户看到两行不同数字会以为改坏了。
func TestDBCapRenderDedup(t *testing.T) {
	raw := "[mysqld]\nmax_connections = 151\ninnodb_buffer_pool_size = 128M\nmax_connections = 200\n"
	got := dbCapRender(raw, 410, 40)
	if n := strings.Count(got, "max_connections"); n != 1 {
		t.Fatalf("max_connections 还有 %d 行：\n%s", n, got)
	}
	if !strings.Contains(got, "max_connections = 40") {
		t.Fatalf("值不对：\n%s", got)
	}
}

// 值能读回来：写进去的是 410M，读出来就是 410（MB）。
// 大小写、空格、等号两边留白都得分得清。
func TestDBCapFileValues(t *testing.T) {
	raw := `[mysqld]
Innodb_Buffer_Pool_Size = 410M
Max_Connections=40
`
	pool, conns := dbCapFileValues(raw)
	if pool != 410 {
		t.Fatalf("buffer pool 读成 %d，应该是 410", pool)
	}
	if conns != 40 {
		t.Fatalf("连接数读成 %d，应该是 40", conns)
	}
}

// 键看着像、其实是别的（innodb_buffer_pool_instances、max_connections_extra）不许被认成同一个。
func TestDBCapFileValuesNoFalseMatch(t *testing.T) {
	raw := "[mysqld]\ninnodb_buffer_pool_instances = 8\nmax_connections_extra = 99\n"
	pool, conns := dbCapFileValues(raw)
	if pool != -1 || conns != -1 {
		t.Fatalf("把相近的键认成目标键了：pool=%d conns=%d", pool, conns)
	}
}

// 算账用的必须和页面上那本账是同一套：dbCapSuggest 就是 buildCapacityPlan 的出口。
// 这里只验"账上的 buffer pool 不可能比数据库总预算还大"这条底线。
func TestDBCapSuggestWithinBudget(t *testing.T) {
	pool, conns, dbBudget, ok := dbCapSuggest()
	if !ok {
		t.Skip("这台机器读不到内存，跳过")
	}
	if pool > dbBudget {
		t.Fatalf("buffer pool %dM 超过了数据库预算 %dM", pool, dbBudget)
	}
	if conns < 40 {
		t.Fatalf("连接数 %d 少于地板 40", conns)
	}
}

// 用测试机上那份真实的配置当输入：段里六行别人的设置，一个都不许少、顺序也不许乱。
// 之前有一版把非目标键全删了，这条用例就是为它留的。
func TestDBCapRenderKeepsOtherKeys(t *testing.T) {
	raw := `[server]
[mysqld]
bind-address=127.0.0.1
datadir=/var/lib/mysql
socket=/var/lib/mysql/mysql.sock
log-error=/var/log/mariadb/mariadb.log
pid-file=/run/mariadb/mariadb.pid
#
# * Galera-related settings
#
[galera]
`
	got := dbCapRender(raw, 410, 40)
	keep := []string{
		"[server]", // 在文件最前面，顺序检查要按文件里的真实次序排
		"bind-address=127.0.0.1",
		"datadir=/var/lib/mysql",
		"socket=/var/lib/mysql/mysql.sock",
		"log-error=/var/log/mariadb/mariadb.log",
		"pid-file=/run/mariadb/mariadb.pid",
		"# * Galera-related settings",
		"[galera]",
	}
	prev := -1
	for _, k := range keep {
		i := strings.Index(got, k)
		if i < 0 {
			t.Fatalf("原有行被删掉了：%q\n%s", k, got)
		}
		if i < prev {
			t.Fatalf("原有行的顺序被打乱了：%q\n%s", k, got)
		}
		prev = i
	}
	// 两个新键必须贴在 pid-file 之后、那堆 galera 注释之前，
	// 不能漂到注释底下去让人以为是 galera 的配置
	iPid := strings.Index(got, "pid-file=/run/mariadb/mariadb.pid")
	iPool := strings.Index(got, "innodb_buffer_pool_size = 410M")
	iGal := strings.Index(got, "# * Galera-related settings")
	if !(iPid < iPool && iPool < iGal) {
		t.Fatalf("新键位置不对（pid=%d pool=%d galera注释=%d）：\n%s", iPid, iPool, iGal, got)
	}
}

// 有些发行版把 MariaDB 专属设置全放在 [mariadb] 段，文件里根本没有 [mysqld]。
// 这时候要写进已有的 [mariadb]，而不是另造一个 [mysqld] 段在人家文件里多开一块。
func TestDBCapRenderMariadbSectionOnly(t *testing.T) {
	raw := `[client]
socket = /run/mysqld/mysqld.sock

[mariadb]
bind-address = 127.0.0.1
datadir = /var/lib/mysql
`
	got := dbCapRender(raw, 512, 60)
	if strings.Contains(got, "[mysqld]") {
		t.Fatalf("文件里没有 [mysqld] 却造了一个：\n%s", got)
	}
	iMar := strings.Index(got, "[mariadb]")
	iPool := strings.Index(got, "innodb_buffer_pool_size = 512M")
	if iPool < 0 || iPool < iMar {
		t.Fatalf("[mariadb] 段里没写进去：\n%s", got)
	}
	if !strings.Contains(got, "datadir = /var/lib/mysql") {
		t.Fatalf("别人的键被删了：\n%s", got)
	}
}

// 两个段里各写了一个不同的值（真配置里见过）：改完整份文件只能剩一行，
// 否则 [mariadb] 覆盖 [mysqld]，用户看到两个数字会以为改了没生效。
func TestDBCapRenderTwoSectionsOneValue(t *testing.T) {
	raw := `[mysqld]
innodb_buffer_pool_size = 128M
datadir = /var/lib/mysql

[mariadb]
innodb_buffer_pool_size = 256M
`
	got := dbCapRender(raw, 410, 40)
	if n := strings.Count(got, "innodb_buffer_pool_size"); n != 1 {
		t.Fatalf("两个段加起来还有 %d 行 buffer pool：\n%s", n, got)
	}
	if n := strings.Count(got, "max_connections"); n != 1 {
		t.Fatalf("max_connections 有 %d 行：\n%s", n, got)
	}
	if !strings.Contains(got, "innodb_buffer_pool_size = 410M") {
		t.Fatalf("值不对：\n%s", got)
	}
	if !strings.Contains(got, "datadir = /var/lib/mysql") {
		t.Fatalf("别人的键被删了：\n%s", got)
	}
	// 整份文件里不该还留着旧数字
	if strings.Contains(got, "128M") || strings.Contains(got, "256M") {
		t.Fatalf("旧值没清干净：\n%s", got)
	}
	// 再跑一遍必须一样
	if again := dbCapRender(got, 410, 40); again != got {
		t.Fatalf("两个段的场景不幂等：\n%s\n---\n%s", got, again)
	}
}
