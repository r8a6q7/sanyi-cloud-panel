// 排障助手：网站打不开的时候，面板自己把该看的都看一遍，用人话给一句结论。
//
// 为什么不接大模型：这台机器 2G 内存，跑不动能用的模型；而且大模型看不到
// 这台机器——它只能猜，面板能真去看。所以这里是一条条硬检查 + 规则判断，
// 不联网、不花钱、不占内存，结论还能说清"凭什么是这个原因"。
package panel

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DiagSignal 一样东西实际看到什么。Value 是写给小白的一句人话。
type DiagSignal struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
	OK    bool   `json:"ok"`
}

// DiagResult 一次问诊的结果
type DiagResult struct {
	SiteID   int          `json:"site_id"`
	SiteName string       `json:"site_name"`
	Domain   string       `json:"domain,omitempty"`
	DomainCN string       `json:"domain_cn,omitempty"`
	Level    string       `json:"level"` // ok / warn / bad
	Verdict  string       `json:"verdict"`
	Steps    []string     `json:"steps"`
	Signals  []DiagSignal `json:"signals"`
	Elapsed  int          `json:"elapsed_ms"`
	// Upstream 域名前面还有没有一层（CDN/代理），以及会不会打转。
	// 体检顺带查这一项：小白几乎不会自己去查域名指向，但这一层最能把人坑住。
	Upstream *UpstreamState `json:"upstream,omitempty"`
}

// nginxRunning nginx 到底在不在跑。容器里没有 systemd，再退一步看进程。
func nginxRunning() bool {
	if systemdIsActive(runCmdTimeout("systemctl is-active nginx 2>/dev/null", 3*time.Second)) {
		return true
	}
	return strings.TrimSpace(runCmdTimeout("pgrep -x nginx 2>/dev/null", 3*time.Second)) != ""
}

// diskUsedPct 这个路径所在分区用了百分之多少。算不出来返回 -1。
func diskUsedPct(p string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return -1
	}
	total := st.Blocks * uint64(st.Bsize)
	free := st.Bavail * uint64(st.Bsize)
	if total == 0 {
		return -1
	}
	return int((total - free) * 100 / total)
}

