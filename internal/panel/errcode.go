package panel

// 对外 API 统一错误码。
//
// 分两层看：
//   - HTTP 状态码：给标准 HTTP 客户端、网关、监控用，语义跟全网一致（401/403/429…）。
//   - body 里的 code：给读 JSON 的调用方一个稳定的数字约定，不随文案改动而变。
//
// 老接口里大量 failJSON 用的 code=1 保留不动（几百处，全换风险大、收益为零），
// 它就是「通用业务错误」的历史别名，正式编号是 1000。真正要按码判断的地方
// （对外 API 的写接口、AI 部署、只读拦截这类）逐处换成下面的细分码。
//
// 加新码的规矩：
//  1. 码一旦发布就不能改含义，只能新增；
//  2. 新码要同时加进 errcodeTable 和《对外API说明.md》第四节的表格；
//  3. 别为了分类而分类——调用方能不能据此做不同的事，不能就归 1000。

import (
	"encoding/json"
	"net/http"
)

const (
	codeOK = 0 // 成功

	// codeNeedConfirm 是前端专用：同名文件已存在，等人在弹窗上再点一次确认覆盖。
	// 它会原样出现在响应里，老前端就是按 "code === 2" 认的，不能动。
	codeNeedConfirm = 2

	codeBizGeneral = 1000 // 通用业务错误（参数不对、状态不允许等）；code=1 是它的兼容别名

	codeUnauthorized = 1001 // 没带令牌，或令牌无效/过期/被吊销
	codeForbidden    = 1003 // 认证通过了，但权限不够（只读令牌要写、路径被封、跨站点）
	codeRateLimited  = 1004 // 触发限流
	codeNotFound     = 1005 // 资源不存在（没有细分时用这个）
	codeConflict     = 1006 // 冲突：重名、已被占用

	// ---- 细分业务码 11xx：调用方能据此决定"改参数 / 换名字 / 等一会儿 / 找人" ----
	codeBadParam         = 1101 // 参数不对：缺字段、格式错、值超出范围
	codeSiteNotFound     = 1102 // 指定的站点不存在（或这串令牌看不到它）
	codeDBNotFound       = 1103 // 指定的数据库不存在
	codeJobNotFound      = 1104 // 指定的计划任务 / 备份记录不存在
	codeCertNotFound     = 1105 // 指定的证书不存在
	codeAlreadyExists    = 1106 // 名字被占了（站点名、库名、用户名等）
	codePortInUse        = 1107 // 端口已被别的程序占着
	codePathDenied       = 1108 // 路径不允许访问（越界、系统目录）
	codeTooLarge         = 1109 // 文件或请求体太大
	codeStateConflict    = 1110 // 当前状态不允许：正忙、任务在跑、已在申请中
	codeDependencyFailed = 1111 // 依赖的活儿没干成：nginx、systemd、acme、数据库
	codeReadOnly         = 1112 // 面板设成了只给人看，写操作被拦
	codeBusy             = 1113 // 等全局数据锁超时：另一件活儿占着锁没放手

	codeInternal = 2000 // 服务器内部错误
)

// errcodeTable 是码表的唯一出处：测试拿它对文档，文档表格拿它对代码。
// Name 是给调用方看的英文短名，跟《对外API说明.md》里那张表一个样。
var errcodeTable = []struct {
	Code int
	Name string
}{
	{codeOK, "ok"},
	{codeNeedConfirm, "need_confirm"},
	{codeBizGeneral, "biz_error"},
	{codeUnauthorized, "unauthorized"},
	{codeForbidden, "forbidden"},
	{codeRateLimited, "rate_limited"},
	{codeNotFound, "not_found"},
	{codeConflict, "conflict"},
	{codeBadParam, "bad_param"},
	{codeSiteNotFound, "site_not_found"},
	{codeDBNotFound, "db_not_found"},
	{codeJobNotFound, "job_not_found"},
	{codeCertNotFound, "cert_not_found"},
	{codeAlreadyExists, "already_exists"},
	{codePortInUse, "port_in_use"},
	{codePathDenied, "path_denied"},
	{codeTooLarge, "too_large"},
	{codeStateConflict, "state_conflict"},
	{codeDependencyFailed, "dependency_failed"},
	{codeReadOnly, "read_only"},
	{codeBusy, "busy"},
	{codeInternal, "internal_error"},
}

// errJSON 同时写 HTTP 状态码和统一业务码。给鉴权、限流这类"HTTP 层就该拒"的场合用。
func errJSON(w http.ResponseWriter, httpStatus, bizCode int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": bizCode, "msg": msg, "data": nil})
}

// failCode 是 failJSON 的带码版本：HTTP 200、业务码细分，msg 照旧是给人看的中文。
//
// 为什么还回 200：老前端老脚本一律只看 body 里的 code，改 HTTP 状态会把它们
// 的判断全打乱；HTTP 层真要拒的（401/403/429）走 errJSON，早已各归各位。
func failCode(w http.ResponseWriter, bizCode int, msg string) {
	failJSON(w, msg, bizCode)
}
