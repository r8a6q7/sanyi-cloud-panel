package panel

import (
	"encoding/json"
	"net/http"
	"reflect"
)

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
