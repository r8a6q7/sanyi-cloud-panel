package panel

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFrozenEntriesStayOut 是 D-20261223-14 那道闸的门闩。
//
// doccheck 的 NO_NAV 白名单只保证「页面在、菜单不在」不报错，它拦不住有人
// 顺手把入口加回去——加回去 doccheck 一声不响。这条测试直接渲染出来看 HTML：
// 客户入口、白标卡的开关、「给客户发信」的勾选，这三样都不许再出现。
//
// 真要解冻（D-20261223-16 三条同时满足）时，改这里的断言就是明确动作，
// 不会像改注释那样悄悄过去。
func TestFrozenEntriesStayOut(t *testing.T) {
	base := PageData{
		PanelName: "X", PanelVersion: "1", CurrentUsername: "admin",
		IsAdmin: true, RoleName: "管理员", Settings: map[string]any{},
	}

	cases := []struct {
		page   string
		tab    string
		needle string
		why    string
	}{
		{"sites", "", `href="/customers"`, "左侧菜单不该再有「客户」入口"},
		{"settings", "update", `id="wl-off"`, "设置页不该再有白标卡的开关"},
		{"settings", "notice", `id="mail-notify-on"`, "设置页不该再有「给客户发信」的勾选"},
	}

	for _, c := range cases {
		d := base
		d.Active = c.page
		d.SettingsTab = c.tab
		w := httptest.NewRecorder()
		renderPage(w, c.page, d)
		if strings.Contains(w.Body.String(), c.needle) {
			t.Errorf("%s：%s（页面里找到了 %s）", c.page, c.why, c.needle)
		}
	}
}
