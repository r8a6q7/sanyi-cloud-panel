// 机器内存怎么分账。
//
// 为什么单独一文件：面板里所有"给几个进程、开几个连接"的数字，最后都落到同一本账上
// ——总内存就那么多，PHP、数据库、系统、应用四家分，谁多谁就少。以前这些数散在各处
// 的表单默认值里（"1 核 1G 给 5~10"），大机器上白瞎、小机器上直接 OOM。账算清了，
// 后面的公式才有分母。
//
// 这里的函数全是纯函数：不读 /proc、不碰文件、不写配置。谁去探测、什么时候探测，
// 是调用方的事（见 D-20261222-05：只在安装、建站、手动重检三个时机）。
package panel

import "sort"

// memBudget 是一台机器的内存账，单位 MB。四项之和加余量不超过 TotalMB。
type memBudget struct {
	TotalMB    int64
	SystemMB   int64 // 系统预留：面板自己、nginx、sshd、日志、页缓存
	DBMB       int64 // 数据库：buffer pool + 连接开销
	PHPTotalMB int64 // PHP 全部池加起来能用的内存
	AppMB      int64 // 容器与常驻进程的预留
	SpareMB    int64 // 余量：谁也不给，出事的时候靠它
	Notes      []string
}

// 账里的常量。写成常量不是为了好看，是为了"为什么是这些数"能一次说清：
//   - 系统预留跟着内存走一点（4%），但两头都夹住：小机器至少 512M（nginx 和面板
//     自身的下限），大机器最多 2G（再多也是闲着）。
//   - 余量至少 128M；大机器上给到 8%，但不超过 2G，避免 128G 的机器白留 10G。
//   - PHP 在剩下的内存里拿 45%（小机器 40%），并且总量不超过整机 30%——PHP 进程
//     是"按需涨"的，给太多等于让它在高峰期把数据库的缓冲挤出去。
//   - 数据库拿到剩下的，夹在整机 20%~60%。40%~60% 是 buffer pool 的经验区间，
//     这里再加连接开销，所以下限放到 20%。
const (
	budgetSystemMinMB = 512
	budgetSystemMaxMB = 2048
	budgetSystemPct   = 4
	budgetSpareMinMB  = 128
	budgetSpareMaxMB  = 2048
	budgetSparePct    = 8
	budgetPHPCapPct   = 30
	budgetPHPSharePct = 45
	// 小机器（不到 2G）：PHP 让一让，数据库的缓冲比多开几个 PHP 进程更救命
	budgetPHPShareSmallPct = 40
	budgetSmallLineMB      = 2048
	budgetDBCapPct         = 60
	budgetDBFloorPct       = 20
	budgetAppPct           = 10
	budgetAppMaxMB         = 8192
	// 容器门槛：不到 2G 的机器不给应用留预算，也不让装 Docker（D-20261222-07）
	budgetAppMinTotalMB = 2048
	// PHP 池的地板：一个池至少要能开一个进程，再少就没有意义
	budgetPoolFloorMB = 64
	budgetPHPFloorMB  = 64
	budgetDBFloorMB   = 128
)

