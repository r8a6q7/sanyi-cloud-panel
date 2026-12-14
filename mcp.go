package main

// MCP（Model Context Protocol）接入：把面板的能力以 JSON-RPC 2.0 暴露在 /mcp，
// 让 Claude Desktop、Cursor 这类支持 MCP 的 AI 工具，配一个 URL + Bearer 令牌就能直接挂，
// 不用自己去拼各个 REST 接口。
//
// 传输用 Streamable HTTP（单端点 POST）。认证跟对外 API 完全一样，同一套 API 令牌：
//   - 只读令牌只能调读工具；写工具（建备份、申请证书）要求 write 级。
//   - 单站点级令牌在工具里照样只看得到、操作得了绑定的那一个站。
//
// 安全边界跟 REST 一致：MCP 不给删站、删库、改防火墙这类高危操作开口子。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"strings"
	"sync/atomic"
)

// ---------- JSON-RPC 2.0 报文 ----------

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // 可能是数字、字符串或 null，原样回
	Method  string          `json:"method"`
	Params  map[string]any  `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcResult(id json.RawMessage, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func rpcErr(id json.RawMessage, code int, msg string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{Code: code, Message: msg}}
}

// JSON-RPC 标准错误码
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
	rpcInternalError  = -32603
)

// ---------- MCP 认证 ----------

// mcpAuth 只认 API 令牌（人登录的 session 也放行，方便面板内调试）。
// 单独写一套，是因为 /mcp 是 POST 且不在 REST 写白名单里，不能直接套 apiAuth。
func mcpAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := readSession(r)
		var tok *APIToken
		if sess == nil {
			plain := tokenFromRequest(r)
			if plain == "" {
				errJSON(w, http.StatusUnauthorized, codeUnauthorized,
					"MCP 端点要带 API 令牌，请求头写 Authorization: Bearer 你的令牌")
				return
			}
			tok = findTokenBySecret(plain)
			if tok == nil || tok.Status != 1 || apiTokenExpired(tok) {
				errJSON(w, http.StatusUnauthorized, codeUnauthorized, "API 令牌无效、已过期或已被吊销")
				return
			}
			if !apiRateAllow(tok.ID) {
				w.Header().Set("Retry-After", "60")
				errJSON(w, http.StatusTooManyRequests, codeRateLimited, "调得太快了，每分钟最多 120 次，等一分钟再来")
				return
			}
			db.mu.Lock()
			for i := range db.Tokens {
				if db.Tokens[i].ID == tok.ID {
					db.Tokens[i].Calls++
					db.Tokens[i].LastUsedAt = now()
					tok = &db.Tokens[i]
					break
				}
			}
			db.mu.Unlock()
			sess = &Session{Username: "api:" + tok.Name, Role: RoleAdmin}
		}
		r = withSession(r, sess)
		if tok != nil {
			r = withAPIToken(r, tok)
		}
		next(w, r)
	}
}

// ---------- 入口 ----------

func handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		errJSON(w, http.StatusMethodNotAllowed, codeForbidden, "MCP 端点只接受 POST")
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, rpcErr(nil, rpcParseError, "报文不是合法 JSON"))
		return
	}
	if req.JSONRPC != "2.0" {
		writeJSON(w, rpcErr(req.ID, rpcInvalidRequest, "jsonrpc 必须是 \"2.0\""))
		return
	}

	switch req.Method {
	case "initialize":
		writeJSON(w, rpcResult(req.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "sanyi-cloud-panel", "version": PanelVersion},
		}))
	case "ping", "notifications/initialized":
		writeJSON(w, rpcResult(req.ID, map[string]any{}))
	case "tools/list":
		tools := make([]map[string]any, 0, len(mcpTools))
		for _, t := range mcpTools {
			tools = append(tools, map[string]any{
				"name": t.name, "description": t.description, "inputSchema": t.inputSchema,
			})
		}
		writeJSON(w, rpcResult(req.ID, map[string]any{"tools": tools}))
	case "tools/call":
		handleMCPCall(w, r, req)
	default:
		writeJSON(w, rpcErr(req.ID, rpcMethodNotFound, "不认识的方法："+req.Method))
	}
}

func handleMCPCall(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	name, _ := req.Params["name"].(string)
	if name == "" {
		writeJSON(w, rpcErr(req.ID, rpcInvalidParams, "params 里要带工具 name"))
		return
	}
	var tool *mcpTool
	for i := range mcpTools {
		if mcpTools[i].name == name {
			tool = &mcpTools[i]
		}
	}
	if tool == nil {
		writeJSON(w, rpcErr(req.ID, rpcMethodNotFound, "没有这个工具："+name))
		return
	}
	// 写工具要求 write 级令牌
	if tool.write {
		if tok := currentAPIToken(r); tok != nil && tok.Level != apiLevelWrite {
			mcpToolError(w, req.ID, "这串令牌是只读的，不能执行 "+name+"，换 write 级令牌")
			return
		}
	}
	args, _ := req.Params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}
	result, err := tool.run(r, args)
	if err != nil {
		mcpToolError(w, req.ID, err.Error())
		return
	}
	// MCP 约定工具结果放在 content 里，文本段塞 JSON 字符串
	text, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		writeJSON(w, rpcErr(req.ID, rpcInternalError, "结果编码失败"))
		return
	}
	writeJSON(w, rpcResult(req.ID, map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(text)}},
		"isError":           false,
		"structuredContent": result,
	}))
}

// mcpToolError 工具执行失败按 MCP 约定回 isError=true 的 content（属于业务结果，不是协议错误）
func mcpToolError(w http.ResponseWriter, id json.RawMessage, msg string) {
	writeJSON(w, rpcResult(id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	}))
}

// ---------- 工具定义 ----------

type mcpTool struct {
	name        string
	description string
	write       bool
	inputSchema map[string]any
	run         func(r *http.Request, args map[string]any) (any, error)
}

// 简单的入参 schema 构造，省得每个工具手写一大段
func objSchema(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required}
}

var mcpTools = []mcpTool{
	{
		name:        "list_sites",
		description: "列出当前令牌能看到的所有网站。单站点令牌只会返回它绑定的那一个。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			sites := visibleSites(r)
			out := make([]Site, len(sites))
			copy(out, sites)
			for i := range out {
				out[i].WPAdmin, out[i].WPPass = "", "" // 台账里的 WordPress 密码不能从这儿漏
			}
			return out, nil
		},
	},
	{
		name:        "get_site",
		description: "按网站名字查一个网站的详细信息。",
		inputSchema: objSchema(map[string]any{
			"name": map[string]any{"type": "string", "description": "网站名字（站点名，不是域名）"},
		}, "name"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			name := strings.TrimSpace(strVal(args, "name"))
			for _, s := range visibleSites(r) {
				if s.Name == name {
					return s, nil
				}
			}
			return nil, fmt.Errorf("找不到站点 %s，或者这串令牌无权访问它", name)
		},
	},
	{
		name:        "list_databases",
		description: "列出数据库。单站点令牌不返回全局数据库清单（看不到别的站的库）。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
				return []Database{}, nil
			}
			return db.Dbs, nil
		},
	},
	{
		name:        "list_cron",
		description: "列出计划任务。单站点令牌不返回全局计划任务。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
				return []CronJob{}, nil
			}
			return db.Crons, nil
		},
	},
	{
		name:        "list_ssl",
		description: "列出当前令牌能看到的 SSL 证书。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			return visibleCerts(r), nil
		},
	},
	{
		name:        "create_backup",
		description: "给指定网站建一个备份，后台跑、立刻返回。用 get_backup_status 查进度。",
		write:       true,
		inputSchema: objSchema(map[string]any{
			"site": map[string]any{"type": "string", "description": "要备份的网站名字；单站点令牌可以不填，默认备绑定的站"},
		}),
		run: func(r *http.Request, args map[string]any) (any, error) {
			siteName := strings.TrimSpace(strVal(args, "site"))
			// 单站点令牌的边界：只能备自己的站，没指定就默认它
			if bound, scoped := boundSiteName(r); scoped {
				if bound == "" {
					return nil, errors.New("绑定的站点已经不在了，这串令牌没法用")
				}
				if siteName != "" && siteName != bound {
					return nil, fmt.Errorf("这串令牌只能备份 %s，不能备份别的站", bound)
				}
				siteName = bound
			}
			if siteName == "" {
				return nil, errors.New("要填 site（网站名字），指定备份哪个站")
			}
			exists := false
			for _, s := range db.Sites {
				if s.Name == siteName {
					exists = true
				}
			}
			if !exists {
				return nil, fmt.Errorf("网站 %s 不存在", siteName)
			}
			if atomic.LoadInt32(&heavyGate) == 1 {
				return nil, errors.New("现在有别的大活在跑（备份、恢复或导入），等它干完再来")
			}
			if !backupJob.begin() {
				return nil, errors.New("上一个备份还在跑，等它完事再来")
			}
			if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
				backupJob.failWith("备份目录建不起来：" + err.Error())
				return nil, err
			}
			plan := map[string]any{"sites": []any{siteName}}
			go runBackupJob(plan, "", sessionOf(r).Username)
			return map[string]any{
				"job": true, "site": siteName,
				"message": "备份已在后台跑，用 get_backup_status 查进度",
			}, nil
		},
	},
	{
		name:        "get_backup_status",
		description: "查后台备份任务的进度和结果（是否在跑、当前阶段、失败原因、备份 id）。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			return backupJob.snapshot(), nil
		},
	},
	{
		name:        "apply_cert",
		description: "给域名申请 SSL 证书，后台跑、立刻返回。用 get_ssl_status 查进度。",
		write:       true,
		inputSchema: objSchema(map[string]any{
			"domain": map[string]any{"type": "string", "description": "要申请证书的域名"},
			"email":  map[string]any{"type": "string", "description": "可选，注册邮箱"},
		}, "domain"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			domain := strings.TrimSpace(strVal(args, "domain"))
			if domain == "" {
				return nil, errors.New("要填 domain（域名）")
			}
			if !validDomain(domain) {
				return nil, fmt.Errorf("域名不合法：%s", domain)
			}
			if bound, scoped := siteTokenBoundDomain(r); scoped {
				if bound == "" {
					return nil, errors.New("绑定的站点已经不在了，这串令牌没法用")
				}
				if !strings.EqualFold(bound, domain) {
					return nil, fmt.Errorf("这串令牌只能给它绑定的站点（%s）申请证书", bound)
				}
			}
			email := strings.TrimSpace(strVal(args, "email"))
			if email != "" {
				if _, err := mail.ParseAddress(email); err != nil {
					return nil, fmt.Errorf("邮箱格式不对：%s", email)
				}
			}
			if !sslJob.begin(domain) {
				return nil, fmt.Errorf("已经有证书在申请/续期（%s），等它完事再来", domain)
			}
			go runSSLApply(domain, email, sessionOf(r).Username)
			return map[string]any{
				"job": true, "domain": domain,
				"message": "证书申请已在后台跑，用 get_ssl_status 查进度",
			}, nil
		},
	},
	{
		name:        "get_ssl_status",
		description: "查后台证书申请/续期任务的进度和结果。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			return sslJob.snapshot(), nil
		},
	},
}
