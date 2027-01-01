package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 坏 JSON 和超大 body 以前会被当成空 map 收下，接口照自己的"传了才改"往下走，
// 最后回 200 加一句"已保存"——面板说存了，其实一个字节都没动。
// 这一层就是来堵这个的：要么明确说没收，要么原样把 body 交给下游。
func TestJSONBodyGuard(t *testing.T) {
	var got string
	var calls int
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		got = strVal(jsonBody(r), "name")
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		name    string
		ct      string
		body    string
		wantSt  int
		wantHit bool
	}{
		{"合法 JSON 放行", "application/json", `{"name":"网站一"}`, http.StatusOK, true},
		{"坏 JSON 拒掉", "application/json", `{"name":"网站一",}`, http.StatusBadRequest, false},
		{"空 body 放行", "application/json", "", http.StatusOK, true},
		{"表单不归它管", "application/x-www-form-urlencoded", `name=网站一&x=1`, http.StatusOK, true},
		{"multipart 不归它管", "multipart/form-data; boundary=x", `--x--`, http.StatusOK, true},
		{"带 charset 也算 JSON", "application/json; charset=utf-8", `{"name":"站二"}`, http.StatusOK, true},
	}
	for _, c := range cases {
		got, calls = "", 0
		req := httptest.NewRequest("POST", "/api/whatever", strings.NewReader(c.body))
		req.Header.Set("Content-Type", c.ct)
		rec := httptest.NewRecorder()
		jsonBodyGuard(next).ServeHTTP(rec, req)
		if rec.Code != c.wantSt {
			t.Fatalf("%s：状态 %d，想要 %d（body=%s）", c.name, rec.Code, c.wantSt, rec.Body.String())
		}
		if (calls > 0) != c.wantHit {
			t.Fatalf("%s：下游被调用=%v，想要 %v", c.name, calls > 0, c.wantHit)
		}
		if c.wantHit && c.wantSt == http.StatusOK && strings.Contains(c.body, `"name"`) {
			// 下游必须还能把 body 读出来：放回去的 reader 不能被提前读空
			if got == "" {
				t.Fatalf("%s：下游读不到 body 了", c.name)
			}
		}
	}
}

// 超上限要明确回"太大"，不能截一半拿去解析。
func TestJSONBodyGuardTooLarge(t *testing.T) {
	hit := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true })
	big := `{"k":"` + strings.Repeat("x", jsonBodyMaxLen) + `"}`
	req := httptest.NewRequest("POST", "/api/whatever", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	jsonBodyGuard(next).ServeHTTP(rec, req)
	if hit {
		t.Fatal("超大 body 不该进到下游")
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if m["code"] != float64(codeTooLarge) {
		t.Fatalf("该回 codeTooLarge，实际 %v", m["code"])
	}
	if msg, _ := m["msg"].(string); !strings.Contains(msg, "太大") {
		t.Fatalf("提示得说清是太大：%q", msg)
	}
}

// 拒的时候要说"这一次什么都没改"，别让人猜到底改没改。
func TestJSONBodyGuardBadJSONWording(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	req := httptest.NewRequest("POST", "/api/whatever", strings.NewReader(`{"a":1`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	jsonBodyGuard(next).ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	msg, _ := m["msg"].(string)
	if !strings.Contains(msg, "什么都没改") {
		t.Fatalf("提示里得写清没改：%q", msg)
	}
}
