package panel

// 对外接口的机器可读描述（OpenAPI 3.0.3）。
//
// 为什么手写而不是从路由器反推：反推能推出"有这条路径"，推不出参数名、
// 哪个必填、返回长什么样、出错时 code 是哪几个——而后面这些才是接进来的人
// 真正要看的。手写会跟代码脱节，所以 openapi_test.go 把每条路径拿真实路由
// 核一遍，码表也对着 errcodeTable 核，写错了当场红。
//
// 版本号不写面板版本：这份描述是公开的，把版本号摆出去等于给扫漏洞的人
// 递名片。要查版本来 /api/update/check（要令牌）。

import (
	"encoding/json"
	"net/http"
)

func oaResp(desc string) map[string]any {
	return map[string]any{
		"description": desc,
		"content": map[string]any{
			"application/json": map[string]any{
				"schema": map[string]any{"$ref": "#/components/schemas/Envelope"},
			},
		},
	}
}

func oaErr(desc string) map[string]any {
	return map[string]any{"description": desc, "content": map[string]any{
		"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Envelope"}},
	}}
}

// oaOp 拼一个操作对象。codes 是这条接口在业务上可能返回的 11xx 码，
// 写进 x-error-codes，调用方不用去翻整张表。
func oaOp(summary, desc string, tags []string, params []any, body any, okDesc string, codes []int) map[string]any {
	op := map[string]any{
		"summary":     summary,
		"description": desc,
		"tags":        tags,
		"responses": map[string]any{
			"200": oaResp(okDesc),
			"401": oaErr("令牌无效或没带（code=1001）"),
			"403": oaErr("权限不够（code=1003）"),
			"429": oaErr("调太快（code=1004），响应头有 Retry-After"),
		},
	}
	if len(params) > 0 {
		op["parameters"] = params
	}
	if body != nil {
		op["requestBody"] = map[string]any{
			"required": true,
			"content": map[string]any{
				"application/json": map[string]any{"schema": body},
			},
		}
	}
	if len(codes) > 0 {
		op["x-error-codes"] = codes
	}
	return op
}

var oaPathID = map[string]any{
	"name": "id", "in": "path", "required": true,
	"description": "资源 id（数字）",
	"schema":      map[string]any{"type": "integer"},
}

var oaPaging = []any{
	map[string]any{
		"name": "page", "in": "query", "required": false,
		"description": "第几页（从 1 开始）。不带就不分页，直接给整个数组",
		"schema":      map[string]any{"type": "integer", "minimum": 1},
	},
	map[string]any{
		"name": "page_size", "in": "query", "required": false,
		"description": "每页多少条，默认 20，最大 200",
		"schema":      map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
	},
}

