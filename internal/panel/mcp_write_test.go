package panel

// MCP 写工具（建站/改站/启停）的边界与话术。
//
// 这一层最容易出的事不是"功能没做"，而是"AI 以为自己做了什么，其实没有"：
// 比如启停接口是翻转语义，AI 说"确保它开着"，盲翻一下反而把站停了。
// 所以这里盯三件事：单站令牌不能建站、翻转类动作要按现状幂等、报错要说清是谁的问题。

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func mcpTokenReq(t *testing.T, tok *APIToken) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/mcp", nil)
	r = withSession(r, &Session{Username: "api:" + tok.Name, Role: RoleAdmin})
	r = withAPIToken(r, tok)
	return httptest.NewRecorder()
}

func mcpRunTool(t *testing.T, name string, tok *APIToken, args map[string]any) (any, error) {
	t.Helper()
	w := mcpTokenReq(t, tok)
	r := httptest.NewRequest("POST", "/mcp", nil)
	r = withSession(r, &Session{Username: "api:" + tok.Name, Role: RoleAdmin})
	r = withAPIToken(r, tok)
	_ = w
	for i := range mcpTools {
		if mcpTools[i].name == name {
			return mcpTools[i].run(r, args)
		}
	}
	t.Fatalf("没有这个工具：%s", name)
	return nil, nil
}

func mcpToolByName(t *testing.T, name string) *mcpTool {
	t.Helper()
	for i := range mcpTools {
		if mcpTools[i].name == name {
			return &mcpTools[i]
		}
	}
	t.Fatalf("没有这个工具：%s", name)
	return nil
}

// 单站令牌不准建站：它本来只够着一个站，建新站等于越界。
func TestMCPCreateSiteDeniedForSiteToken(t *testing.T) {
	withTestDB(t, func() {
		tok := &APIToken{ID: 1, Name: "只给一个站", Level: apiLevelWrite, SiteID: 7}
		_, err := mcpRunTool(t, "create_site", tok, map[string]any{"name": "newsite"})
		if err == nil || !strings.Contains(err.Error(), "只管一个站") {
			t.Fatalf("单站令牌建站应当被拒，实际：%v", err)
		}
	})
}

// 三个写工具都必须标成 write，否则只读令牌也能改东西。
func TestMCPWriteToolsTaggedWrite(t *testing.T) {
	for _, name := range []string{"create_site", "update_site", "toggle_site"} {
		tool := mcpToolByName(t, name)
		if !tool.write {
			t.Fatalf("%s 没标成写工具，只读令牌就能用它", name)
		}
		if !tool.ownLock {
			t.Fatalf("%s 必须自己管锁：它复用的 handler 内部本来就拿锁，外面再套一把就是自锁", name)
		}
	}
}

// 改备注这类"不碰 nginx"的改动，走 MCP 也得真的落到台账上。
func TestMCPUpdateSiteRemark(t *testing.T) {
	withTestDB(t, func() {
		db.Settings["multi_user_enabled"] = "1"
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(11, 1, "mysite")
		db.Sites = []Site{s}

		tok := &APIToken{ID: 2, Name: "写作", Level: apiLevelWrite}
		out, err := mcpRunTool(t, "update_site", tok, map[string]any{"name": "mysite", "remark": "AI 改的备注"})
		if err != nil {
			t.Fatalf("改备注失败：%v", err)
		}
		if m, ok := out.(map[string]any); !ok || m["message"] == "" {
			t.Fatalf("回话里没有说明：%#v", out)
		}
		if db.Sites[0].Remark != "AI 改的备注" {
			t.Fatalf("台账里没改上：%q", db.Sites[0].Remark)
		}
	})
}

// 站点不存在时报错要说清是哪个站，别含糊。
func TestMCPUpdateSiteUnknownName(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		tok := &APIToken{ID: 3, Name: "写作", Level: apiLevelWrite}
		_, err := mcpRunTool(t, "update_site", tok, map[string]any{"name": "nosuch", "remark": "x"})
		if err == nil || !strings.Contains(err.Error(), "nosuch") {
			t.Fatalf("找不到站要把名字说出来，实际：%v", err)
		}
		if _, err := mcpRunTool(t, "update_site", tok, map[string]any{"id": 999, "remark": "x"}); err == nil {
			t.Fatal("不存在的 id 应当报错")
		}
	})
}

// 启停是翻转语义，工具层必须先看现状：已经在目标状态就别翻。
// 这条要是错了，AI 一句"确保它开着"会把正在跑的站停掉。
func TestMCPToggleIsIdempotent(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(21, 1, "alive")
		s.Status = 1
		db.Sites = []Site{s}
		tok := &APIToken{ID: 4, Name: "写作", Level: apiLevelWrite}

		out, err := mcpRunTool(t, "toggle_site", tok, map[string]any{"name": "alive", "enabled": true})
		if err != nil {
			t.Fatalf("本来就是开着的，应当直接回话而不是报错：%v", err)
		}
		m, _ := out.(map[string]any)
		if m == nil || !strings.Contains(strVal(m, "message"), "本来就是开着的") {
			t.Fatalf("回话没说清没动：%#v", out)
		}
		if db.Sites[0].Status != 1 {
			t.Fatal("已经在目标状态，状态却被翻了")
		}
		if _, err := mcpRunTool(t, "toggle_site", tok, map[string]any{"name": "alive"}); err == nil {
			t.Fatal("enabled 没传应当报错，不能默认翻一下")
		}
	})
}

// 单站点令牌只能碰自己那个站。
//
// 这一条是真机上抓出来的：REST 那边单站令牌被 apiAuth 的路径白名单挡在
// PUT /api/sites/{id} 外面，但 MCP 是把请求直接喂给 handler 的，绕过了那道白名单——
// 于是"只管 A 站"的钥匙真把 B 站改了。守卫必须补在工具层。
func TestMCPWriteToolsRespectSiteTokenScope(t *testing.T) {
	withTestDB(t, func() {
		db.Settings["multi_user_enabled"] = "1"
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		mine := mkSite(31, 1, "mine")
		other := mkSite(32, 1, "other")
		db.Sites = []Site{mine, other}

		tok := &APIToken{ID: 5, Name: "只管 mine", Level: apiLevelWrite, SiteID: 31}
		if _, err := mcpRunTool(t, "update_site", tok, map[string]any{"id": 32, "remark": "越界"}); err == nil {
			t.Fatal("单站令牌改到了别人的站")
		} else if !strings.Contains(err.Error(), "mine") {
			t.Fatalf("报错要说清它只管哪个站，实际：%v", err)
		}
		if db.Sites[1].Remark == "越界" {
			t.Fatal("别人的站被真改了")
		}
		if _, err := mcpRunTool(t, "toggle_site", tok, map[string]any{"id": 32, "enabled": false}); err == nil {
			t.Fatal("单站令牌停掉了别人的站")
		}
		if _, err := mcpRunTool(t, "update_site", tok, map[string]any{"id": 31, "remark": "自己站"}); err != nil {
			t.Fatalf("改自己站应当允许：%v", err)
		}
		if db.Sites[0].Remark != "自己站" {
			t.Fatalf("自己站没改上：%q", db.Sites[0].Remark)
		}
	})
}
