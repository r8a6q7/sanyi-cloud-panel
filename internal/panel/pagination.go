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
