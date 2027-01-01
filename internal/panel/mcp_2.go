package panel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ===== 原 mcp_write.go =====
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

// ===== 原 mcp_diag.go 的文件头注释 =====
// MCP 里的「看得见」那一组：只读，一个文件都不动。
//
// 为什么单独一组：AI 想帮忙的时候，最先要的不是改东西的权限，是"眼前到底啥情况"。
// 网站打不开、磁盘满了、某个文件到底在不在 —— 这些它自己看一眼就能回答，
// 不该每次都让人点开面板截图给它看。
//
// 边界照旧：
//   - 这三个工具只读，read 级令牌就能用；write 级当然也能用。
//   - 只认台账里记着的站点，不接受任意地址 —— 不给人当端口扫描器使。
//   - 文件夹只让自己站的那棵树，单站点令牌看不到别人的站。
//   - 日志那种混着别人站的东西没做，宁可少一个工具，也别把客户的东西露出去。

// ===== 原 mcp_diag.go =====
var mcpDiagTools = []mcpTool{
	{
		name: "system_health",
		description: "看这台机器累不累：CPU、内存、磁盘还剩多少、开机多久。只读，不动任何东西。" +
			"遇到「网站慢」「打不开」先看这里，能排掉一半原因。",
		inputSchema: objSchema(map[string]any{}),
		// 不碰台账，自己不拿锁（外层也不套——/mcp 在 storeGuard 里已豁免）
		ownLock: true,
		run: func(r *http.Request, _ map[string]any) (any, error) {
			ov := overview()
			mem, _ := ov["memory"].(map[string]any)
			disk, _ := ov["disk"].(map[string]any)
			cpu, _ := ov["cpu"].(map[string]any)
			out := map[string]any{
				"panel_version": PanelVersion,
				"uptime":        ov["uptime"],
				"system_time":   ov["system_time"],
				"cpu":           cpu,
				"memory_used":   firstOf(mem, "used"),
				"memory_total":  firstOf(mem, "total"),
				"memory_pct":    firstOf(mem, "percent"),
				"disk_used":     firstOf(disk, "used"),
				"disk_total":    firstOf(disk, "total"),
				"disk_free":     firstOf(disk, "free"),
				"disk_pct":      firstOf(disk, "percent"),
			}
			// 顺带圈一句人话结论，AI 转述时不用自己算
			if pct, ok := disk["percent"].(float64); ok && pct >= 90 {
				out["hint"] = "磁盘快满了（" + strconv.FormatFloat(pct, 'f', 1, 64) + "%），再往里写东西容易出错"
			}
			if pct, ok := mem["percent"].(float64); ok && pct >= 90 {
				out["hint"] = "内存快占满了，网站会变慢甚至打不开"
			}
			return out, nil
		},
	},
	{
		name: "site_probe",
		description: "从面板这台机器上打开某个站，看它现在通不通：能不能连上、返回几号状态、用了多久、多大。" +
			"只看不改，也不会去访问外部网址。网站「打不开」先跑这个。",
		inputSchema: objSchema(map[string]any{
			"site": map[string]any{"type": "string", "description": "网站名字"},
			"path": map[string]any{"type": "string", "description": "要打开哪个页面，默认 /index.html；填 / 就看根地址"},
		}, "site"),
		ownLock: true,
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			p := strings.TrimSpace(strVal(args, "path"))
			if p == "" {
				p = "/index.html"
			}
			// 只认站内路径：塞一个完整网址进来直接拒，别让它变成"帮我访问外面"
			if strings.Contains(p, "://") {
				return nil, errors.New("path 只填站内路径，比如 /index.html，不能填网址")
			}
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			return probeSite(site, p)
		},
	},
	{
		name:        "site_files",
		description: "列出一个网站目录里有哪些文件（只列一层，不递归）。只读。想确认某个文件在不在、占多大、什么时候改的，用这个。",
		inputSchema: objSchema(map[string]any{
			"site":  map[string]any{"type": "string", "description": "网站名字"},
			"path":  map[string]any{"type": "string", "description": "看哪个子目录，相对网站根目录，默认看根目录；例如 css"},
			"limit": map[string]any{"type": "number", "description": "最多列几个，默认 200，最大 500"},
		}, "site"),
		ownLock: true,
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			rel := strings.Trim(strings.TrimSpace(strVal(args, "path")), "/")
			limit := 200
			if n, ok := numArg(args, "limit"); ok && n > 0 {
				limit = n
			}
			if limit > 500 {
				limit = 500
			}
			return listSiteDir(site, rel, limit)
		},
	},
}

func init() { mcpTools = append(mcpTools, mcpDiagTools...) }

