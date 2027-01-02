package panel

// 对外 API 的列表分页。
//
// 规矩：请求里不带 page 参数，就跟以前一样返回整个数组（老前端、老脚本不受影响）；
// 带了 page 参数，才返回带 total/page 的分页信封。这样加能力不破坏旧用法。

import (
	"net/http"
	"strconv"
)

// 单页最多给多少条，防止有人一次拉光整个台账
const maxPageSize = 200

type pagination struct {
	Page     int
	PageSize int
	Enabled  bool // 只有 URL 里显式带了 page 才启用
}

func parsePagination(r *http.Request) pagination {
	raw := r.URL.Query().Get("page")
	if raw == "" {
		return pagination{}
	}
	page, err := strconv.Atoi(raw)
	if err != nil || page < 1 {
		page = 1
	}
	size := 20
	if s := r.URL.Query().Get("page_size"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 1 {
			size = n
		}
	}
	if size > maxPageSize {
		size = maxPageSize
	}
	return pagination{Page: page, PageSize: size, Enabled: true}
}

// paginate 决定一个列表该怎么返回。
// 不分页：原样返回整个切片（JSON 里就是数组）。
// 分页：返回 {items,total,page,page_size,has_more}，items 是当前页那一段。
func paginate[T any](r *http.Request, all []T) any {
	pg := parsePagination(r)
	if !pg.Enabled {
		return all
	}
	total := len(all)
	start := (pg.Page - 1) * pg.PageSize
	if start > total {
		start = total
	}
	end := start + pg.PageSize
	if end > total {
		end = total
	}
	return map[string]any{
		"items":     all[start:end],
		"total":     total,
		"page":      pg.Page,
		"page_size": pg.PageSize,
		"has_more":  end < total,
	}
}

// pageSizeOnly 只给了 page_size、没给 page 时，当成第 1 页。
// 页面就爱这么传：它说"我要 20 条"，不该被理解成"不分页，一次给我一百条"。
func pageSizeOnly(r *http.Request) (pagination, bool) {
	raw := r.URL.Query().Get("page_size")
	if raw == "" {
		return pagination{}, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return pagination{}, false
	}
	if n > maxPageSize {
		n = maxPageSize
	}
	return pagination{Page: 1, PageSize: n, Enabled: true}, true
}

// paginateEnvelope 带附加字段的列表分页。
//
// 为什么要有它：审计账和备份列表各自手抄了一遍切页、边界判断和默认截断，
// 两份写法的兜底不一样（审计账不分页只给 100 条，备份列表给全量）。规则散在两处，
// 下次再加一个列表接口就是第三个版本。收成一处，以后加列表只要一行。
//
// 规则（跟原来两处行为一致，不改变现有响应）：
//   - 带 page 或 page_size：返回 {items,total,page,page_size,has_more}，total 是筛完的总条数；
//   - 都不带：items 最多给 maxDefault 条（0 表示不限），total 是这次给出去的条数；
//   - extra 里的字段（比如备份列表的 orphans）不管分不分页都原样带上。
func paginateEnvelope[T any](r *http.Request, all []T, extra map[string]any, maxDefault int) map[string]any {
	pg := parsePagination(r)
	if !pg.Enabled {
		if p, ok := pageSizeOnly(r); ok {
			pg = p
		}
	}
	out := map[string]any{}
	for k, v := range extra {
		out[k] = v
	}
	if !pg.Enabled {
		items := all
		if maxDefault > 0 && len(items) > maxDefault {
			items = items[:maxDefault]
		}
		// 这里 total 是"这次给你的条数"，不是全库总数：跟这两个接口原来的口径一致，
		// 免得老脚本把 100 当成"库里就 100 条"。要全库总数就带 page 参数。
		out["items"] = items
		out["total"] = len(items)
		return out
	}
	total := len(all)
	start := (pg.Page - 1) * pg.PageSize
	if start > total {
		start = total
	}
	end := start + pg.PageSize
	if end > total {
		end = total
	}
	out["items"] = all[start:end]
	out["total"] = total
	out["page"] = pg.Page
	out["page_size"] = pg.PageSize
	out["has_more"] = end < total
	return out
}
