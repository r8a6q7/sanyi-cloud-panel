package panel

// MCP 的「写」工具：让外面的 AI 能把站建起来、把站改对，而不只是看看。
//
// 为什么走这条路而不是另写一套：建站、改站最麻烦的部分不是写台账，是
// 「校验 → 写配置 → nginx -t → reload → 等 400ms 用真请求验一遍 → 记台账」这一串，
// 里面每一处都是踩过的坑（端口被别人占、两个站抢 80 默认位、域名撞车、
// 名额超了、改到一半 nginx 不通过要回滚）。这些逻辑已经写在建站/改站的接口里，
// 这里只做「把 AI 的入参翻译成那个接口要的请求，再把回话翻译回工具结果」。
// 另写一套等于把这些坑重新踩一遍，而且两套行为迟早对不上。
//
// 边界（刻意不给 AI 的）：
//   - 删站。删站会把目录挪走、摘配置、吊销令牌，是这个面板里最不可逆的动作，
//     留给人点。AI 想删，让它回话让人确认。
//   - 单站令牌一律不准建站。它本来就是"只够着一个站"的身份。
//   - 只读级令牌使不了这些工具（write 级才放行，跟别的写工具一致）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
)

func init() { mcpTools = append(mcpTools, mcpWriteTools...) }