// firstOf 从 overview 的 map 里取一个键，取不到给 nil（AI 那边看到 null 比看到 0 更准）。
func firstOf(m map[string]any, k string) any {
	if m == nil {
		return nil
	}
	return m[k]
}

// numArg 取数字参数：JSON 解出来 float64，也兼容手写成字符串的情况。
func numArg(args map[string]any, k string) (int, bool) {
	switch v := args[k].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n, true
		}
	}
	return 0, false
}

// probeSite 只探本机上的这个站。
//
// 不接受任意 URL 是有意的：真要放开，这个工具就成了一台可以对着
// 内网任意端口打请求的机器（AI 被人喂了坏提示词，第一个试的就是这）。
// 所以地址由台账拼，参数只有站点名和页面路径。
func probeSite(site Site, path string) (any, error) {
	port := site.Port
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("这个站没记端口，探不了")
	}
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	url := scheme + "://127.0.0.1:" + strconv.Itoa(port) + path

	client := &http.Client{
		Timeout: 6 * time.Second,
		// 不跟跳转：站里要是有 302 指向外网，跟过去就成了替它访问外网。
		// 只看第一跳，跳转本身也是有用的信息（302 到哪去了）。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	out := map[string]any{
		"site":      site.Name,
		"url":       url,
		"reachable": false,
	}
	start := time.Now()
	resp, err := client.Get(url)
	cost := time.Since(start).Milliseconds()
	out["cost_ms"] = cost
	if err != nil {
		// 连接被拒 = 端口上没服务在听；域名解析这类在这个地址上不会发生
		out["error"] = friendlyDialErr(err)
		return out, nil
	}
	defer resp.Body.Close()
	out["reachable"] = true
	out["status"] = resp.StatusCode
	out["content_type"] = resp.Header.Get("Content-Type")

	buf := make([]byte, 1024)
	n, _ := resp.Body.Read(buf)
	out["size_hint"] = humanSize(resp.ContentLength)
	if n > 0 {
		// 截一段开头：是普通页面、还是 nginx 的默认页、还是 404，一眼能看出来
		head := strings.TrimSpace(string(buf[:n]))
		head = strings.Join(strings.Fields(head), " ")
		if len(head) > 300 {
			head = head[:300] + "…"
		}
		out["head"] = head
	}
	switch {
	case resp.StatusCode == 200:
		out["verdict"] = "正常打开"
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		out["verdict"] = "这个地址让浏览器去别处（" + resp.Header.Get("Location") + "）"
	case resp.StatusCode == 403:
		out["verdict"] = "服务在，但不让看（多半是目录里没有首页文件）"
	case resp.StatusCode == 404:
		out["verdict"] = "服务在，但这个文件不存在"
	case resp.StatusCode >= 500:
		out["verdict"] = "服务在，但它自己出错了"
	default:
		out["verdict"] = "返回了 " + strconv.Itoa(resp.StatusCode)
	}
	return out, nil
}

// friendlyDialErr 把 Go 的拨号错误翻成人话，别把 dial tcp 那串原样扔给用户。
func friendlyDialErr(err error) string {
	var ne net.Error
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return "这个端口上没有网站在跑（端口没开或服务停了）"
	case strings.Contains(msg, "i/o timeout") || (errors.As(err, &ne) && ne.Timeout()):
		return "连上了但一直不回话（网站卡住了，或者正在处理很慢）"
	case strings.Contains(msg, "no such host"):
		return "这个域名找不到"
	}
	return "连不上：" + msg
}