// splitMemoryBudget 把总内存切成四份加一份余量。
//
// hasApps 为真才给应用留预算：没装容器的机器上留一份"给未来的应用"，等于现在就让
// PHP 少吃 10%，用户看到的是"这面板配得偏小"，却是为一个还不存在的功能买单。
func splitMemoryBudget(totalMB int64, hasApps bool) memBudget {
	b := memBudget{TotalMB: totalMB}
	if totalMB <= 0 {
		b.Notes = append(b.Notes, "读不到总内存，这次不算账")
		return b
	}
	b.Notes = append(b.Notes, "总内存 "+mbText(totalMB))

	// 1) 系统预留
	switch {
	case totalMB < 1024:
		b.SystemMB = maxInt64(256, totalMB*30/100)
	default:
		b.SystemMB = clampInt64(budgetSystemMinMB+totalMB*budgetSystemPct/100, budgetSystemMinMB, budgetSystemMaxMB)
	}
	b.Notes = append(b.Notes, "系统预留 "+mbText(b.SystemMB)+"（面板自己、nginx、系统进程）")

	// 2) 余量
	b.SpareMB = clampInt64(totalMB*budgetSparePct/100, budgetSpareMinMB, budgetSpareMaxMB)
	if b.SpareMB > totalMB/4 {
		// 极小机器上 8% 连 128M 都不到，直接给到 1/4 就太狠了，退回去按 1/8 算
		b.SpareMB = maxInt64(64, totalMB/8)
	}
	b.Notes = append(b.Notes, "留余量 "+mbText(b.SpareMB)+"（谁也不给，出事靠它兜着）")

	// 3) 应用预留
	if hasApps && totalMB >= budgetAppMinTotalMB {
		b.AppMB = minInt64(totalMB*budgetAppPct/100, budgetAppMaxMB)
		b.Notes = append(b.Notes, "给容器/常驻进程留 "+mbText(b.AppMB))
	} else if hasApps {
		b.Notes = append(b.Notes, "这台机器不到 2G，不给容器留内存（也不建议装 Docker）")
	}

	// 极小的机器（256M 这种）上，"系统 + 余量"可能已经把内存吃光，剩下的算出来是
	// 负数。这时候从余量和系统预留里按序让出一点，保证 PHP 和数据库各有一口——
	// 让出来之后的数仍然在账上，不是凭空变出来的。
	rest := totalMB - b.SystemMB - b.SpareMB - b.AppMB
	if minRest := int64(budgetPoolFloorMB * 2); rest < minRest {
		need := minRest - rest
		take := minInt64(need, maxInt64(0, b.SpareMB-32))
		b.SpareMB -= take
		need -= take
		take = minInt64(need, maxInt64(0, b.SystemMB-96))
		b.SystemMB -= take
		rest = totalMB - b.SystemMB - b.SpareMB - b.AppMB
		if rest < 0 {
			rest = 0
		}
	}

	// 4) PHP 与数据库分剩下的
	sharePct := int64(budgetPHPSharePct)
	if totalMB < budgetSmallLineMB {
		sharePct = budgetPHPShareSmallPct
	}
	php := rest * sharePct / 100
	phpCap := totalMB * budgetPHPCapPct / 100
	if php > phpCap {
		php = phpCap
		b.Notes = append(b.Notes, "PHP 本来想拿剩下的 "+itoa(int(sharePct))+"%，但总数不超过整机 30%，压到 "+mbText(php))
	}
	if php < budgetPHPFloorMB {
		php = minInt64(budgetPHPFloorMB, rest)
	}
	db := rest - php

	// 5) 数据库的两头夹取：超了 60% 把富余退给 PHP，少于 20% 从 PHP 里借
	dbCap := totalMB * budgetDBCapPct / 100
	if db > dbCap {
		spill := db - dbCap
		db = dbCap
		// 退给余量，不退给 PHP：PHP 已经顶到自己 30% 的天花板了，再塞回去就等于
		// 刚立的规矩自己先破。留在余量里，机器内存越大越安全。
		b.SpareMB += spill
		b.Notes = append(b.Notes, "数据库顶到整机 60% 就不再涨，多出来的 "+mbText(spill)+" 退到余量")
	}
	dbFloor := totalMB * budgetDBFloorPct / 100
	if db < dbFloor {
		need := minInt64(dbFloor-db, php-budgetPHPFloorMB)
		if need > 0 {
			db += need
			php -= need
			b.Notes = append(b.Notes, "数据库低于整机 20%，从 PHP 里挪 "+mbText(need)+"过来")
		}
	}

	b.PHPTotalMB = php
	b.DBMB = db
	b.Notes = append(b.Notes, "PHP 合计 "+mbText(php)+"｜数据库 "+mbText(db))
	return b
}

// dbBufferPoolMB 从数据库预算里先扣掉连接开销，剩下的才是 buffer pool。
//
// 为什么要扣：每个连接自己要占排序缓冲、连接缓冲、线程栈，十来个连接就是一两百兆。
// 把 buffer pool 直接设成整个数据库预算，连接一多就把机器顶穿。
func dbBufferPoolMB(dbBudgetMB int64, conns, perConnMB int64) int64 {
	if dbBudgetMB <= 0 {
		return 0
	}
	if perConnMB <= 0 {
		perConnMB = 8
	}
	if conns < 0 {
		conns = 0
	}
	overhead := conns * perConnMB
	pool := dbBudgetMB - overhead
	if pool < budgetDBFloorMB {
		// 连接开销已经把预算吃穿：pool 只留个最小值，剩下的问题交给"连接数是不是开太多"
		return minInt64(budgetDBFloorMB, dbBudgetMB)
	}
	return pool
}

// phpPoolDemand 是一个 PHP 池的需求：池名 + 池里挂了多少站。
type phpPoolDemand struct {
	Name  string
	Sites int64
}

// phpPoolShare 是分给某个池的预算。
type phpPoolShare struct {
	Name     string
	Sites    int64
	BudgetMB int64
	// Children 是"这个池照这份预算能开几个进程"，由 buildCapacityPlan 填。
	// 放在这里而不是另开一张表：预算和进程数分开传，界面上很容易配错行。
	Children int64
}

