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
package panel

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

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