// listSiteDir 列站点里的一个目录。
//
// 两层拦：先把字符串级路径锁在这个站的根目录里，再走 safefs 的 os.Root
// 让内核再拦一次（软链、.. 那些花活在内核那层就过不去）。
func listSiteDir(site Site, rel string, limit int) (any, error) {
	if site.RootPath == "" {
		return nil, errors.New("这个站没记目录，看不到文件")
	}
	if strings.Contains(rel, "..") {
		return nil, errors.New("路径里不能有 ..")
	}
	base := filepath.Clean(site.RootPath)
	target := base
	if rel != "" {
		target = filepath.Join(base, filepath.FromSlash(rel))
	}
	if !withinDir(filepath.Clean(target), base) {
		return nil, errors.New("这个路径不在这网站里面")
	}
	// 软链逃逸：解析成真实路径再比一次，出了站根就不认
	if rp, e := filepath.EvalSymlinks(target); e == nil {
		rb := base
		if b, e2 := filepath.EvalSymlinks(base); e2 == nil {
			rb = b
		}
		if !withinDir(rp, rb) {
			return nil, errors.New("这个路径指到网站外头去了")
		}
	}

	entries, err := siteReadDir(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("网站上没有 %s 这个目录", "/"+rel)
		}
		return nil, fmt.Errorf("读不了这个目录：%v", err)
	}
	type item struct {
		Name    string `json:"name"`
		IsDir   bool   `json:"is_dir"`
		Size    string `json:"size"`
		Mtime   string `json:"mtime"`
		RelPath string `json:"rel"`
	}
	out := []item{}
	total := 0
	for _, e := range entries {
		total++
		if len(out) >= limit {
			continue
		}
		it := item{Name: e.Name(), IsDir: e.IsDir()}
		if strings.HasPrefix(rel, "") && rel != "" {
			it.RelPath = rel + "/" + e.Name()
		} else {
			it.RelPath = e.Name()
		}
		if fi, e2 := siteStat(filepath.Join(target, e.Name())); e2 == nil {
			it.Mtime = fi.ModTime().Format("2006-01-02 15:04")
			if !e.IsDir() {
				it.Size = humanSize(fi.Size())
			}
		}
		out = append(out, it)
	}
	res := map[string]any{
		"site":    site.Name,
		"path":    "/" + rel,
		"count":   len(out),
		"entries": out,
	}
	if total > len(out) {
		res["truncated"] = true
		res["note"] = fmt.Sprintf("这个目录一共 %d 项，只列了前 %d 项", total, len(out))
	}
	return res, nil
}

// ===== 原 mcp_site_tools.go =====
// mcpPortUsable / mcpPHPUsable / mcpPublishSite 是三个替身边界。
// 单元测试换掉它们，就不用真去占端口、真去 reload nginx。
var (
	mcpPortUsable  = checkSitePortUsable
	mcpPHPUsable   = checkPHPVersionUsable
	mcpPublishSite = publishSiteEditErr
)

// mcpApplySiteChange 是这两个工具共用的落账流程：
// 拿站 → 在副本上改 → 发布 → 复核这半秒没人动过 → 落账。
// 跟面板里 PUT /api/sites/{id} 的顺序一致，连"改到一半被别人动过就整笔放弃"也一样。
func mcpApplySiteChange(r *http.Request, siteName string, mutate func(*Site) error, action string) (map[string]any, error) {
	storeMu.RLock()
	idx, orig := -1, Site{}
	for i := range db.Sites {
		if db.Sites[i].Name == siteName {
			idx, orig = i, db.Sites[i]
			break
		}
	}
	storeMu.RUnlock()
	if idx < 0 {
		return nil, fmt.Errorf("网站 %s 不存在", siteName)
	}

	next := orig
	if err := mutate(&next); err != nil {
		return nil, err
	}
	if next == orig {
		return nil, errors.New("这次什么也没改（给的值跟现在一样）")
	}

	// 跟建站、删站排同一队：两边同时 reload nginx 会互相踩
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()
	if err := mcpPublishSite(next); err != nil {
		return nil, fmt.Errorf("新配置没发出去，站还是原样：%v", err)
	}
	storeMu.Lock()
	cur := -1
	for i := range db.Sites {
		if db.Sites[i].ID == orig.ID {
			cur = i
			break
		}
	}
	if cur < 0 || db.Sites[cur] != orig {
		storeMu.Unlock()
		// 这半秒有人也改过它：按台账现状重发一遍，守住"配置跟台账一致"
		_ = republishSiteConf(orig)
		return nil, errors.New("这个站刚才在别处被改过，这次改动没落账。刷新看看现在的样子，再来一次")
	}
	db.Sites[cur] = next
	db.save()
	db.logOp(userNameOf(r), action, next.Name)
	storeMu.Unlock()

	// 无域名 + 80 的站会牵动 80 兜底页，跟面板里一样顺手复位
	if unbound80Site(orig) || unbound80Site(next) {
		storeMu.RLock()
		_, _ = ensureDefaultServer()
		storeMu.RUnlock()
	}
	return map[string]any{
		"site":        next.Name,
		"port":        sitePortOf(next),
		"php_enabled": next.PHPEnabled == 1,
		"php_version": next.PHPVersion,
		"verified":    "配置已通过 nginx 校验并重载，重载后进程还在",
		"how_to_open": siteOpenHint(next),
	}, nil
}

// siteOpenHint 告诉 AI（和用户）这个站现在怎么打开，省得改完端口不知道去哪儿看。
func siteOpenHint(s Site) string {
	port := sitePortOf(s)
	host := strings.TrimSpace(s.Domain)
	if host == "" {
		if port == 80 {
			return "服务器 IP 直接打开（80 端口）"
		}
		return "服务器 IP:" + itoa(port)
	}
	if port == 80 {
		return "http://" + host
	}
	if port == 443 {
		return "https://" + host
	}
	return "http://" + host + ":" + itoa(port)
}

