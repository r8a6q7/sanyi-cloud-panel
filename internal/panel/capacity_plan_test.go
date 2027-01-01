package panel

// 内存账接线层的测试：分池、算进程数、模拟接口。
//
// 盯的是三件容易出事的地方：
//   1. 各池预算加起来必须正好等于 PHP 那份钱（多一分就是超分，少一分就是白扣）
//   2. 每个池的进程数乘每进程内存，不许超过它自己的预算
//   3. 模拟接口不许因为参数乱就写坏东西——它本来就不写，但要保证不乱算

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
