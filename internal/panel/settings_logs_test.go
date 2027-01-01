package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 设置页日志卡头上写的就是「最近 50 条」，接口以前把整本台账全塞给前端：
// 测试机攒到 183 条，这一张卡撑出十几屏，改个密码得先滚过一整墙日志。
// 这条测试守两件事：只给 50 条；最新的排最前。
func TestSettingsLogsCappedAndNewestFirst(t *testing.T) {
	guardStore(t, map[string]string{})
	for i := 1; i <= 120; i++ {
		db.logOp("admin", "测动作", fmt.Sprintf("第 %d 条", i))
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings/logs?type=operation", nil)
	rec := httptest.NewRecorder()
	apiSettingsLogs(rec, req)

	var resp struct {
		Data []OperationLog `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if len(resp.Data) != settingsLogRows {
		t.Fatalf("应有 %d 条，实际 %d 条", settingsLogRows, len(resp.Data))
	}
	if got := resp.Data[0].Detail; got != "第 120 条" {
		t.Fatalf("最新一条应排最前，实际第一行是 %q", got)
	}
	if got := resp.Data[len(resp.Data)-1].Detail; got != "第 71 条" {
		t.Fatalf("末尾应是第 71 条（120-50+1），实际 %q", got)
	}
}

// 登录日志走同一条路，也得截，也得新的在前。
func TestLoginLogsCappedAndNewestFirst(t *testing.T) {
	guardStore(t, map[string]string{})
	for i := 1; i <= 80; i++ {
		db.logLogin("admin", "1.2.3.4", "ok", fmt.Sprintf("第 %d 次", i))
	}

	req := httptest.NewRequest(http.MethodGet, "/api/settings/logs?type=login", nil)
	rec := httptest.NewRecorder()
	apiSettingsLogs(rec, req)

	var resp struct {
		Data []LoginLog `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if len(resp.Data) != settingsLogRows {
		t.Fatalf("应有 %d 条，实际 %d 条", settingsLogRows, len(resp.Data))
	}
	if got := resp.Data[0].Msg; got != "第 80 次" {
		t.Fatalf("最新一条应排最前，实际 %q", got)
	}
}

// 一条日志都没有时给 []，不能给 null —— 前端 rows.map() 遇 null 当场抛错。
func TestSettingsLogsEmptyIsArray(t *testing.T) {
	guardStore(t, map[string]string{})
	req := httptest.NewRequest(http.MethodGet, "/api/settings/logs?type=operation", nil)
	rec := httptest.NewRecorder()
	apiSettingsLogs(rec, req)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if string(m["data"]) != "[]" {
		t.Fatalf("空日志应输出 []，实际 %s", m["data"])
	}
}
