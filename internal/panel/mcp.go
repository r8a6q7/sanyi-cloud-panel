package panel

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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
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
			found := findTokenBySecret(plain)
			if found == nil || found.Status != 1 || apiTokenExpired(found) {
				recordAPICall(r, 0, http.StatusUnauthorized, 0, "MCP：令牌无效或已吊销")
				errJSON(w, http.StatusUnauthorized, codeUnauthorized, "API 令牌无效、已过期或已被吊销")
				return
			}
			tok = found
			tokID := tok.ID
			// 跟 /api 那边一个规矩：令牌有效就记一笔，拒绝原因写 note
			sw := &respSnap{ResponseWriter: w}
			w = sw
			t0 := time.Now()
			note := "MCP"
			defer func() {
				recordAPICall(r, tokID, auditStatus(sw.status), time.Since(t0), note)
			}()
			if !apiRateAllow(tok.ID) {
				note = "MCP：超频"
				w.Header().Set("Retry-After", "60")
				errJSON(w, http.StatusTooManyRequests, codeRateLimited, "调得太快了，每分钟最多 120 次，等一分钟再来")
				return
			}
			day := time.Now().Format("2006-01-02")
			db.mu.Lock()
			for i := range db.Tokens {
				if db.Tokens[i].ID == tok.ID {
					db.Tokens[i].Calls++
					db.Tokens[i].LastUsedAt = now()
					bumpTokenDaily(&db.Tokens[i], day)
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
	// 写工具要求 write 级令牌；发网页的工具，write 和 deploy 级都认
	// （deploy 级就是专门发给 AI 用的，只够着这一个站的发布）
	//
	// 整机只读先挡一道：这是机器层面的锁，令牌级别再高也不该穿过去。
	// /mcp 走的是 POST，在 storeGuard 里按方法拦会把"查一下"也拦掉，
	// 所以这条口子放行到这里，按工具是读是写分开判。
	if (tool.write || tool.deployTool) && readonlyOn() {
		mcpToolError(w, req.ID, "这台面板现在设成「只给人看」："+name+" 是改东西的工具，被挡住了。要改先到设置页把整机只读关掉")
		return
	}
	if tool.write || tool.deployTool {
		if tok := currentAPIToken(r); tok != nil {
			allowed := tok.Level == apiLevelWrite ||
				(tool.deployTool && tok.Level == apiLevelDeploy)
			if !allowed {
				mcpToolError(w, req.ID, "这串令牌权限不够，不能执行 "+name+"，换 write 级或发网页用的令牌")
				return
			}
		}
	}
	args, _ := req.Params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}
	// storeGuard 对 /mcp 豁免了全局锁（见 server.go），这里按工具补上：
	// 自己管锁的工具不套，其余照 REST 的老规矩——要改的拿写锁，只看拿读锁。
	if !tool.ownLock {
		if tool.write {
			storeMu.Lock()
			defer storeMu.Unlock()
		} else {
			storeMu.RLock()
			defer storeMu.RUnlock()
		}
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
	// ownLock 工具自己拿台账锁，外层别套。AI 发布那几个是这种：
	// 它们复用 /api/sites/{id}/ai/... 的实现，里面本来就 RLock/Lock，
	// 外面再来一把写锁就是同一把锁重入，请求卡死、整个面板跟着冻。
	// 这条路不允许“外面帮它锁”：宁可多一个字段，也别再让面板卡一次。
	ownLock     bool
	deployTool  bool // 给 AI 发网页用的工具：write 或 deploy 级令牌都行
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
			if name == "" {
				return nil, errors.New("要填 name（网站名字），不是域名")
			}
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
			// 库密码不能跟着清单一起交给外部 AI
			return redactDatabases(db.Dbs), nil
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
		name:        "backup_encryption_health",
		description: "备份加密体检：这台机器有没有钥匙、盘上的包哪些打得开、哪些是别的钥匙做的、有没有明文老包、开关是不是关着。只读。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
				return nil, errors.New("单站点令牌看不了整机备份的体检")
			}
			return backupEncryptionHealth(), nil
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
			// 中文域名先转 ASCII，跟面板里走同一套口径
			if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
				domain = ascii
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
			// 默认连 www 一起申请：一张证书管两个名字。用单站点令牌的，
			// 只能给它绑定的那个域名申请，不借着 www 往外扩。
			withWWW := boolFromAny(args["with_www"], true)
			names := certNames(domain, withWWW)
			if bound, scoped := siteTokenBoundDomain(r); scoped && bound != "" {
				names = []string{domain}
			}
			go runSSLApply(domain, names, email, sessionOf(r).Username)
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

	// ---------- 让 AI 直接把网页发上来 ----------
	// 跟网页上的「AI 发布」是同一套规矩、同一份记录：AI 传包只能传，查完了等人点确认。
	{
		name:        "ai_site_rules",
		ownLock:     true,
		description: "查一个站收什么样的网页包：多大、几个文件、哪些东西不收、现在是开着还是关着。写网页之前先调这个，省得白做。",
		inputSchema: objSchema(map[string]any{
			"site": map[string]any{"type": "string", "description": "网站名字；只挂一个站的令牌可以不填"},
		}),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			if issue := aiRequireTokenSite(r, site.ID); issue != nil {
				return nil, errors.New(issue.Msg)
			}
			storeMu.RLock()
			s, code, msg := aiDeploySite(site.ID)
			set := aiSettingFor(site.ID)
			storeMu.RUnlock()
			if code != "" {
				return nil, fmt.Errorf("%s（这个站现在不收网页包，只能收发程序那种）", msg)
			}
			return aiRulesPayload(s, set), nil
		},
	},
	{
		name:        "ai_check_package",
		ownLock:     true,
		deployTool:  true,
		description: "把一个 zip 包（Base64）传上来先检查，不发布。告诉你哪儿不对、跟线上差哪些文件。查完 15 分钟内能拿去发布。",
		write:       true,
		inputSchema: objSchema(map[string]any{
			"site":           map[string]any{"type": "string", "description": "网站名字；只挂一个站的令牌可以不填"},
			"package_base64": map[string]any{"type": "string", "description": "zip 包的 Base64，别带 data:...;base64, 那段前缀"},
		}, "package_base64"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			if issue := aiRequireTokenSite(r, site.ID); issue != nil {
				return nil, errors.New(issue.Msg)
			}
			storeMu.RLock()
			s, code, msg := aiDeploySite(site.ID)
			set := aiSettingFor(site.ID)
			storeMu.RUnlock()
			if code != "" {
				return nil, fmt.Errorf("%s（这个站现在不收网页包）", msg)
			}
			if !set.Enabled {
				return nil, errors.New("这个站没开 AI 发布，让管理员在面板里把它打开")
			}
			if issue := aiBeginCheckTemp(site.ID); issue != nil {
				return nil, fmt.Errorf("%s；%s", issue.Msg, issue.Action)
			}
			rec, err := mcpCheckPackage(r, s, set, strVal(args, "package_base64"))
			if err != nil {
				return nil, err
			}
			return aiCheckView(rec, set), nil
		},
	},
	{
		name:        "ai_publish",
		ownLock:     true,
		deployTool:  true,
		description: "把做好的网页发到这个站。给 zip 的 Base64 和这次用的 request_id，会先自动检查再提交；提交完等人在面板里点确认才真上线（除非管理员开了自动发）。刚查过的也可以只给 check_id，不必再传一遍包。",
		write:       true,
		inputSchema: objSchema(map[string]any{
			"site":           map[string]any{"type": "string", "description": "网站名字；只挂一个站的令牌可以不填"},
			"request_id":     map[string]any{"type": "string", "description": "这次发布的编号，自己起个不重复的；超时重试就沿用同一个，面板靠它防重复"},
			"package_base64": map[string]any{"type": "string", "description": "zip 包的 Base64；如果填了 check_id 就不用给"},
			"check_id":       map[string]any{"type": "string", "description": "可选：刚 ai_check_package 拿到的编号"},
		}, "request_id"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			if issue := aiRequireTokenSite(r, site.ID); issue != nil {
				return nil, errors.New(issue.Msg)
			}
			storeMu.RLock()
			s, code, msg := aiDeploySite(site.ID)
			set := aiSettingFor(site.ID)
			storeMu.RUnlock()
			if code != "" {
				return nil, fmt.Errorf("%s（这个站现在不收网页包）", msg)
			}

			out := map[string]any{"site": s.Name}
			checkID := strings.TrimSpace(strVal(args, "check_id"))
			if checkID == "" {
				if strings.TrimSpace(strVal(args, "package_base64")) == "" {
					return nil, errors.New("要么给 package_base64，要么给 check_id，两个都给也行")
				}
				if !set.Enabled {
					return nil, errors.New("这个站没开 AI 发布，让管理员在面板里把它打开")
				}
				if issue := aiBeginCheckTemp(site.ID); issue != nil {
					return nil, fmt.Errorf("%s；%s", issue.Msg, issue.Action)
				}
				rec, err := mcpCheckPackage(r, s, set, strVal(args, "package_base64"))
				if err != nil {
					return nil, err
				}
				out["check"] = aiCheckView(rec, set)
				if !rec.Passed {
					// 检查没过不算工具出错：报告原样给出去，AI 照着改
					out["published"] = false
					out["next"] = "包没通过检查，按上面 violations 改完重新打包再来"
					return out, nil
				}
				checkID = rec.ID
			}

			data, issue, _ := aiCreateDeployment(r, site.ID, checkID, strVal(args, "request_id"))
			if issue != nil {
				out["published"] = false
				out["error"] = issue.Error
				out["message"] = issue.Msg
				out["action"] = issue.Action
				return out, nil
			}
			out["published"] = true
			out["deployment"] = data
			if st, _ := data["status"].(string); st == aiStWaitingConfirm {
				out["next"] = "已经把包放上来等确认了。让管理员打开面板，在这个站的「AI 发布」里点确认，点完才真换上线"
			} else {
				out["next"] = "正在发布，用 ai_deploy_status 看进度"
			}
			return out, nil
		},
	},
	{
		name:        "ai_deploy_status",
		ownLock:     true,
		description: "查这个站发布到哪一步了：排队、备份、换文件、验证、成没成、为啥没成。不填 deployment_id 就返回最近几条。",
		inputSchema: objSchema(map[string]any{
			"site":          map[string]any{"type": "string", "description": "网站名字；只挂一个站的令牌可以不填"},
			"deployment_id": map[string]any{"type": "string", "description": "可选：要查哪一条；不填就看最近几条"},
		}),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			if issue := aiRequireTokenSite(r, site.ID); issue != nil {
				return nil, errors.New(issue.Msg)
			}
			storeMu.RLock()
			set := aiSettingFor(site.ID)
			storeMu.RUnlock()
			if id := strings.TrimSpace(strVal(args, "deployment_id")); id != "" {
				rec, ok := aiDeploys.get(id)
				if !ok || rec.SiteID != site.ID {
					return nil, fmt.Errorf("没有 %s 这条发布记录（或者不是这个站的）", id)
				}
				if tok := currentAPIToken(r); tok != nil && rec.TokenID != tok.ID && tok.SiteID == 0 {
					// 令牌只能查自己提的那条，跟网页接口一个规矩
					return nil, errors.New("这条不是你提交的，换自己的 deployment_id 查")
				}
				return aiDeployView(rec, set), nil
			}
			list := aiDeploys.listForSite(site.ID, 10)
			items := make([]map[string]any, 0, len(list))
			for _, it := range list {
				items = append(items, aiDeployView(it, set))
			}
			return map[string]any{"site": site.Name, "items": items, "count": len(items)}, nil
		},
	},
	{
		name:        "ai_versions",
		ownLock:     true,
		description: "看这个站现在跑的是哪一版、能退回哪几版（AI 发过一次就有一版旧的能退）。",
		inputSchema: objSchema(map[string]any{
			"site": map[string]any{"type": "string", "description": "网站名字；只挂一个站的令牌可以不填"},
		}),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			if issue := aiRequireTokenSite(r, site.ID); issue != nil {
				return nil, errors.New(issue.Msg)
			}
			return aiVersionsPayload(site.ID), nil
		},
	},
}

