package panel

// 带令牌调用的逐条审计 + 按租户的调用量。
//
// 要回答的问题只有三个，但以前一个都答不全：
//   - 出事了往前翻：哪串钥匙、几点、调了哪个接口、动了哪个站、成没成？
//   - 这个客户这个月用了多少？
//   - 有人拿废令牌在撞吗？

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// auditKeepDays 是按天计数保留多少天。30 天够算"这个月用了多少"，
// 再多就把 store.json 撑成垃圾堆了。
const auditKeepDays = 30

// tokenTenantLabel 这串令牌的调用算谁的账。
//
// 站点令牌 → 那个站的客户；客户没登记就落到"站点：名字"，总比没有强。
// 全局令牌 → 整机。别把全局令牌算到某个客户头上，那会把账算歪。
func tokenTenantLabel(tok *APIToken) string {
	if tok == nil {
		return ""
	}
	if tok.SiteID > 0 {
		for i := range db.Sites {
			s := &db.Sites[i]
			if s.ID != tok.SiteID {
				continue
			}
			if s.CustomerID > 0 {
				for j := range db.Customers {
					if db.Customers[j].ID == s.CustomerID && db.Customers[j].Name != "" {
						return db.Customers[j].Name
					}
				}
			}
			return "站点：" + s.Name
		}
		return "站点（已删）"
	}
	return "整机"
}

// bumpTokenDaily 给令牌今天的计数加一，顺手把过期的日子清掉。
// 调用方已经持有 storeMu，这里只改内存。
func bumpTokenDaily(tok *APIToken, day string) {
	if tok == nil {
		return
	}
	if tok.Daily == nil {
		tok.Daily = map[string]int{}
	}
	tok.Daily[day]++
	// 不必每个请求都遍历：多出来的天数攒到几个再清一次
	if len(tok.Daily) > auditKeepDays+2 {
		cut := time.Now().AddDate(0, 0, -auditKeepDays).Format("2006-01-02")
		for k := range tok.Daily {
			if k < cut { // 日期是 YYYY-MM-DD，字典序就是时间序
				delete(tok.Daily, k)
			}
		}
	}
}

// recordAPICall 记一条带令牌的调用。被拒的也记——扫描器拿废令牌乱撞，
// 正是最该看见的东西，只记成功的等于把报警器只装在门内。
//
// 按令牌 ID 现查、而不是把令牌指针传进来：调用方手里的指针可能指着一份
// 早就被换掉的切片副本，直接读它的字段在 -race 下就是实打实的竞争。
func recordAPICall(r *http.Request, tokenID, status int, cost time.Duration, note string) {
	if db == nil {
		return
	}
	e := AuditEntry{
		Source: "api",
		Method: r.Method,
		Path:   r.URL.Path,
		Status: status,
		CostMS: cost.Milliseconds(),
		IP:     clientIP(r),
		Note:   note,
		Actor:  "无效令牌",
	}
	if tokenID > 0 {
		db.mu.Lock()
		var tok *APIToken
		for i := range db.Tokens {
			if db.Tokens[i].ID == tokenID {
				tok = &db.Tokens[i]
				break
			}
		}
		if tok != nil {
			e.Actor = "api:" + tok.Name
			e.Token = tok.Prefix
			e.Tenant = tokenTenantLabel(tok)
		}
		db.mu.Unlock()
	}
	db.logAudit(e)
}

// auditStatus 从响应壳里取状态码：没显式调过 WriteHeader 就是 200。
func auditStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

// ---------- 查询接口 ----------