func openAPISpec() map[string]any {
	ref := func(s string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + s} }
	obj := func(props map[string]any, required ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			m["required"] = required
		}
		return m
	}
	str := map[string]any{"type": "string"}
	integer := map[string]any{"type": "integer"}
	boolean := map[string]any{"type": "boolean"}

	paths := map[string]any{
		"/sites": map[string]any{
			"get": oaOp("网站列表", "列出面板管的所有站。单站点令牌只看到自己那一个。",
				[]string{"站点"}, oaPaging, nil, "站点数组，或分页信封 {items,total,page,page_size,has_more}", nil),
			"post": oaOp("新建一个站", "需要在面板上登录；API 令牌不允许建站（白名单之外）。",
				[]string{"站点"}, nil,
				ref("SiteCreate"), "新站信息", []int{codeBadParam, codeAlreadyExists, codePortInUse}),
		},
		"/sites/{id}": map[string]any{
			"delete": oaOp("删站（进回收站）", "API 令牌不允许删除，必须人到面板点。",
				[]string{"站点"}, []any{oaPathID}, nil, "已删除", []int{codeSiteNotFound, codeForbidden}),
		},
		"/sites/{id}/health": map[string]any{
			"get": oaOp("站点体检", "真的从本机发一次请求，返回状态码、耗时、页面是不是空的、各项检查结论。",
				[]string{"站点"}, []any{oaPathID}, nil, "体检结果", []int{codeSiteNotFound}),
		},
		"/apps/{id}/deliver": map[string]any{
			"get": oaOp("应用交付清单", "能不能交给别人用。七项只读检查：机器重启自己回来、崩了自动拉起、出事能看日志、独立账号、内存上限、只绑 127.0.0.1、域名进得来（反代片段 + nginx 检查）。另附这一刻的体检摘要。",
				[]string{"应用"}, []any{oaPathID}, nil, "交付清单 {verdict,summary,items,health}", nil),
		},
		"/databases": map[string]any{
			"get": oaOp("数据库列表", "", []string{"数据库"}, oaPaging, nil, "数据库数组或分页信封", nil),
		},
		"/databases/{id}/tables": map[string]any{
			"get": oaOp("库里有哪些表", "列出这个库里真实存在的表（视图不算）。外部库在本机没有文件，直接拒。",
				[]string{"数据库"}, []any{oaPathID}, nil, "表清单 {db,tables}", []int{codeDBNotFound}),
		},
		"/databases/{id}/export": map[string]any{
			"post": oaOp("挑表导出一份 SQL", "tables 不传或空 = 整库；dir 不传 = 落到面板备份目录并记一条备份，dir 传了就落到那个目录、不进台账。导出来的 .sql 面板不提供一键恢复。",
				[]string{"数据库"}, []any{oaPathID},
				obj(map[string]any{
					"tables": map[string]any{"type": "array", "items": str, "description": "要导的表名，不传或空 = 整库"},
					"dir":    map[string]any{"type": "string", "description": "落到哪个目录；不传就进面板备份目录"},
					"name":   map[string]any{"type": "string", "description": "文件名，不带 .sql 会自动补"},
				}),
				"导出结果 {file,path,size,size_str,what}；进了备份台账时另带 id 和 download", []int{codeDBNotFound, codeBadParam, codePathDenied}),
		},
		"/backups": map[string]any{
			"get": oaOp("备份列表", "", []string{"备份"}, oaPaging, nil, "备份记录数组或分页信封", nil),
			"post": oaOp("建一份备份", "异步：立刻返回，真正的打包在后台跑，用 /backups/status 看进度。单站点令牌只能备份绑定的那个站。",
				[]string{"备份"}, nil,
				obj(map[string]any{
					"sites": map[string]any{"type": "array", "items": str, "description": "要备份的站点名；不传就全量"},
					"path":  map[string]any{"type": "string", "description": "只备份某个目录（站点目录内的相对路径）"},
				}),
				"已下单，返回 {job:true}", []int{codeBadParam, codeStateConflict, codePathDenied}),
		},
		"/backups/status": map[string]any{
			"get": oaOp("备份进度", "stage / percent / last_msg / finished_at 这些字段。",
				[]string{"备份"}, nil, nil, "当前任务状态", nil),
		},
		"/backups/encryption": map[string]any{
			"get": oaOp("备份加密状态", "enabled / has_key / fingerprint / short / encrypted_packages / plain_packages / key_file。",
				[]string{"备份"}, nil, nil, "加密状态", nil),
		},
		"/backups/encryption/code": map[string]any{
			"post": oaOp("取迁移码", "把钥匙编成迁移码（就是钥匙本体）。必须带当前登录密码。",
				[]string{"备份"}, []any{
					map[string]any{"name": "password", "in": "body", "required": true, "schema": str, "description": "当前登录密码"},
				}, nil, "code / fingerprint / short", []int{codeBadParam}),
		},
		"/backups/encryption/import": map[string]any{
			"post": oaOp("导入迁移码", "换机器、重装时把老钥匙导进来，否则加密的备份包打不开。本机已有不同钥匙时必须带 confirm=1。",
				[]string{"备份"}, []any{
					map[string]any{"name": "code", "in": "body", "required": true, "schema": str, "description": "迁移码，形如 SYBK1-XXXX-XXXX-…"},
					map[string]any{"name": "password", "in": "body", "required": true, "schema": str, "description": "当前登录密码"},
					map[string]any{"name": "confirm", "in": "body", "schema": str, "description": "本机已有另一把钥匙时传 1，表示知道旧包会打不开"},
				}, nil, "fingerprint / short", []int{codeBadParam}),
		},
		"/backups/encryption/check": map[string]any{
			"get": oaOp("备份加密体检", "出人话结论：钥匙在不在、权限对不对、盘上哪些包现在打不开、有没有明文老包、开关有没有被关。只读，不吐钥匙。",
				[]string{"备份"}, nil, nil, "ok", []int{codeForbidden}),
		},
		"/backups/encryption/toggle": map[string]any{
			"post": oaOp("备份加密开关", "只管以后做的包；已有的加密包不受影响，照样能恢复。",
				[]string{"备份"}, []any{
					map[string]any{"name": "enabled", "in": "body", "required": true, "schema": str, "description": "1 开 / 0 关"},
					map[string]any{"name": "password", "in": "body", "required": true, "schema": str, "description": "当前登录密码"},
				}, nil, "ok", []int{codeBadParam}),
		},
		"/backups/{id}/check": map[string]any{
			"post": oaOp("试恢复（备份体检）", "只读地把包顺着读一遍，不解压、不落盘、不动任何文件：告诉你这份包恢复出来是什么样（多少文件、多大、带哪些站点和库、恢复会发生什么）。空包、断包、越界路径、占不下，都直接判 bad。",
				[]string{"备份"}, nil, nil, "verdict / kind / files / bytes_text / sites / databases / notes", []int{codeJobNotFound, codeBadParam, codeStateConflict}),
		},
		"/backups/export": map[string]any{
			"get": oaOp("勾几份备份打包下载", "把勾的几份打成一个 zip 直接下载，一次最多 50 份。文件已经不在本机的，会在包里留一张「缺失的备份.txt」。",
				[]string{"备份"}, []any{
					map[string]any{"name": "ids", "in": "query", "required": true,
						"schema": str, "description": "备份编号，逗号分隔，如 3,5,7"},
				}, nil, "zip 文件流", []int{codeBadParam}),
		},
		"/ssl": map[string]any{
			"get": oaOp("证书列表", "含到期时间、覆盖哪几个名字。", []string{"证书"}, oaPaging, nil, "证书数组或分页信封", nil),
		},
		"/ssl/apply": map[string]any{
			"post": oaOp("申请一张免费证书", "异步：立刻返回，签发在后台跑，用 /ssl/status 看进度。域名默认连 www 一起签（with_www=false 可关）。",
				[]string{"证书"}, nil,
				obj(map[string]any{
					"domain":   map[string]any{"type": "string", "description": "域名本身，别带 http:// 和斜杠"},
					"site_id":  map[string]any{"type": "integer", "description": "从某个站取域名；和 domain 二选一"},
					"email":    map[string]any{"type": "string", "description": "可选的邮箱（给 acme 通知用）"},
					"with_www": map[string]any{"type": "boolean", "description": "要不要连 www 一起签，默认 true"},
				}),
				"已下单，返回 {job:true,domain,names}", []int{codeBadParam, codeSiteNotFound, codeStateConflict}),
		},
		"/ssl/{id}/renew": map[string]any{
			"post": oaOp("续期一张证书", "force=1 时不到期也强制续。",
				[]string{"证书"}, []any{oaPathID,
					map[string]any{"name": "force", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"1"}}}},
				nil, "已下单", []int{codeCertNotFound, codeStateConflict}),
		},
		"/ssl/{id}/sync-names": map[string]any{
			"post": oaOp("按证书文件里实际覆盖的名字改台账",
				"老记录的台账写的是申请名单（可能带 www），证书文件里其实没有。这条读证书文件、把台账改成文件里那套名字。读不出证书文件会拒。",
				[]string{"证书"}, []any{oaPathID},
				nil, "回 {domains: [...], note: \"一句话说明\"}", []int{codeCertNotFound, codeBadParam}),
		},
		"/ssl/status": map[string]any{
			"get": oaOp("证书任务进度", "申请到哪一步了、成没成、失败原因。",
				[]string{"证书"}, nil, nil, "任务状态", nil),
		},
		"/cron": map[string]any{
			"get": oaOp("计划任务列表", "", []string{"计划任务"}, oaPaging, nil, "任务数组或分页信封", nil),
			"post": oaOp("新建计划任务", "写进系统 crontab，写不进去就不落记录。", []string{"计划任务"}, nil,
				obj(map[string]any{
					"name":    str,
					"timing":  map[string]any{"type": "string", "description": "5 段 cron，如 0 3 * * *"},
					"command": str,
					"remark":  str,
				}, "name", "timing", "command"),
				"已创建，返回 {id}", []int{codeBadParam, codeDependencyFailed}),
		},
		"/system/overview": map[string]any{
			"get": oaOp("系统概况", "CPU、内存、磁盘、负载、运行时长、面板版本。", []string{"系统"}, nil, nil, "概况对象", nil),
		},
		"/system/monitor": map[string]any{
			"get": oaOp("实时负载", "采样一次 CPU / 内存 / 网络速率。", []string{"系统"}, nil, nil, "负载对象", nil),
		},
		"/system/processes": map[string]any{
			"get": oaOp("进程列表", "内存占用前若干名。", []string{"系统"}, nil, nil, "进程数组", nil),
		},
		"/diagnose": map[string]any{
			"post": oaOp("生成诊断包", "把报告、面板日志、nginx 配置打成一个 tar.gz。同步执行，几秒。",
				[]string{"诊断"}, nil, nil, "诊断包信息 {filename,size}", []int{codeInternal}),
		},
		"/guard/status": map[string]any{
			"get": oaOp("外来资产与保护档位", "这台机器上还有哪些站和库不归面板管，以及当前系统保护档位、是否整机只读。",
				[]string{"系统"}, nil, nil, "状态对象", nil),
		},
		"/help": map[string]any{
			"get": oaOp("面板自带的使用说明书", "不带参数返回章节目录；topic 给小节编号（如 5.3）返回那一节原文；q 按关键词搜。不确定某个按钮干什么时先查这里。",
				[]string{"说明"}, []any{
					map[string]any{"name": "topic", "in": "query", "schema": str, "description": "小节编号，如 5.3、8.2"},
					map[string]any{"name": "q", "in": "query", "schema": str, "description": "关键词，如「备份」「证书」"},
				}, nil, "目录 / 单节原文 / 搜索结果", []int{codeNotFound}),
		},
		"/docker": map[string]any{
			"get": oaOp("容器与镜像", "Docker 没装或没起来时返回 installed=false 和原因，不是报错。",
				[]string{"Docker"}, nil, nil, "容器/镜像数组", nil),
		},
		"/firewall": map[string]any{
			"get": oaOp("防火墙规则", "面板记账的规则清单。", []string{"防火墙"}, nil, nil, "规则数组", nil),
		},
		"/settings/logs": map[string]any{
			"get": oaOp("登录与操作日志", "谁在什么时候干了什么。固定返回最近 50 条，最新的在前。", []string{"日志"}, nil, nil, "日志数组", nil),
		},
		"/sites/{id}/ai/rules": map[string]any{
			"get": oaOp("AI 发布规则", "给 AI 工具看的约束：包多大、只许动哪些目录、要不要人确认。",
				[]string{"AI 发布"}, []any{oaPathID}, nil, "规则对象", []int{codeSiteNotFound}),
		},
		"/sites/{id}/ai/checks": map[string]any{
			"post": oaOp("AI 发布预检", "传包之前先问一句：这个包能不能用。",
				[]string{"AI 发布"}, []any{oaPathID}, nil, "预检结论", []int{codeSiteNotFound, codeTooLarge}),
		},
		"/sites/{id}/ai/deployments": map[string]any{
			"get": oaOp("发布记录列表", "只给自己站的那几条。", []string{"AI 发布"}, []any{oaPathID, oaPaging}, nil, "记录数组", []int{codeSiteNotFound}),
			"post": oaOp("提交一次发布", "multipart 传 zip（字段名 file）。提交后要有人在面板点确认，站点开了自动发布才不用点。",
				[]string{"AI 发布"}, []any{oaPathID}, nil, "发布记录", []int{codeSiteNotFound, codeTooLarge, codeStateConflict, codeBadParam}),
		},
		"/sites/{id}/ai/deployments/{deployment_id}": map[string]any{
			"get": oaOp("发布详情与状态", "phase / 进度 / 失败原因都在这里。", []string{"AI 发布"},
				[]any{oaPathID, map[string]any{"name": "deployment_id", "in": "path", "required": true, "schema": integer}},
				nil, "发布记录", []int{codeSiteNotFound, codeNotFound}),
		},
		"/openapi.json": map[string]any{
			"get": map[string]any{
				"summary":     "这份描述本身",
				"description": "不用令牌就能拉，方便工具自动发现接口。",
				"tags":        []string{"系统"},
				"responses":   map[string]any{"200": map[string]any{"description": "OpenAPI 3.0.3 文档"}},
			},
		},
	}

	return map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "三亿控云 面板 API",
			"version":     "1.0.0",
			"description": "服务器面板的对外接口。带 /api/v1 前缀，老路径 /api 一样能用，两者是同一套逻辑。\n\n鉴权：请求头 X-API-Token: sanyi_xxx，或者 Authorization: Bearer sanyi_xxx。令牌在面板「设置 → 对外 API」生成，只有生成那一次能看到明文。\n\n返回一律是 {code, msg, data}：先看 code，0 是成功；业务错误一律 HTTP 200，靠 code 区分原因；鉴权/限流错误才是真的 401/403/429。完整码表在 components.schemas 之外的 x-error-codes。\n\n能力边界：能查绝大多数东西，能建备份、申请/续期证书、出诊断包；删站删库、改防火墙、改账号这些必须人到面板点。",
		},
		"servers": []any{
			map[string]any{"url": "/api/v1", "description": "本机面板（老脚本用 /api 也一样）"},
		},
		"tags": []any{
			map[string]any{"name": "站点"}, map[string]any{"name": "数据库"}, map[string]any{"name": "备份"},
			map[string]any{"name": "证书"}, map[string]any{"name": "计划任务"}, map[string]any{"name": "系统"},
			map[string]any{"name": "诊断"}, map[string]any{"name": "日志"}, map[string]any{"name": "防火墙"},
			map[string]any{"name": "Docker"}, map[string]any{"name": "AI 发布"},
		},
		"security": []any{
			map[string]any{"apiToken": []any{}},
			map[string]any{"bearer": []any{}},
		},
		"paths": paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"apiToken": map[string]any{"type": "apiKey", "in": "header", "name": "X-API-Token"},
				"bearer":   map[string]any{"type": "http", "scheme": "bearer"},
			},
			"schemas": map[string]any{
				"Envelope": obj(map[string]any{
					"code": map[string]any{"type": "integer", "description": "0 成功；其余见 x-error-codes"},
					"msg":  map[string]any{"type": "string", "description": "给人看的中文原因"},
					"data": map[string]any{"description": "各接口自己的内容；失败时为 null"},
				}, "code"),
				"Site": obj(map[string]any{
					"id": integer, "name": str, "domain": str, "root_path": str,
					"port": integer, "php_enabled": integer, "php_version": str,
					"status": integer, "remark": str, "expires_at": str,
					"created_at": str, "access_url": str,
					"cert_state": map[string]any{"type": "string", "enum": []string{"ok", "expiring", "expired", "none"}},
					"cert_text":  str,
				}),
				"SiteCreate": obj(map[string]any{
					"name":        map[string]any{"type": "string", "description": "站点名（目录名），字母数字下划线"},
					"domain":      map[string]any{"type": "string", "description": "可空；填了要真的解析到本机"},
					"port":        map[string]any{"type": "integer", "description": "不填默认 80"},
					"php_enabled": boolean,
					"php_version": str,
					"remark":      str,
				}, "name"),
			},
		},
		"x-error-codes": func() []any {
			out := make([]any, 0, len(errcodeTable))
			for _, e := range errcodeTable {
				out = append(out, map[string]any{"code": e.Code, "name": e.Name})
			}
			return out
		}(),
	}
}

// handleOpenAPI 输出这份描述。公开可读：工具要先能拉到描述才谈得上接。
func handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(openAPISpec())
}
