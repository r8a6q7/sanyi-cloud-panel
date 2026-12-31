package main

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// 面板名会印在每页标题、侧栏和通知里。以前只挡空值，
// 有人塞过上万字符进 db.json，之后每渲染一页都得背着它。
func TestPanelNameLengthCap(t *testing.T) {
	guardStore(t, map[string]string{})
	readonlySet(false)

	// 60 个字：正好到顶，照收
	long := strings.Repeat("云", panelNameMaxLen)
	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(fmt.Sprintf(`{"panel_name":%q}`, long)))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("%d 个字应该收下：%s", panelNameMaxLen, rec.Body.String())
	}
	if got := db.getSetting("panel_name"); got != long {
		t.Fatalf("名字没存进去：拿到 %d 个字", len([]rune(got)))
	}

	// 61 个字：拒，且不落库
	over := long + "云"
	rec = httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(fmt.Sprintf(`{"panel_name":%q}`, over)))))
	m := guardResp(t, rec)
	if m["code"] == float64(0) || m["code"] == 0 {
		t.Fatalf("超长名字应该被拒：%s", rec.Body.String())
	}
	msg, _ := m["msg"].(string)
	if !strings.Contains(msg, "太长") || !strings.Contains(msg, fmt.Sprint(panelNameMaxLen)) {
		t.Fatalf("拒绝的话得说清上限多少：%q", msg)
	}
	if db.getSetting("panel_name") != long {
		t.Fatal("被拒的名字不该落库")
	}
}

// 中文、英文、emoji 都按"看到的字数"算，不能按字节数——否则中文 20 个字就被当成超长。
func TestPanelNameCapCountsRunes(t *testing.T) {
	guardStore(t, map[string]string{})
	readonlySet(false)
	name := strings.Repeat("云", panelNameMaxLen-2) + "🙂🙂"
	if n := len([]rune(name)); n != panelNameMaxLen {
		t.Fatalf("测试数据不对：%d", n)
	}
	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(fmt.Sprintf(`{"panel_name":%q}`, name)))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("带 emoji 的 %d 个字应该收下（按字数算不是按字节）：%s", panelNameMaxLen, rec.Body.String())
	}
}