// splitPHPBudget 把 PHP 总预算按池切开。
//
// 这一步是 D-20261222-15 的核心：池是按 PHP 版本分的，站是池内共享的。如果每个池
// 都拿整机内存算 children，两个版本十个站就是十几倍超分。所以必须先把预算切开，
// 每个池只在自己的那份里算进程数。
//
// 分法：每池先给一份地板（够开一个进程），剩下的按挂站数加权分。挂站多的池多拿，
// 空池（0 个站）也不给 0——它随时可能被挂上站，给 0 就等于"这个版本永远不能用"。
func splitPHPBudget(totalMB int64, pools []phpPoolDemand, floorMB int64) []phpPoolShare {
	n := len(pools)
	if n == 0 {
		return nil
	}
	if floorMB < budgetPoolFloorMB {
		floorMB = budgetPoolFloorMB
	}
	out := make([]phpPoolShare, n)
	if totalMB <= 0 {
		for i, p := range pools {
			out[i] = phpPoolShare{Name: p.Name, Sites: p.Sites}
		}
		return out
	}
	// 预算连地板都给不齐：只能平分，并在调用方那边提示"机器太小，别开这么多版本"
	if totalMB < floorMB*int64(n) {
		each := totalMB / int64(n)
		for i, p := range pools {
			out[i] = phpPoolShare{Name: p.Name, Sites: p.Sites, BudgetMB: each}
		}
		return out
	}

	// 每池先拿地板，剩下的按权重分；权重 = 挂站数，但至少算 1 个站
	rest := totalMB - floorMB*int64(n)
	weights := make([]int64, n)
	var sumW int64
	for i, p := range pools {
		w := p.Sites
		if w < 1 {
			w = 1
		}
		weights[i] = w
		sumW += w
	}
	given := int64(0)
	remainders := make([]int64, n)
	for i := range pools {
		exact := rest * weights[i]
		share := exact / sumW
		remainders[i] = exact % sumW
		out[i] = phpPoolShare{Name: pools[i].Name, Sites: pools[i].Sites, BudgetMB: floorMB + share}
		given += share
	}
	// 整除剩下的零头按余数从大到小补，避免"分完少了 3MB"这种账不平
	left := rest - given
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		if remainders[order[a]] != remainders[order[b]] {
			return remainders[order[a]] > remainders[order[b]]
		}
		return pools[order[a]].Name < pools[order[b]].Name
	})
	for i := int64(0); i < left; i++ {
		out[order[i%int64(n)]].BudgetMB++
	}
	return out
}

// childrenFromBudget 是"这份预算能开几个进程"。
//
// perProcMB 必须是实测的每进程 RSS（取中位数），不是拍脑袋的 30M。给不出实测值时
// 调用方传 0，这里按 40M 兜底，并且这个兜底值偏大——宁可少开两个进程，也别在
// 真实机器上因为算多了直接 OOM。
func childrenFromBudget(budgetMB, perProcMB, minC, maxC int64) int64 {
	if budgetMB <= 0 {
		return 0
	}
	if perProcMB <= 0 {
		perProcMB = 40
	}
	if perProcMB < 20 {
		// 小于 20M 的"实测值"基本是把空进程也算进去了，不能信
		perProcMB = 20
	}
	n := budgetMB / perProcMB
	if minC < 1 {
		minC = 1
	}
	if maxC < minC {
		maxC = minC
	}
	return clampInt64(n, minC, maxC)
}

// fitIntoBudget 把用户手填的数塞回总预算里，超出时按固定顺序削。
//
// 削减顺序：应用 → PHP → 数据库。系统预留和余量不砍——砍了这两样，机器自己先出事，
// 而这种事故用户根本归不到"我多填了几个进程"上。削到地板还装不下，就如实说撑不住，
// 不假装成功（D-20261222-03 要的就是这个"明确的优先级"）。
func fitIntoBudget(want memBudget) (memBudget, []string) {
	b := want
	var notes []string
	sum := b.SystemMB + b.SpareMB + b.AppMB + b.PHPTotalMB + b.DBMB
	if b.TotalMB <= 0 || sum <= b.TotalMB {
		return b, notes
	}
	over := sum - b.TotalMB

	cut := func(field *int64, floor int64, name string) {
		if over <= 0 {
			return
		}
		can := *field - floor
		if can <= 0 {
			return
		}
		take := minInt64(can, over)
		*field -= take
		over -= take
		notes = append(notes, name+"削掉 "+mbText(take))
	}
	cut(&b.AppMB, 0, "应用预留")
	cut(&b.PHPTotalMB, budgetPHPFloorMB, "PHP")
	cut(&b.DBMB, budgetDBFloorMB, "数据库")
	if over > 0 {
		notes = append(notes, "削到地板还差 "+mbText(over)+"，这台机器装不下你填的数，得减站点或换机器")
	}
	return b, notes
}

// mbText 把 MB 写成人话。日志和页面都用它，免得一处 GB 一处 MB。
func mbText(mb int64) string {
	if mb < 0 {
		mb = 0
	}
	return humanSize(mb << 20)
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
