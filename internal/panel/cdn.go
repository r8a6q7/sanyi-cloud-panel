// 域名前面还有没有一层，这是小白最容易栽的坑，而且栽了完全看不出来。
//
// 三种状态：
//
//	none —— 域名指着这台服务器，证书、带不带 www 全归面板管，他什么都不用操心；
//	cdn  —— 域名指着 CDN（或者别人家的服务器），证书要去那边续，两边都配跳转会打起来；
//	loop —— 已经在打转了，访客看到的是"重定向次数过多"，网站等于打不开。
//
// 这里不新增任何开关，只做两件事：把现状查出来、用人话说清楚、给一个能点的按钮。
// 小白不需要知道什么是回源、什么是反向代理，他只需要知道"点哪个"。
package panel

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// UpstreamState 一个域名从外面看是什么样。
type UpstreamState struct {
	State    string `json:"state"`     // none / cdn / loop
	Domain   string `json:"domain"`    //
	PointsTo string `json:"points_to"` // 解析出来的 IP，逗号分隔
	CdnName  string `json:"cdn_name"`  // 认出来的那层叫什么，认不出就空
	Hops     int    `json:"hops"`      // 跟了几跳
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
	CanFix   bool   `json:"can_fix"` // 有没有按钮可点
	Busy     bool   `json:"busy"`    // 站点上正开着会打架的那两个开关
}

const upstreamMaxHops = 8

// detectUpstream 从公网视角把这个域名走一遍。
// 只读，不改任何东西；失败也不报错，返回 unknown 让人自己看。
func detectUpstream(s Site) UpstreamState {
	domain := strings.TrimSpace(s.Domain)
	st := UpstreamState{Domain: domain, State: "none"}
	if domain == "" {
		st.State = "unknown"
		st.Title = "这个站没绑域名"
		st.Detail = "用 IP 加端口打开，没有域名就没有 CDN、证书、带不带 www 这些事。"
		return st
	}

	// 1) 域名现在解析到哪儿
	pointsTo := ""
	pointsLocal := false
	localIP := cachedPublicIP()
	if ips, err := net.LookupHost(domain); err == nil && len(ips) > 0 {
		pointsTo = strings.Join(ips, "、")
		for _, ip := range ips {
			if localIP != "" && strings.TrimSpace(ip) == localIP {
				pointsLocal = true
			}
		}
	}
	st.PointsTo = pointsTo

	// 2) 跟着跳转走一遍，看会不会转不完
	hops, looped, cdnName := traceRedirects("http://"+domain+"/", upstreamMaxHops)
	st.Hops = len(hops)
	st.CdnName = cdnName

	busy := s.ForceHTTPS == 1 || s.PreferWWW != 0
	res := judgeUpstream(pointsLocal, pointsTo, looped, len(hops), cdnName, busy)
	res.Domain = domain
	return res
}

// traceRedirects 从 start 开始，一跳一跳跟着走，最多 maxHops 跳。
// 返回走过的地址、有没有转不完、以及路上认出来的 CDN 痕迹。
func traceRedirects(start string, maxHops int) (hops []string, looped bool, cdn string) {
	client := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- 诊断用，自签证书也要能跟上
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 4 * time.Second,
		},
		// 自己跟，才看得见每一跳去了哪儿、有没有绕回来
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	cur := start
	seen := map[string]bool{}
	for i := 0; i < maxHops; i++ {
		if seen[cur] {
			return hops, true, cdn
		}
		seen[cur] = true
		hops = append(hops, cur)

		resp, err := client.Get(cur) // #nosec G107 -- 目标只有站点自己的域名，不是任意输入
		if err != nil {
			return hops, false, cdn
		}
		if n := cdnFromHeaders(resp.Header); n != "" && cdn == "" {
			cdn = n
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()

		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return hops, false, cdn
		}
		loc := resp.Header.Get("Location")
		if loc == "" {
			return hops, false, cdn
		}
		next, perr := resp.Request.URL.Parse(loc)
		if perr != nil {
			return hops, false, cdn
		}
		cur = next.String()
	}
	// 走了 maxHops 跳还没落地，对用户来说就是"转不完"
	return hops, true, cdn
}

// cdnFromHeaders 从响应头里认那层是谁。
// 认不出来不是错——很多 CDN 什么都不露，所以这里只做加分项，不当事。
func cdnFromHeaders(h http.Header) string {
	server := strings.ToLower(h.Get("Server"))
	switch {
	case h.Get("CF-Ray") != "" || strings.Contains(server, "cloudflare"):
		return "Cloudflare"
	case h.Get("X-Tencent-Cache") != "" || strings.Contains(server, "tencent") || strings.Contains(server, "stgw"):
		return "腾讯云 CDN"
	case strings.Contains(server, "yunjiasu") || strings.Contains(server, "tengine") || h.Get("Ali-Swift-L7-LB") != "":
		return "阿里云 CDN"
	case h.Get("X-Cache") != "" || h.Get("X-Cache-Lookup") != "" || h.Get("X-CDN") != "":
		return "CDN"
	case h.Get("Via") != "" || h.Get("X-Forwarded-For") != "":
		return "一层代理"
	}
	return ""
}