// collectSignals 把这个站相关的、能在几毫秒内拿到的东西全看一遍。
// 顺序按"出问题时的可能性"排：开关 → 服务器程序 → 配置 → 端口 → 文件 → 语言 → 证书 → 磁盘 → 最后真访问一次。
func collectSignals(s Site) []DiagSignal {
	sigs := []DiagSignal{}
	root := siteDocRoot(s)

	// 1) 开关
	if s.Status == 1 {
		sigs = append(sigs, DiagSignal{"site_switch", "网站开关", "开着", true})
	} else {
		sigs = append(sigs, DiagSignal{"site_switch", "网站开关", "关着（外面打不开）", false})
	}

	// 2) nginx
	if nginxRunning() {
		sigs = append(sigs, DiagSignal{"nginx", "服务器上的网站程序", "在跑", true})
	} else {
		sigs = append(sigs, DiagSignal{"nginx", "服务器上的网站程序", "没在跑", false})
	}

	// 3) 面板这边的配置 + 系统 nginx 里的配置：两份都要在，缺一份就不生效
	panelConf := filepath.Join(nginxConfDir(), s.Name+".conf")
	if _, err := os.Stat(panelConf); err == nil {
		sigs = append(sigs, DiagSignal{"conf_panel", "面板记的配置", "在", true})
	} else {
		sigs = append(sigs, DiagSignal{"conf_panel", "面板记的配置", "不见了", false})
	}
	if _, err := os.Stat(systemNginxConf(s.Name)); err == nil {
		sigs = append(sigs, DiagSignal{"conf_system", "nginx 里加载的配置", "在", true})
	} else {
		sigs = append(sigs, DiagSignal{"conf_system", "nginx 里加载的配置", "找不到（等于没配这个站）", false})
	}

	// 4) 端口有没有人在听
	port := sitePortOf(s)
	if portListening(port) {
		sigs = append(sigs, DiagSignal{"port", "端口有没有人接", fmt.Sprintf("%d 端口在听", port), true})
	} else {
		sigs = append(sigs, DiagSignal{"port", "端口有没有人接", fmt.Sprintf("%d 端口没人在听", port), false})
	}

	// 5) 目录和首页文件
	dirOK := false
	if st, err := os.Stat(root); err == nil && st.IsDir() {
		dirOK = true
		sigs = append(sigs, DiagSignal{"dir", "网站文件目录", root, true})
	} else {
		sigs = append(sigs, DiagSignal{"dir", "网站文件目录", "不存在：" + root, false})
	}
	idx := ""
	if dirOK {
		for _, n := range []string{"index.html", "index.htm", "index.php"} {
			if _, err := os.Stat(filepath.Join(root, n)); err == nil {
				idx = n
				break
			}
		}
		if idx != "" {
			sigs = append(sigs, DiagSignal{"index", "首页文件", "有 " + idx, true})
		} else {
			sigs = append(sigs, DiagSignal{"index", "首页文件", "目录里没有 index.html / index.php", false})
		}
	}

	// 6) 要用 PHP 的站，得确认那个版本的 FPM 真的在跑
	if s.PHPEnabled == 1 {
		if socks := phpSocketFor(s.PHPVersion); socks != "" {
			sigs = append(sigs, DiagSignal{"php", "PHP " + s.PHPVersion, "在跑", true})
		} else {
			sigs = append(sigs, DiagSignal{"php", "PHP " + s.PHPVersion, "没在跑（页面会报 502）", false})
		}
	}

	// 7) 开了"只让 https"却没证书：http 被跳走、https 又打不开，等于彻底打不开
	if s.ForceHTTPS == 1 && strings.TrimSpace(s.Domain) != "" {
		cert, key := siteCertFor(s.Domain)
		if _, err1 := os.Stat(cert); err1 == nil {
			if _, err2 := os.Stat(key); err2 == nil {
				sigs = append(sigs, DiagSignal{"https", "https 证书", "在", true})
			} else {
				sigs = append(sigs, DiagSignal{"https", "https 证书", "只有证书没有私钥", false})
			}
		} else {
			sigs = append(sigs, DiagSignal{"https", "https 证书", "找不到证书文件", false})
		}
	}

	// 8) 磁盘
	if pct := diskUsedPct(DataDir); pct >= 0 {
		if pct >= 90 {
			sigs = append(sigs, DiagSignal{"disk", "磁盘", fmt.Sprintf("已经用了 %d%%", pct), false})
		} else {
			sigs = append(sigs, DiagSignal{"disk", "磁盘", fmt.Sprintf("用了 %d%%", pct), true})
		}
	}

	// 9) 最后真敲一次门：从服务器内部访问这个站，看到底回什么
	sigs = append(sigs, homeSignal(s))
	return sigs
}

// probeHomeFollow 从服务器内部打开这个站，跟着跳转一路走到底。
//
// 跟体检里的 probeHome 不是一回事：体检故意不跟跳转，是为了看清中间发生了
// 什么；排障要回答的是"用户最后到底看到什么"，所以必须跟。301 跳到 https
// 是本该发生的事，拿它当故障报，人会被指去查一堆不相干的日志。
func probeHomeFollow(s Site) (code int, final string, err error) {
	port := sitePortOf(s)
	host := strings.TrimSpace(s.Domain)
	if host == "" {
		host = "127.0.0.1"
	}
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	// 端口不是 80/443 的站，Host 头必须带端口，不然会被 301 到带端口的地址
	if (scheme == "http" && port != 80) || (scheme == "https" && port != 443) {
		host = fmt.Sprintf("%s:%d", host, port)
	}

	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- 自己签的证书也要能查
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 4 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return http.ErrUseLastResponse // 绕圈了，停下来，把最后那个地址报给人看
			}
			return nil
		},
	}

	req, e := http.NewRequest("GET", fmt.Sprintf("%s://127.0.0.1:%d/", scheme, port), nil)
	if e != nil {
		return 0, "", e
	}
	req.Host = host
	req.Header.Set("User-Agent", "SanyiPanel-Diag/1.0")
	resp, e := client.Do(req)
	if e != nil {
		return 0, "", e
	}
	defer resp.Body.Close()
	// 把正文读掉（限 512KB），否则连接不干净，有的服务端会一直挂着
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512*1024))
	final = ""
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
	}
	return resp.StatusCode, final, nil
}

