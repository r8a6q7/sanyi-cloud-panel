package panel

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

// 一次请求带好几个字段时，中间有一项不合法就得整体不生效。
// 以前是边校验边写，前面几项已落库、后面报错——用户看到"保存失败"，
// 打开页面却发现名字已经改了，不知道到底该信哪一句。
func TestSettingsPanelAllOrNothing(t *testing.T) {
	guardStore(t, map[string]string{"panel_name": "原来的名字"})
	readonlySet(false)

	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(`{"panel_name":"新名字","sys_guard":"乱写的档位"}`))))
	m := guardResp(t, rec)
	if m["code"] == float64(0) {
		t.Fatalf("档位不合法应该整体拒掉：%s", rec.Body.String())
	}
	if got := db.getSetting("panel_name"); got != "原来的名字" {
		t.Fatalf("前一项不该被写进去，实际名字是 %q", got)
	}
	if msg, _ := m["msg"].(string); !strings.Contains(msg, "什么都没改") {
		t.Fatalf("得说清这一次什么都没改：%q", msg)
	}

	// 全合法的组合照旧一起生效
	rec = httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(`{"panel_name":"新名字","sys_guard":"confirm"}`))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("合法组合应该过：%s", rec.Body.String())
	}
	if db.getSetting("panel_name") != "新名字" {
		t.Fatal("名字没写进去")
	}
	if db.getSetting(sysGuardKey) != sysGuardConfirm {
		t.Fatalf("档位没写进去：%q", db.getSetting(sysGuardKey))
	}
}
