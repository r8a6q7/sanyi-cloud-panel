package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 这份接口描述是给外人照着接的，最怕两种烂法：
//   1) 文档里写了条路径，真去调却 404 —— 接的人以为面板坏了；
//   2) 文档里的错误码是手抄的，抄错一位，调用方永远判断不到。
// 所以下面三条：路径拿真实路由核，码表拿 errcodeTable 核，改写行为单独钉。

// fillPath 把 {id} 这种占位换成真实值，好拿去问路由。
func fillPath(p string) string {
	p = strings.ReplaceAll(p, "{deployment_id}", "2")
	p = strings.ReplaceAll(p, "{id}", "1")
	return "/api" + p
}

func TestOpenAPIPathsExistInRouter(t *testing.T) {
	spec := openAPISpec()
	paths, ok := spec["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatal("描述里一条路径都没有")
	}
	mux := newServer()
	for p, v := range paths {
		methods, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s 下面没有方法", p)
		}
		for m := range methods {
			req := httptest.NewRequest(strings.ToUpper(m), fillPath(p), nil)
			_, pattern := mux.Handler(req)
			if pattern == "" {
				t.Fatalf("文档写了 %s %s，真实路由里没有", strings.ToUpper(m), p)
			}
		}
	}
}

func TestOpenAPIErrorCodesAllRegistered(t *testing.T) {
	known := map[int]bool{}
	for _, e := range errcodeTable {
		known[e.Code] = true
	}
	spec := openAPISpec()

	// x-error-codes 必须和码表一字不差
	list, ok := spec["x-error-codes"].([]any)
	if !ok || len(list) != len(errcodeTable) {
		t.Fatalf("x-error-codes 条数 %d，码表 %d", len(list), len(errcodeTable))
	}
	paths := spec["paths"].(map[string]any)
	for p, v := range paths {
		for m, rawOp := range v.(map[string]any) {
			op, ok := rawOp.(map[string]any)
			if !ok {
				continue
			}
			codes, ok := op["x-error-codes"].([]int)
			if !ok {
				continue
			}
			for _, c := range codes {
				if !known[c] {
					t.Fatalf("%s %s 写了个不存在的码 %d", strings.ToUpper(m), p, c)
				}
			}
		}
	}
}

func TestOpenAPISerializes(t *testing.T) {
	b, err := json.Marshal(openAPISpec())
	if err != nil {
		t.Fatalf("描述序列化不了：%v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("描述不是合法 JSON：%v", err)
	}
	if back["openapi"] != "3.0.3" {
		t.Fatalf("openapi 版本该是 3.0.3，实际 %v", back["openapi"])
	}
}

// /api/v1/xxx 要跟 /api/xxx 完全等价，包括查询串；openapi.json 不能被改写走。
func TestAPIVersionAlias(t *testing.T) {
	type seen struct{ path, query string }
	var got seen
	h := apiVersionAlias(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.query = r.URL.Path, r.URL.RawQuery
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/sites?page=2&page_size=5", nil))
	if got.path != "/api/sites" || got.query != "page=2&page_size=5" {
		t.Fatalf("改写不对：path=%q query=%q", got.path, got.query)
	}

	got = seen{}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/v1/ssl/7/renew", nil))
	if got.path != "/api/ssl/7/renew" {
		t.Fatalf("带路径参数没改对：%q", got.path)
	}

	// 老路径一个字节都不许动
	got = seen{}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/sites", nil))
	if got.path != "/api/sites" {
		t.Fatalf("老路径被改了：%q", got.path)
	}

	// openapi.json 是前缀下的新东西，不能被改写成 /api/openapi.json
	got = seen{}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/openapi.json", nil))
	if got.path != "/api/v1/openapi.json" {
		t.Fatalf("openapi.json 被改写了：%q", got.path)
	}

	// 页面路径不受影响
	got = seen{}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/dashboard", nil))
	if got.path != "/dashboard" {
		t.Fatalf("页面路径被改了：%q", got.path)
	}
}