// mcpInvoke 把一次工具调用变成对已有 HTTP handler 的调用。
//
// 为什么要造请求：那些 handler 的行文都是围绕 http.Request 写的（读 JSON 体、
// 从路径里取 id、从会话里取操作人），拿它们的输入契约去复用最省事、也最不容易走样。
// 三个细节不能漏：
//   - 请求体要重新装一份（原来的 r.Body 已经被 MCP 报文读空了）；
//   - 路径参数用 SetPathValue 补上（handler 的 pathID 认的是路由里那份）；
//   - 会话照抄原请求的（handler 用 sessionOf(r) 记操作日志，得是"谁让干的"）。
func mcpInvoke(r *http.Request, h http.HandlerFunc, method, path string, id int, body map[string]any) (map[string]any, error) {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, errors.New("入参没法变成请求体")
		}
		payload = b
	}
	u, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("路径不合法：%s", path)
	}
	req := r.Clone(r.Context())
	req.Method = method
	req.URL = u
	req.RequestURI = path
	req.Body = io.NopCloser(bytes.NewReader(payload))
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/json")
	if id > 0 {
		req.SetPathValue("id", itoa(id))
	}
	rec := httptest.NewRecorder()
	h(rec, req)

	var resp struct {
		Code int    `json:"code"`
		Data any    `json:"data"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("面板回的话看不懂（HTTP %d）", rec.Code)
	}
	if resp.Code != 0 {
		if strings.TrimSpace(resp.Msg) == "" {
			resp.Msg = "面板拒绝了这次操作，没给原因"
		}
		return nil, errors.New(resp.Msg)
	}
	if m, ok := resp.Data.(map[string]any); ok {
		m["message"] = resp.Msg
		return m, nil
	}
	if resp.Data == nil {
		return map[string]any{"message": resp.Msg}, nil
	}
	return map[string]any{"data": resp.Data, "message": resp.Msg}, nil
}

// mcpSiteIDByName 让 AI 可以用名字指一个站（它更习惯名字，人也是）。
// 名字必须唯一命中，含糊就报错，别替它猜。
func mcpSiteIDByName(name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, errors.New("要填网站名字")
	}
	storeMu.RLock()
	defer storeMu.RUnlock()
	hit := 0
	for _, s := range db.Sites {
		if strings.EqualFold(s.Name, name) {
			if hit != 0 {
				return 0, fmt.Errorf("有不止一个网站叫「%s」，改用 id 指定", name)
			}
			hit = s.ID
		}
	}
	if hit == 0 {
		return 0, fmt.Errorf("找不到网站「%s」", name)
	}
	return hit, nil
}

// mcpSiteRef 从入参里取站：id 优先，其次 name。
func mcpSiteRef(args map[string]any) (int, error) {
	if id := intFromAny(args["id"], 0); id > 0 {
		return id, nil
	}
	return mcpSiteIDByName(strVal(args, "name"))
}

// mcpTokenSiteGuard 单站点令牌只能碰它绑定的那一个站。
//
// 这一道必须自己在工具层做：REST 那边是 apiAuth 按路径白名单拦的
// （单站令牌根本够不到 PUT /api/sites/{id}），而这里是把请求直接喂给 handler，
// 绕过了那道白名单。少这一道，一串"只管 A 站"的钥匙就能去改 B 站。
func mcpTokenSiteGuard(r *http.Request, id int) error {
	tok := currentAPIToken(r)
	if tok == nil || tok.SiteID == 0 || tok.SiteID == id {
		return nil
	}
	name := ""
	for _, s := range db.Sites {
		if s.ID == tok.SiteID {
			name = s.Name
			break
		}
	}
	if name == "" {
		return errors.New("这串令牌绑定的站已经不在了，用不了")
	}
	return fmt.Errorf("这串令牌只管「%s」这一个站，别的站它碰不到", name)
}

// mcpDenySiteToken 单站令牌不准建站（它本来只够着一个站）。
func mcpDenySiteToken(r *http.Request, what string) error {
	if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
		return fmt.Errorf("这串令牌只管一个站，不能%s", what)
	}
	return nil
}

var mcpWriteTools = []mcpTool{
	{
		name: "create_site",
		description: "新建一个网站：立刻写 nginx 配置、重载、再真发一个请求确认能打开，成功才会出现在网站列表里。" +
			"没域名就只靠端口访问（不填 port 时面板自动挑一个空闲端口）。" +
			"域名要提前把解析指到这台机器，否则会失败并说清是哪一项没过。",
		write:   true,
		ownLock: true, // 建站自己管锁（发布在锁外、记账在锁内），外面再套写锁就是自锁
		inputSchema: objSchema(map[string]any{
			"name":        map[string]any{"type": "string", "description": "网站名字：字母数字点横线下划线，最多 32 个字，不能全数字、不能点开头"},
			"domain":      map[string]any{"type": "string", "description": "域名，比如 example.com；没域名就留空，用 IP:端口访问"},
			"port":        map[string]any{"type": "number", "description": "端口，不填按 80（没域名且 80 被占时面板自动换空闲端口）"},
			"php_enabled": map[string]any{"type": "boolean", "description": "要不要跑 PHP（要装 WordPress 之类的就开）"},
			"php_version": map[string]any{"type": "string", "description": "PHP 版本，比如 8.2；开了 PHP 才需要"},
			"owner_id":    map[string]any{"type": "number", "description": "归哪个站点管理员管（台账里的账号 id），不填归当前操作人"},
			"remark":      map[string]any{"type": "string", "description": "备注，写给自己看的一句话"},
		}, "name"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			if err := mcpDenySiteToken(r, "建站"); err != nil {
				return nil, err
			}
			body := map[string]any{}
			for _, k := range []string{"name", "domain", "port", "php_enabled", "php_version", "owner_id", "remark"} {
				if v, ok := args[k]; ok {
					body[k] = v
				}
			}
			out, err := mcpInvoke(r, apiSitesAdd, "POST", "/api/sites", 0, body)
			if err != nil {
				return nil, err
			}
			// 建站接口回的是 id/port/access_url，AI 下一步通常要访问地址
			return out, nil
		},
	},
	{
		name: "update_site",
		description: "改一个网站：绑域名、换端口、开/关强制 https、开/关裸域跳 www、改备注、改归谁管、开/关 PHP。" +
			"只传要改的字段，别的保持原样。改了域名或端口会重写 nginx 配置并验真。",
		write:   true,
		ownLock: true, // 改站同理：发布在锁外，handler 自己拿读锁/写锁
		inputSchema: objSchema(map[string]any{
			"id":          map[string]any{"type": "number", "description": "网站 id；不方便记就改用 name"},
			"name":        map[string]any{"type": "string", "description": "网站名字（跟 id 二选一）"},
			"domain":      map[string]any{"type": "string", "description": "域名；传空串表示解绑，改回 IP:端口访问"},
			"port":        map[string]any{"type": "number", "description": "端口"},
			"force_https": map[string]any{"type": "boolean", "description": "只让 https 访问；这个站得先有能用的证书"},
			"prefer_www":  map[string]any{"type": "number", "description": "地址归一：0 不归一 / 1 www 当主 / 2 裸域当主；要先有能覆盖两个名字的证书"},
			"php_enabled": map[string]any{"type": "boolean", "description": "要不要跑 PHP"},
			"php_version": map[string]any{"type": "string", "description": "PHP 版本"},
			"owner_id":    map[string]any{"type": "number", "description": "改归谁管；0 表示收回管理员自己名下"},
			"remark":      map[string]any{"type": "string", "description": "备注"},
		}),
		run: func(r *http.Request, args map[string]any) (any, error) {
			id, err := mcpSiteRef(args)
			if err != nil {
				return nil, err
			}
			if err := mcpTokenSiteGuard(r, id); err != nil {
				return nil, err
			}
			body := map[string]any{}
			for _, k := range []string{"domain", "port", "force_https", "prefer_www",
				"php_enabled", "php_version", "owner_id", "remark"} {
				if v, ok := args[k]; ok {
					body[k] = v
				}
			}
			if len(body) == 0 {
				return nil, errors.New("没说要改什么：至少传一个要改的字段（比如 domain 或 remark）")
			}
			return mcpInvoke(r, apiSitesUpdate, "PUT", "/api/sites/"+itoa(id), id, body)
		},
	},
	{
		name: "toggle_site",
		description: "把一个网站停下来，或者重新开起来。停下 = 摘掉它的 nginx 配置并验真，目录和文件都还在。" +
			"网站出问题、被打了、或者临时不想要了，用这个比删站安全。",
		write:   true,
		ownLock: true,
		inputSchema: objSchema(map[string]any{
			"id":      map[string]any{"type": "number", "description": "网站 id；不方便记就改用 name"},
			"name":    map[string]any{"type": "string", "description": "网站名字（跟 id 二选一）"},
			"enabled": map[string]any{"type": "boolean", "description": "true 开起来，false 停下来"},
		}, "enabled"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			id, err := mcpSiteRef(args)
			if err != nil {
				return nil, err
			}
			en, ok := args["enabled"].(bool)
			if !ok {
				return nil, errors.New("enabled 要传 true 或 false")
			}
			if err := mcpTokenSiteGuard(r, id); err != nil {
				return nil, err
			}
			// 启停接口是"翻转"语义（开着的就停、停着的就开），不认入参里的目标状态。
			// AI 说"确保它是开着的"时不能盲翻——先看现状，已经对了就别动。
			storeMu.RLock()
			cur, found := -1, false
			for _, s := range db.Sites {
				if s.ID == id {
					cur, found = s.Status, true
					break
				}
			}
			storeMu.RUnlock()
			if !found {
				return nil, fmt.Errorf("没有 id 为 %d 的网站", id)
			}
			if (cur == 1) == en {
				state := "开着的"
				if !en {
					state = "停着的"
				}
				return map[string]any{"id": id, "status": cur,
					"message": "这个网站本来就是" + state + "，没动它"}, nil
			}
			return mcpInvoke(r, apiSitesToggle, "POST", "/api/sites/"+itoa(id)+"/toggle", id, nil)
		},
	},
}