// apiAuditList 给页面和排障用：最新的在前，能按来源/谁/租户筛。
func apiAuditList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	source := strings.TrimSpace(q.Get("source"))
	actor := strings.TrimSpace(q.Get("actor"))
	tenant := strings.TrimSpace(q.Get("tenant"))
	// 取个副本再过滤：db.Audits 正在被别的请求追加，切片头不能直接翻
	db.mu.Lock()
	all := append([]AuditEntry(nil), db.Audits...)
	db.mu.Unlock()

	items := make([]AuditEntry, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- {
		e := all[i]
		if source != "" && e.Source != source {
			continue
		}
		if actor != "" && !strings.Contains(e.Actor, actor) {
			continue
		}
		if tenant != "" && e.Tenant != tenant {
			continue
		}
		items = append(items, e)
	}
	pg := parsePagination(r)
	// 只给了 page_size 没给 page 的（页面就爱这么传），当成第 1 页。
	// 否则"要 20 条"会被理解成"不分页"，一次吐一百条出来。
	if !pg.Enabled {
		if v := q.Get("page_size"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 1 {
				if n > maxPageSize {
					n = maxPageSize
				}
				pg = pagination{Page: 1, PageSize: n, Enabled: true}
			}
		}
	}
	if !pg.Enabled {
		// 不分页也别一次吐三千条：默认最多给 100 条
		if len(items) > 100 {
			items = items[:100]
		}
		okJSON(w, map[string]any{"items": items, "total": len(items)}, "")
		return
	}
	total := len(items)
	start := (pg.Page - 1) * pg.PageSize
	if start > total {
		start = total
	}
	end := start + pg.PageSize
	if end > total {
		end = total
	}
	okJSON(w, map[string]any{
		"items": items[start:end], "total": total,
		"page": pg.Page, "page_size": pg.PageSize, "has_more": end < total,
	}, "")
}

// apiTokenUsage 按令牌和租户汇总调用量。
func apiTokenUsage(w http.ResponseWriter, r *http.Request) {
	days := 7
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= auditKeepDays {
			days = n
		}
	}
	from := time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	today := time.Now().Format("2006-01-02")

	db.mu.Lock()
	toks := make([]APIToken, len(db.Tokens))
	copy(toks, db.Tokens)
	db.mu.Unlock()

	type tokRow struct {
		ID     int            `json:"id"`
		Name   string         `json:"name"`
		Prefix string         `json:"prefix"`
		Level  string         `json:"level"`
		Tenant string         `json:"tenant"`
		Status int            `json:"status"`
		Calls  int            `json:"calls"`  // 终身累计
		Today  int            `json:"today"`  // 今天
		Window int            `json:"window"` // 最近 N 天
		Daily  map[string]int `json:"daily,omitempty"`
	}
	rows := make([]tokRow, 0, len(toks))
	tenantSum := map[string]int{}
	tenantToday := map[string]int{}
	daySum := map[string]int{}
	for i := range toks {
		t := &toks[i]
		row := tokRow{
			ID: t.ID, Name: t.Name, Prefix: t.Prefix, Level: t.Level,
			Status: t.Status, Calls: t.Calls, Tenant: tokenTenantLabel(t),
			Daily: map[string]int{},
		}
		for d, n := range t.Daily {
			if d < from {
				continue // 只给窗口内的，前端画图不用再筛
			}
			row.Daily[d] = n
			row.Window += n
			daySum[d] += n
			tenantSum[row.Tenant] += n
			if d == today {
				row.Today += n
				tenantToday[row.Tenant] += n
			}
		}
		rows = append(rows, row)
	}
	// 用得多的排前面，一眼看到谁在跑
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Window != rows[j].Window {
			return rows[i].Window > rows[j].Window
		}
		return rows[i].ID < rows[j].ID
	})

	type tenantRow struct {
		Tenant string `json:"tenant"`
		Window int    `json:"window"`
		Today  int    `json:"today"`
	}
	trows := make([]tenantRow, 0, len(tenantSum))
	for k, v := range tenantSum {
		trows = append(trows, tenantRow{Tenant: k, Window: v, Today: tenantToday[k]})
	}
	sort.Slice(trows, func(i, j int) bool {
		if trows[i].Window != trows[j].Window {
			return trows[i].Window > trows[j].Window
		}
		return trows[i].Tenant < trows[j].Tenant
	})

	// 逐日合计：从 from 到今天就补齐零，别让前端自己补
	series := make([]map[string]any, 0, days)
	start, _ := time.Parse("2006-01-02", from)
	for i := 0; i < days; i++ {
		d := start.AddDate(0, 0, i).Format("2006-01-02")
		series = append(series, map[string]any{"date": d, "total": daySum[d]})
	}

	okJSON(w, map[string]any{
		"days": days, "from": from, "to": today,
		"tokens": rows, "tenants": trows, "daily": series,
	}, "")
}
