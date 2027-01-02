package panel

// 分页收敛成一处以后，规则只有三条要钉住：
// 不带参数时不能一次吐几千条、只给 page_size 要当第 1 页、附加字段不管分不分页都得在。
// 审计账原来的"不给就只回最近 100 条"必须还在——那条是给外人看账本时不卡死浏览器用的。

import (
	"net/http/httptest"
	"testing"
)

func envelopeItems(t *testing.T, got any) []string {
	t.Helper()
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("返回值不是 map：%T", got)
	}
	raw, ok := m["items"].([]string)
	if !ok {
		t.Fatalf("items 类型不对：%T", m["items"])
	}
	return raw
}

func TestPaginateEnvelopeNoParamsCapsAndKeepsExtra(t *testing.T) {
	all := make([]string, 300)
	for i := range all {
		all[i] = "x"
	}
	r := httptest.NewRequest("GET", "/api/audit", nil)
	m := paginateEnvelope(r, all, map[string]any{"orphans": 7}, 100)
	if got := envelopeItems(t, m); len(got) != 100 {
		t.Fatalf("不分页没截到 100 条，给了 %d 条——一次吐几千条会把页面卡死", len(got))
	}
	if m["total"] != 100 {
		t.Fatalf("不分页时 total 该是这次给出的条数，得到 %v", m["total"])
	}
	if m["orphans"] != 7 {
		t.Fatalf("附加字段被吞了：%v", m["orphans"])
	}
}

func TestPaginateEnvelopeSizeOnlyMeansFirstPage(t *testing.T) {
	all := make([]string, 55)
	r := httptest.NewRequest("GET", "/api/audit?page_size=20", nil)
	m := paginateEnvelope(r, all, nil, 100)
	if got := envelopeItems(t, m); len(got) != 20 {
		t.Fatalf("只给 page_size 应该当第 1 页给 20 条，给了 %d 条", len(got))
	}
	if m["total"] != 55 || m["page"] != 1 || m["has_more"] != true {
		t.Fatalf("分页信封不对：total=%v page=%v has_more=%v", m["total"], m["page"], m["has_more"])
	}
}

func TestPaginateEnvelopeLastPage(t *testing.T) {
	all := make([]string, 55)
	r := httptest.NewRequest("GET", "/api/audit?page=3&page_size=20", nil)
	m := paginateEnvelope(r, all, nil, 100)
	if got := envelopeItems(t, m); len(got) != 15 {
		t.Fatalf("最后一页该 15 条，给了 %d 条", len(got))
	}
	if m["has_more"] != false {
		t.Fatalf("最后一页 has_more 该是 false")
	}
	// 越界页不能报错，也不能返回负区间
	r2 := httptest.NewRequest("GET", "/api/audit?page=99&page_size=20", nil)
	m2 := paginateEnvelope(r2, all, nil, 100)
	if got := envelopeItems(t, m2); len(got) != 0 {
		t.Fatalf("越界页该给空列表，给了 %d 条", len(got))
	}
}

func TestPaginateEnvelopeNoCapKeepsAll(t *testing.T) {
	all := make([]string, 300)
	r := httptest.NewRequest("GET", "/api/backups", nil)
	m := paginateEnvelope(r, all, nil, 0)
	if got := envelopeItems(t, m); len(got) != 300 {
		t.Fatalf("备份列表不分页时不该截断，给了 %d 条", len(got))
	}
}
