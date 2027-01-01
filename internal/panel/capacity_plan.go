// 内存账接到页面上：把"这台机器该怎么分"算成一份能看懂的计划。
//
// 分两层：
//   - capacityPlan 是纯数据的计划（账 + 每个池分多少、能开几个进程）；
//   - phpBudgetPayload 把它翻译成前端吃的 map，顺带写上人话。
//
// 为什么不直接在 handler 里拼：这一层要能被单测钉住（每个池的进程数加起来不许超
// 过它的预算、池分完之后一分不剩），handler 只负责取数和回话。
package panel

import (
	"fmt"
	"net/http"
	"sort"
)

// capacityPlan 是一台机器的容量计划，全部单位 MB。
type capacityPlan struct {
	TotalMB    int64
	Cores      int
	SystemMB   int64
	SpareMB    int64
	AppMB      int64
	PHPTotalMB int64
	DBMB       int64
	DBPoolMB   int64
	DBConns    int64
	// PerProcMB 是"每个 PHP 进程吃多少"用的值；Measured 为假表示是兜底估值，
	// 页面上要如实标出来，不能让用户以为这是实测的。
	PerProcMB int64
	Measured  bool
	// PerProcHow 是"这个每进程内存是怎么来的"一句话，由调用方给（实测中位数 / 按
	// 内存上限垫的 / 估的）。不能只靠 Measured 一个布尔：真机上常见的是"空载实测
	// 11M，但按上限一半垫到 64M"，这种既不是纯估也不是纯实测，含糊说成实测就是骗人。
	PerProcHow string
	Pools      []phpPoolShare
	Notes      []string
}

// poolDemandsFrom 把台账里的站点按 PHP 版本数成池需求。
//
// installed 是机器上装着的版本；站点引用了没装的版本也一并列出来——那种站现在打
// 不开，页面上要能看见它"占了预算却没干活"。
func poolDemandsFrom(sites []Site, installed []phpVersion) []phpPoolDemand {
	counts := map[string]int64{}
	for _, s := range sites {
		if s.PHPEnabled != 1 {
			continue
		}
		v := s.PHPVersion
		if v == "" {
			v = "未指定"
		}
		counts[v]++
	}
	seen := map[string]bool{}
	var out []phpPoolDemand
	for _, v := range installed {
		if seen[v.Version] {
			continue
		}
		seen[v.Version] = true
		out = append(out, phpPoolDemand{Name: v.Version, Sites: counts[v.Version]})
		delete(counts, v.Version)
	}
	// 剩下的：站点在用、但机器上没装（或版本号写错），按名字排一下，结果稳定
	rest := make([]string, 0, len(counts))
	for v := range counts {
		rest = append(rest, v)
	}
	sort.Strings(rest)
	for _, v := range rest {
		out = append(out, phpPoolDemand{Name: v, Sites: counts[v]})
	}
	if len(out) == 0 {
		// 一个 PHP 站都没有，也要给一个池的位置：不然页面上"PHP 合计"是一笔
		// 没有落处的钱，用户看不出这钱给谁了
		out = append(out, phpPoolDemand{Name: "无 PHP 站", Sites: 0})
	}
	return out
}

// buildCapacityPlan 算账 + 分池 + 每池能开几个进程。
//
// perProcMB / measured 由调用方给：有实测给实测中位数并置 measured，没实测给 0，
// 这里按兜底值走并在计划里标成"估的"。
func buildCapacityPlan(totalMB int64, cores int, perProcMB int64, measured bool, perProcHow string, demand []phpPoolDemand, hasApps bool) capacityPlan {
	p := capacityPlan{TotalMB: totalMB, Cores: cores, PerProcMB: perProcMB, Measured: measured, PerProcHow: perProcHow}
	b := splitMemoryBudget(totalMB, hasApps)
	p.SystemMB, p.SpareMB, p.AppMB = b.SystemMB, b.SpareMB, b.AppMB
	p.PHPTotalMB, p.DBMB = b.PHPTotalMB, b.DBMB
	p.Notes = append(p.Notes, b.Notes...)

	if cores < 1 {
		cores = 1
	}
	// 连接数用核数打底：每核 4 个、最少留 40（后台任务、监控、面板自己的连接都要占），
	// 最多 500（再多 buffer pool 就被连接开销吃穿了，得不偿失）
	p.DBConns = clampInt64(int64(cores)*4, 40, 500)
	p.DBPoolMB = dbBufferPoolMB(p.DBMB, p.DBConns, 8)
	if p.DBPoolMB < p.DBMB/2 {
		p.Notes = append(p.Notes, fmt.Sprintf("数据库 %s 里有 %s 是留给 %d 个连接的（每个按 8M 算），buffer pool 只剩 %s",
			mbText(p.DBMB), mbText(p.DBConns*8), p.DBConns, mbText(p.DBPoolMB)))
	} else {
		p.Notes = append(p.Notes, fmt.Sprintf("数据库 %s：buffer pool %s + %d 个连接各留 8M",
			mbText(p.DBMB), mbText(p.DBPoolMB), p.DBConns))
	}

	if perProcMB <= 0 {
		// 兜底值取 40M：比常见空闲值（12~20M）偏高，宁可少开两个也别把机器压死
		p.PerProcMB = 40
		p.Measured = false
	} else if perProcMB < 20 {
		p.PerProcMB = 20
		p.Notes = append(p.Notes, fmt.Sprintf("实测每个进程只有 %dM，低得不像真在跑网站（多半是空进程），按 20M 算", perProcMB))
	} else {
		p.PerProcMB = perProcMB
	}
	if p.PerProcHow == "" {
		if p.Measured {
			p.PerProcHow = "空载实测中位数"
		} else {
			p.PerProcHow = "估的（没有实测值，按偏大的值兜底）"
		}
	}

	shares := splitPHPBudget(b.PHPTotalMB, demand, budgetPoolFloorMB)
	for i := range shares {
		shares[i].Children = childrenFromBudget(shares[i].BudgetMB, p.PerProcMB, 2, 512)
	}
	p.Pools = shares
	return p
}

