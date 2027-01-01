package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
)

// ===== 原 api_helpers.go =====
// ---------- 请求 JSON 解析 ----------// 限制请求体大小，防止恶意大请求拖垮内存
func jsonBody(r *http.Request) map[string]any {
	var m map[string]any
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = json.Unmarshal(body, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func strVal(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// ---------- 工具 ----------
func pathID(r *http.Request, key string) int {
	return intFromAny(r.PathValue(key), 0)
}

// safeToken 白名单校验：站点名/域名只允许字母、数字、点、横线、下划线，杜绝路径穿越与配置注入
func safeToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	// 纯点号（如 ".."）虽然字符合法，但拼进路径就是上级目录，单独拒绝
	if strings.Trim(s, ".") == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func intFromAny(v any, def int) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		// 空串才是"没传"。注意 "0" 是合法值，必须原样返回：
		// 把 0 当成"没传"会让"停用账号""把站点收回自己名下"这类操作静默失效。
		if t == "" {
			return def
		}
		n := 0
		for _, c := range t {
			if c < '0' || c > '9' {
				return def
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	return def
}

// ===== 原 api_json.go =====
// ---------- 响应 ----------
func okJSON(w http.ResponseWriter, data any, msg string) {
	writeJSON(w, map[string]any{"code": 0, "msg": msg, "data": emptyIfNil(data)})
}

// emptyIfNil 把"没有内容的列表"发成 []，而不是 null。
// Go 里 var x []T 序列化出来是 null，前端 .map() 当场抛错，
// 用户看到的就是"点了没反应、弹窗里一片空"。空列表要长得像列表。
func emptyIfNil(data any) any {
	if data == nil {
		return nil
	}
	v := reflect.ValueOf(data)
	if v.Kind() == reflect.Slice && v.IsNil() {
		return reflect.MakeSlice(v.Type(), 0, 0).Interface()
	}
	return data
}

func failJSON(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, map[string]any{"code": code, "msg": msg})
}

func writeJSON(w http.ResponseWriter, obj any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(obj)
}
