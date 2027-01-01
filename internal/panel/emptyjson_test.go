package panel

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// 空列表要发成 []，不能是 null：前端 ${data.map(...)} 碰到 null 就是一句
// "TypeError: Cannot read properties of null"，用户面前表现为点了没反应。
func TestOkJSONSendsEmptyArrayNotNull(t *testing.T) {
	cases := []struct {
		name string
		in   any
	}{
		{"nil 字符串切片", []string(nil)},
		{"nil 结构切片", []User(nil)},
		{"nil map 切片", []map[string]any(nil)},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		okJSON(w, c.in, "ok")
		body := w.Body.String()
		if strings.Contains(body, `"data":null`) {
			t.Fatalf("%s：还是发成了 null —— %s", c.name, body)
		}
		var got struct {
			Data json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal([]byte(body), &got)
		if string(got.Data) != "[]" {
			t.Fatalf("%s：data 是 %s，应该是 []", c.name, got.Data)
		}
	}
}

// 有内容的时候一个字都不能动（别把正常列表也吞了）。
func TestOkJSONKeepsRealList(t *testing.T) {
	w := httptest.NewRecorder()
	okJSON(w, []string{"a", "b"}, "ok")
	if !strings.Contains(w.Body.String(), `"data":["a","b"]`) {
		t.Fatalf("正常列表被改了：%s", w.Body.String())
	}
}
