package panel

// MCP 的"中间档"写操作：只改一个站的两样小东西——PHP 开关/版本、监听端口。
//
// 为什么这两个算中间档：它们不会删东西、不会动系统，但改错了站就打不开。
// 所以每一步都走面板里"改站点"那套一模一样的校验和发布流程：
//   端口先探占用（面板自己、SSH、数据库、别人的站都算占用）；
//   PHP 版本必须有真的 FPM socket；
//   发完配置要 nginx -t 通过、reload 完再验一次进程没退。
// 不另写一套捷径——那等于给 AI 开一条绕过检查的后门。

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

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