// hostOf 把一长串地址压成域名，界面上不占地方。
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}

// prettyHost 地址栏里那串给小白看的写法：中文域名还原成中文，端口留着。
func prettyHost(raw string) string {
	h := hostOf(raw)
	host, port := h, ""
	if i := strings.LastIndex(h, ":"); i > 0 {
		host, port = h[:i], h[i:]
	}
	if c := domainDisplay(host); c != "" {
		host = c
	}
	return host + port
}

// homeSignal 真打开一次，按"用户最后看到什么"下结论。
func homeSignal(s Site) DiagSignal {
	it := DiagSignal{Key: "home", Label: "从服务器里打开这个站"}
	code, final, err := probeHomeFollow(s)
	switch {
	case err != nil:
		it.Value = "连不上：" + plainErr(err)
		return it
	case code >= 200 && code < 300:
		it.OK = true
		it.Value = fmt.Sprintf("能打开，返回 %d", code)
		if h := prettyHost(final); h != "" && !strings.HasPrefix(h, "127.0.0.1") {
			it.Value = fmt.Sprintf("能打开，跳到 %s 之后返回 %d，正常", h, code)
		}
	case code >= 300 && code < 400:
		it.Value = fmt.Sprintf("一直在跳转，最后停在 %s，像在绕圈", prettyHost(final))
	case code >= 500:
		it.Value = fmt.Sprintf("服务器自己报错，返回 %d", code)
	default:
		it.Value = fmt.Sprintf("返回 %d，首页文件找不到或者不让访问", code)
	}
	return it
}