// poolShareOf 在计划里找某个 PHP 版本的池子。
// 找不到就返回 false——调用方要按"没有这份预算"处理，不能瞎套别的池。
func poolShareOf(pools []phpPoolShare, name string) (phpPoolShare, bool) {
	for _, p := range pools {
		if p.Name == name {
			return p, true
		}
	}
	return phpPoolShare{}, false
}

// phpBudgetPayload 把计划翻成前端用的结构，人话都写在这里。
func phpBudgetPayload(p capacityPlan) map[string]any {
	pools := make([]map[string]any, 0, len(p.Pools))
	var totalChildren int64
	for _, s := range p.Pools {
		pools = append(pools, map[string]any{
			"name":       s.Name,
			"sites":      s.Sites,
			"budget_mb":  s.BudgetMB,
			"children":   s.Children,
			"budget_str": mbText(s.BudgetMB),
			"note": fmt.Sprintf("%s 池：挂 %d 个站，分到 %s，每个进程按 %s 算，最多 %d 个",
				s.Name, s.Sites, mbText(s.BudgetMB), mbText(p.PerProcMB), s.Children),
		})
		totalChildren += s.Children
	}
	perProc := mbText(p.PerProcMB)
	perProcNote := p.PerProcHow
	return map[string]any{
		"total_mb":     p.TotalMB,
		"total_str":    mbText(p.TotalMB),
		"cores":        p.Cores,
		"system_mb":    p.SystemMB,
		"system_str":   mbText(p.SystemMB),
		"spare_mb":     p.SpareMB,
		"spare_str":    mbText(p.SpareMB),
		"app_mb":       p.AppMB,
		"app_str":      mbText(p.AppMB),
		"php_mb":       p.PHPTotalMB,
		"php_str":      mbText(p.PHPTotalMB),
		"db_mb":        p.DBMB,
		"db_str":       mbText(p.DBMB),
		"db_pool_mb":   p.DBPoolMB,
		"db_pool_str":  mbText(p.DBPoolMB),
		"db_conns":     p.DBConns,
		"per_proc_mb":  p.PerProcMB,
		"per_proc":     perProc,
		"measured":     p.Measured,
		"per_proc_how": perProcNote,
		"pools":        pools,
		"children":     totalChildren,
		"notes":        p.Notes,
	}
}

// capacityPreview 是"模拟一台机器"：填总内存和核数，看会怎么配、为什么。
//
// 只算不回写，不读本机、不碰配置。存在的理由是：手上没有 32 核 64G 的机器，而
// 用户要买/要迁的时候必须能先看见结果。
func apiCapacityPreview(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	totalGB := intValOf(m["total_gb"])
	totalMB := intValOf(m["total_mb"])
	if totalGB > 0 {
		totalMB = totalGB * 1024
	}
	if totalMB <= 0 {
		failCode(w, codeBadParam, "填一个总内存（GB），比如 16")
		return
	}
	if totalMB > 4*1024*1024 {
		failCode(w, codeBadParam, "这个数太大了（上限 4TB），先确认单位是 GB 不是 MB")
		return
	}
	cores := intValOf(m["cores"])
	if cores <= 0 {
		// 没填核数就按"内存够大、核也够"的常规配比估：每 4G 一个核，最少 2、最多 64。
		// 核数只影响连接数和 nginx worker，不影响 PHP 进程数，估错一点不致命。
		cores = int(totalMB / 4096)
		if cores < 2 {
			cores = 2
		}
		if cores > 64 {
			cores = 64
		}
	}
	sites := intValOf(m["sites"])
	if sites < 0 || sites == -999 {
		sites = 0
	}
	if sites > 5000 {
		failCode(w, codeBadParam, "站数填得太多了（上限 5000）")
		return
	}

	// 模拟用的池结构：把站数平摊到机器上真装着的 PHP 版本上；一个版本都没装，
	// 就给一个占位池，免得"PHP 合计"这笔钱没有落处。
	var demand []phpPoolDemand
	versions := scanPHPVersions()
	if len(versions) == 0 {
		demand = []phpPoolDemand{{Name: "PHP", Sites: int64(sites)}}
	} else {
		per := int64(0)
		if sites > 0 {
			per = int64(sites) / int64(len(versions))
		}
		for _, v := range versions {
			demand = append(demand, phpPoolDemand{Name: v.Version, Sites: per})
		}
	}
	plan := buildCapacityPlan(int64(totalMB), cores, 0, false, "", demand, false)
	out := phpBudgetPayload(plan)
	out["simulated"] = true
	out["sites"] = sites
	var kids int64
	for _, s := range plan.Pools {
		kids += s.Children
	}
	okJSON(w, out, "按 "+mbText(int64(totalMB))+" 和 "+itoa(cores)+" 核核算完了：这台机器最多开 "+
		itoa(int(kids))+" 个 PHP 进程（分 "+itoa(len(plan.Pools))+" 个池）")
}