// judgeUpstream 纯判断，方便单测。busy 表示站点上开着会打架的开关。
func judgeUpstream(pointsLocal bool, pointsTo string, looped bool, hops int, cdn string, busy bool) UpstreamState {
	st := UpstreamState{PointsTo: pointsTo, CdnName: cdn, Hops: hops, Busy: busy}

	if looped {
		st.State = "loop"
		st.Title = "你的域名在打转，一直跳不到头"
		st.Detail = fmt.Sprintf("访问这个域名的时候，它一直在把你往别处甩，跟上 %d 步也没停下来。多半是前面那层（CDN 或别的加速服务）和这台服务器两边都在跳，谁也不让谁。访客看到的是「重定向次数过多」，网站等于打不开。", hops)
		if busy {
			st.Action = "点下面的按钮，我把这台服务器上的两个跳转开关关掉，让前面那层一个人管。"
			st.CanFix = true
		} else {
			st.Action = "这台服务器上没开跳转，问题在前面那层。去你的 CDN 控制台，把重复的那条跳转规则删掉。"
		}
		return st
	}

	if !pointsLocal {
		st.State = "cdn"
		st.Title = "这个域名现在不指着这台服务器"
		if pointsTo == "" {
			st.Detail = "域名现在解析不出地址。要么还没解析，要么刚改过还没生效。如果这个域名接在 CDN 上，那它指的会是 CDN，不是这台机器。"
		} else {
			st.Detail = "域名解析出来是 " + pointsTo + "，不是这台机器。说明前面隔了一层——CDN、加速服务，或者干脆是另一台服务器。所以：证书得在那边续，带不带 www 也得在那边配；这边改完东西，还要等那边刷新缓存，访客才看得到。"
		}
		if cdn != "" {
			st.Detail += "响应头里有 " + cdn + " 的痕迹，基本可以确定。"
		}
		if busy {
			st.Action = "这台服务器上的「只让 https 打开」和「让 www 当主地址」要是也开着，两边一起跳就会打成一团。点下面这个按钮，我把这两个开关关掉，让前面那层一个人管。"
			st.CanFix = true
		} else {
			st.Action = "这边不用动。记住两件事：证书去那边续，带不带 www 在那边配。"
		}
		return st
	}

	if cdn != "" {
		st.State = "cdn"
		st.Title = "域名指着这台服务器，但中间还有一层在转发"
		st.Detail = "解析出来的地址确实是本机，可回来的响应里带着 " + cdn + " 的痕迹，说明前面有缓存层在转。这边改完配置，可能要等那边缓存刷新，访客才看得到最新样子。"
		if busy {
			st.Action = "两边都配跳转会打起来。点下面这个按钮，我把本机的两个跳转开关关掉，让前面那层一个人管。"
			st.CanFix = true
		} else {
			st.Action = "这边不用动，知道有缓存这回事就行。"
		}
		return st
	}

	st.State = "none"
	st.Title = "域名指的就是这台服务器，中间没挂 CDN"
	st.Detail = "证书和带不带 www 都由这台服务器管，你不用额外操心。"
	return st
}

// ---------- 接口 ----------

func apiSiteUpstream(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var site *Site
	storeMu.RLock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s := db.Sites[i]
			site = &s
			break
		}
	}
	storeMu.RUnlock()
	if site == nil {
		failJSON(w, "找不到这个站，可能刚被删了", 1)
		return
	}
	st := detectUpstream(*site)
	okJSON(w, st, "")
}

// apiSiteCdnMode 一键按 CDN 模式配好：
// 把这台服务器上会跟 CDN 打架的两个跳转开关关掉，配置重发一遍。
// 不做别的事——不碰证书、不碰 CDN 那边，也不改域名。
func apiSiteCdnMode(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	idx := -1
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "找不到这个站，可能刚被删了", 1)
		return
	}
	orig := db.Sites[idx]
	db.Sites[idx].ForceHTTPS = 0
	db.Sites[idx].PreferWWW = 0
	snap := db.Sites[idx]

	if err := republishSiteConf(snap); err != nil {
		// 发布失败就退回原样，别留下"页面上关了、nginx 里还开着"
		db.Sites[idx] = orig
		failJSON(w, "改是改了，但让 nginx 生效的时候没成功："+err.Error()+"。已经退回原样，没留下半成品", 1)
		return
	}

	db.save()
	db.logOp(sessionOf(r).Username, "按 CDN 模式配好", snap.Name)

	okJSON(w, map[string]any{
		"force_https": 0,
		"prefer_www":  0,
	}, "已经按 CDN 模式配好了：这台服务器上的跳转都关了，带不带 www 交给前面那层管")
}

// republishSiteConf 按站点当前的开关重新生成配置、发布到 nginx。
// 停用的站只写本地那份，不往 nginx 里发（它本来就不该在 nginx 里）。
func republishSiteConf(s Site) error {
	if s.Name == "" || !safeToken(s.Name) {
		return fmt.Errorf("站点名不对劲，不敢写配置")
	}
	// 演示模式（容器里、没有真 nginx）不去碰系统，免得卡在 nginx -t 上半天不返回
	if DemoMode {
		return nil
	}
	port := sitePortOf(s)
	conf, err := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion,
		s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
	if err != nil {
		return err
	}
	local := filepath.Join(nginxConfDir(), s.Name+".conf")
	if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
		return fmt.Errorf("配置写不进去：%v", err)
	}
	if s.Status == 1 {
		return publishNginx(s.Name, local)
	}
	return nil
}