// judgeDiagnosis 一堆信号 → 一句话结论 + 怎么办。
// 这是纯函数：只吃信号，不碰系统，单测全打在这里。
func judgeDiagnosis(s Site, sigs []DiagSignal) (level, verdict string, steps []string) {
	ok := func(k string) bool {
		for _, it := range sigs {
			if it.Key == k {
				return it.OK
			}
		}
		return true // 没采到这项，当作没问题，不误报
	}
	val := func(k string) string {
		for _, it := range sigs {
			if it.Key == k {
				return it.Value
			}
		}
		return ""
	}

	switch {
	case !ok("site_switch"):
		return "bad", "这个网站现在是关着的——面板里关掉的站，外面是打不开的。",
			[]string{"到「我的网站」，找到这一行，点「启用」，然后再查一次。"}

	case !ok("nginx"):
		return "bad", "服务器上管网站的程序（nginx）没在跑，所以这台机器上所有网站都打不开，不只是这一个。",
			[]string{"到「设置」里找「重启 nginx」点一下；命令行就是 systemctl start nginx。",
				"起了马上又挂，多半是某个站的配置写坏了：去「备份与诊断」打个诊断包，里面能看见 nginx 自己报的错。"}

	case !ok("conf_panel") || !ok("conf_system"):
		return "bad", "服务器上的网站程序（nginx）里没有这个站的配置——域名指过来也没人接，自然打不开。",
			[]string{"到「我的网站」点这个站的「修改」，什么都不改，直接点保存：面板会把配置重新写一遍并让 nginx 加载。",
				"如果保存时提示校验没过，按提示改（多半是端口冲突或者别的站的配置有错）。"}

	case !ok("port"):
		return "bad", fmt.Sprintf("配置里写着这个站，但 %s——说明这份配置没被 nginx 加载，或者被同端口的另一个站顶掉了。", val("port")),
			[]string{"到「设置」里点「重启 nginx」，让它重新读一遍配置。",
				"重启后还是不通，看看这个站用的端口是不是被别的站占了：到「我的网站」比一下端口那一列。"}

	case !ok("dir"):
		return "bad", "网站的文件目录不见了：" + strings.TrimPrefix(val("dir"), "不存在：") + "。文件都没了，nginx 只能回 404 或者 500。",
			[]string{"先在「网站文件」里看看这个目录还在不在。",
				"确认是被删了，就到「备份与诊断」里恢复一份最近的备份，或者重新放一份网页进去。"}

	case !ok("index"):
		return "bad", "目录在，但里面没有首页文件（index.html 或 index.php）。浏览器打开就会看到 403 或者一片空白。",
			[]string{"到「网站文件」放一个 index.html 进去。",
				"手上只有一段网页代码的话，用「粘贴网页建站」更快：粘进去就直接上线。"}

	case !ok("php"):
		return "bad", "这个站要用 PHP，但 PHP " + s.PHPVersion + " 没在跑，页面会报 502 Bad Gateway。",
			[]string{"到「PHP 设置」看看这个版本装了没、有没有启动。",
				"没装的话去「常用软件」装一个；已经装了还没起来，就在「PHP 设置」里点启动。"}

	case !ok("https"):
		return "bad", "这个站开了「只让 https 打开」，但 https 的证书文件不在——http 被强制跳走，https 又打不开，等于彻底上不去。",
			[]string{"到「网站加密锁」给这个域名重新申请一次证书。",
				"证书一时半会儿申请不下来，先到「修改」里把「只让 https 打开」关掉，至少 http 能上。"}

	case !ok("disk"):
		return "warn", "磁盘快满了（" + val("disk") + "）。网站写日志、传图片、WordPress 更新都会失败，表现出来是各种莫名其妙的错。",
			[]string{"到「备份与诊断」把旧的备份包、诊断包清一清；「回收站」里的东西也占了磁盘。"}

	case !ok("home"):
		steps := []string{"到「网站日志」看最后几条报错，那里写的是网站程序自己报的错。"}
		if s.PHPEnabled == 1 {
			steps = append(steps, "PHP 站常见两种：代码报错、内存不够。先看日志，再动设置。")
		} else {
			steps = append(steps, "这个站不跑 PHP，不会有 PHP 报错：先看首页文件是不是真叫 index.html，再看 nginx 的错误日志。")
		}
		return "bad", "配置、端口、文件都在，但从服务器里面打开它还是不对劲：" + val("home"), steps

	default:
		return "ok", "从服务器里面看，这个站是好的：配置在、端口在听、首页正常返回。问题多半在服务器外面。",
			[]string{"域名是不是还没解析到这台服务器？到域名商那里看 A 记录指对了没。",
				"云服务器的「安全组」放行 80/443 了吗？没放行的话外面进不来，屋里一切正常。",
				"还有一种：刚改过解析，你电脑或手机的 DNS 缓存还没过期，等十几分钟再试。"}
	}
}

// diagnoseSite 采集 + 判断，一次问诊的全过程。
func diagnoseSite(s Site) DiagResult {
	sigs := collectSignals(s)
	level, verdict, steps := judgeDiagnosis(s, sigs)
	up := detectUpstream(s)
	return DiagResult{
		SiteID: s.ID, SiteName: s.Name, Domain: s.Domain,
		DomainCN: domainDisplay(s.Domain),
		Level:    level, Verdict: verdict, Steps: steps, Signals: sigs,
		Upstream: &up,
	}
}

// apiSiteDiagnose 给一个站做一次问诊。
func apiSiteDiagnose(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := pathID(r, "id")
	var site *Site
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s := db.Sites[i]
			site = &s
			break
		}
	}
	if site == nil {
		failJSON(w, "站点不存在，刷新页面看看", 1)
		return
	}
	res := diagnoseSite(*site)
	res.Elapsed = int(time.Since(start).Milliseconds())
	db.logOp(sessionOf(r).Username, "排障问诊", site.Name)
	okJSON(w, res, "查完了")
}