// mcpSite 从工具参数里定下要操作哪个站。单站点令牌只管它绑的那一个，
// 传了别的名字直接拒，跟 REST 的口径一样。
func mcpSite(r *http.Request, args map[string]any) (Site, error) {
	// 只有 AI 那几个工具用它，它们走的是 ownLock（外层没套锁），所以这里自己拿读锁。
	// 哪天有别的工具要用，记得别在已经持锁的地方再调一次——同一把锁重入就是死锁。
	storeMu.RLock()
	defer storeMu.RUnlock()

	name := strings.TrimSpace(strVal(args, "site"))
	if bound, scoped := boundSiteName(r); scoped {
		if bound == "" {
			return Site{}, errors.New("绑定的站点已经不在了，这串令牌没法用")
		}
		if name != "" && name != bound {
			return Site{}, fmt.Errorf("这串令牌只能操作 %s，碰不了别的站", bound)
		}
		name = bound
	}
	if name == "" {
		return Site{}, errors.New("要填 site（网站名字），说清楚发到哪个站")
	}
	for _, s := range visibleSites(r) {
		if s.Name == name {
			return s, nil
		}
	}
	return Site{}, fmt.Errorf("找不到站点 %s，或者这串令牌无权访问它", name)
}

// mcpCheckPackage 把 Base64 的 zip 落到临时区，跑同一套检查，返回预检记录。
func mcpCheckPackage(r *http.Request, site Site, set AIDeploySetting, b64 string) (AIDeployCheck, error) {
	b64 = strings.TrimSpace(b64)
	if i := strings.Index(b64, "base64,"); i >= 0 && strings.HasPrefix(b64, "data:") {
		b64 = b64[i+len("base64,"):]
	}
	if b64 == "" {
		return AIDeployCheck{}, errors.New("没给 package_base64")
	}
	// 先按 Base64 长度估一下，超了就别解了，省内存也省时间
	if est := int64(len(b64)) / 4 * 3; est > aiMaxPackageBytes+1024 {
		return AIDeployCheck{}, fmt.Errorf("包太大了：解开约 %s，上限 %s。图片视频压一压再传",
			humanSize(est), humanSize(aiMaxPackageBytes))
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return AIDeployCheck{}, errors.New("package_base64 不是合法的 Base64（注意别带换行和 data: 前缀）")
	}
	if int64(len(raw)) > aiMaxPackageBytes {
		return AIDeployCheck{}, fmt.Errorf("包太大了：%s，上限 %s", humanSize(int64(len(raw))), humanSize(aiMaxPackageBytes))
	}
	dir, err := aiNewCheckDir()
	if err != nil {
		return AIDeployCheck{}, fmt.Errorf("建不了临时目录：%v", err)
	}
	pkgPath := filepath.Join(dir, "package.zip")
	if err := os.WriteFile(pkgPath, raw, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return AIDeployCheck{}, fmt.Errorf("包写不进临时区：%v", err)
	}
	sum := sha256.Sum256(raw)
	tokenID := 0
	if tok := currentAPIToken(r); tok != nil {
		tokenID = tok.ID
	}
	rec, err := aiRunCheckOnFile(site, set, tokenID, pkgPath, dir, int64(len(raw)), hex.EncodeToString(sum[:]))
	if err != nil {
		_ = os.RemoveAll(dir)
		return AIDeployCheck{}, fmt.Errorf("包读不了：%v（确认是标准 zip，没加密码）", err)
	}
	return rec, nil
}
