package main

// 对外 API 统一错误码。
//
// 分两层看：
//   - HTTP 状态码：给标准 HTTP 客户端、网关、监控用，语义跟全网一致（401/403/429…）。
//   - body 里的 code：给读 JSON 的调用方一个稳定的数字约定，不随文案改动而变。
//
// 老接口里大量 failJSON 用的 code=1 保留不动（263 处，全换风险大、收益为零），
// 它就是「通用业务错误」的历史别名，正式编号是 1000。

import (
	"encoding/json"
	"net/http"
)

const (
	codeOK           = 0    // 成功
	codeBizGeneral   = 1000 // 通用业务错误（参数不对、状态不允许等）；code=1 是它的兼容别名
	codeUnauthorized = 1001 // 没带令牌，或令牌无效/过期/被吊销
	codeForbidden    = 1003 // 认证通过了，但权限不够（只读令牌要写、路径被封、跨站点）
	codeRateLimited  = 1004 // 触发限流
	codeNotFound     = 1005 // 资源不存在
	codeConflict     = 1006 // 冲突：重名、已被占用
	codeInternal     = 2000 // 服务器内部错误
)

// errJSON 同时写 HTTP 状态码和统一业务码。
func errJSON(w http.ResponseWriter, httpStatus, bizCode int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": bizCode, "msg": msg, "data": nil})
}