// sitePHPMutate 开/关 PHP 或换版本。规则跟面板里那张表单一致：
// 开了就必须有版本，版本必须有真的 FPM socket；关了就把版本清空。
func sitePHPMutate(s *Site, enable bool, ver string) error {
	ver = strings.TrimSpace(ver)
	if !enable {
		s.PHPEnabled = 0
		s.PHPVersion = ""
		return nil
	}
	if ver == "" {
		return errors.New("要开 PHP 就得给个版本，比如 8.3。先调 list_php_versions 看看这台机器装了哪些")
	}
	if why := mcpPHPUsable(ver); why != "" {
		return errors.New(why)
	}
	s.PHPEnabled = 1
	s.PHPVersion = ver
	return nil
}

// sitePortMutate 换监听端口。1~65535，且不能是面板自己、SSH、数据库或别的站在用的。
func sitePortMutate(s *Site, port int) error {
	if port < 1 || port > 65535 {
		return errors.New("端口要在 1~65535 之间")
	}
	if port == sitePortOf(*s) {
		return fmt.Errorf("这个站现在就在用 %d，不用改", port)
	}
	if why := mcpPortUsable(port); why != "" {
		return errors.New(why)
	}
	s.Port = port
	return nil
}

// mcpSiteTools 中间档的两个工具，挂到 MCP 工具表后面。
// ownLock：它们自己拿台账锁（跟 ai_publish 一个道理），外层不要再套。
var mcpSiteTools = []mcpTool{
	{
		name: "set_site_php",
		description: "给一个网站开 PHP、换成别的 PHP 版本，或者关掉 PHP。会当场重写这个站的 nginx 配置并校验重载，" +
			"失败就整笔不改。想先看装了哪些版本，用 list_php_versions。",
		write:   true,
		ownLock: true,
		inputSchema: objSchema(map[string]any{
			"site":    map[string]any{"type": "string", "description": "网站名字；单站点令牌可以不填"},
			"enable":  map[string]any{"type": "boolean", "description": "true 开 PHP（默认），false 关掉 PHP 变成纯静态站"},
			"version": map[string]any{"type": "string", "description": "PHP 版本，比如 8.3。enable=false 时不用填"},
		}),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			enable := true
			if v, ok := args["enable"].(bool); ok {
				enable = v
			}
			ver := strings.TrimSpace(strVal(args, "version"))
			return mcpApplySiteChange(r, site.Name, func(s *Site) error {
				return sitePHPMutate(s, enable, ver)
			}, "MCP 改站点 PHP")
		},
	},
	{
		name: "set_site_port",
		description: "改一个网站的监听端口（比如从 8080 换到 8081）。会先查这个端口有没有被面板自己、SSH、数据库或别的站占着，" +
			"再重写配置并校验重载；不通过就整笔不改。",
		write:   true,
		ownLock: true,
		inputSchema: objSchema(map[string]any{
			"site": map[string]any{"type": "string", "description": "网站名字；单站点令牌可以不填"},
			"port": map[string]any{"type": "number", "description": "新的监听端口，1~65535"},
		}, "port"),
		run: func(r *http.Request, args map[string]any) (any, error) {
			site, err := mcpSite(r, args)
			if err != nil {
				return nil, err
			}
			port := intFromAny(args["port"], 0)
			if port == 0 {
				return nil, errors.New("要给一个 port，比如 8080")
			}
			return mcpApplySiteChange(r, site.Name, func(s *Site) error {
				return sitePortMutate(s, port)
			}, "MCP 改站点端口")
		},
	},
	{
		name:        "list_php_versions",
		description: "列出这台机器上真装了、能用的 PHP 版本（要有真的 FPM socket 才算）。给 set_site_php 挑版本用。",
		inputSchema: objSchema(map[string]any{}),
		run: func(r *http.Request, _ map[string]any) (any, error) {
			out := map[string]any{"versions": installedPHPVersionList()}
			return out, nil
		},
	},
}

// installedPHPVersionList 这台机器上真能用的 PHP 版本（scanPHPVersions 探出来的那批，
// 有 socket 的才算），由小到大排。
func installedPHPVersionList() []string {
	var out []string
	for _, v := range scanPHPVersions() {
		if v.Socket != "" {
			out = append(out, v.Version)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := strings.Split(out[i], "."), strings.Split(out[j], ".")
		for k := 0; k < len(a) && k < len(b); k++ {
			x, y := atoiSafe(a[k], 0), atoiSafe(b[k], 0)
			if x != y {
				return x < y
			}
		}
		return len(a) < len(b)
	})
	return out
}

func init() {
	mcpTools = append(mcpTools, mcpSiteTools...)
}
