package panel

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ---------- 申请证书时，哪些域名真的能签 ----------
//
// 背景：以前申请证书的"给哪个网站申请"下拉，只从台账里读站点绑定的域名。
// 可实际用的人多半是这么来的：旧面板搬过来的站、或者手动传了个网站包，
// 面板台账里 domain 是空的，但 nginx 里 server_name 明明写着域名，
// DNS 也早解析到这台机器了。这时下拉里空空如也，只能自己手敲域名——
// 敲错一个字母，等十分钟才知道没签成。
//
// 所以这里换个思路：不问你台账里记了什么，而是去问两个地方——
// 一是面板自己生成的 nginx 配置，二是这台机器上其他 nginx 配置目录
// （旧面板的 vhost 那些）。把里面的 server_name 全捞出来，
// 再一个个查 DNS，看它现在是不是指向本机公网 IP。
// 指向本机的排在最前面并打勾，剩下的也列出来但标明"指向别处"。

// 除了面板自己的 nginx 目录，再顺手看看这几个地方——
// 旧面板接管来的站、系统自带的 nginx，域名都写在里头。
var extraConfDirs = []string{
	"/www/server/panel/vhost/nginx",
	"/etc/nginx/conf.d",
	"/etc/nginx/sites-enabled",
}

var (
	pubIPCached   string
	pubIPCachedAt time.Time
	pubIPMu       sync.Mutex
)

// cachedPublicIP 本机公网 IP。查一次要连外网（最多三秒），
// 页面一开就等着它不合适，所以记十分钟。
func cachedPublicIP() string {
	pubIPMu.Lock()
	defer pubIPMu.Unlock()
	if pubIPCached != "" && time.Since(pubIPCachedAt) < 10*time.Minute {
		return pubIPCached
	}
	ip := publicIP()
	if net.ParseIP(strings.TrimSpace(ip)) != nil {
		pubIPCached = strings.TrimSpace(ip)
		pubIPCachedAt = time.Now()
	}
	return pubIPCached
}

// serverNameUsable server_name 里能当域名用的那一部分。
// `_`、`*`、正则（~开头）、IP、带端口的，都不是能给证书用的名字。
func serverNameUsable(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "_" || strings.HasPrefix(s, "~") {
		return ""
	}
	if strings.ContainsAny(s, "*$") {
		return ""
	}
	// 去掉 :8080 这种端口尾巴
	if i := strings.Index(s, ":"); i > 0 {
		s = s[:i]
	}
	if net.ParseIP(s) != nil {
		return ""
	}
	// nginx 里可能写着中文域名，证书只认 ASCII
	if ascii, err := domainToASCII(s); err == nil && ascii != "" {
		s = strings.ToLower(ascii)
	}
	if !validDomain(s) {
		return ""
	}
	// 保留域名（.invalid / .local / .internal）是面板和系统自己用的占位，
	// 拿它申请证书永远签不下来，只会让下拉框多一行看不懂的东西。
	for _, suf := range []string{".invalid", ".local", ".localhost", ".internal", ".test"} {
		if strings.HasSuffix(s, suf) {
			return ""
		}
	}
	return s
}

// collectConfDomains 从各处 nginx 配置里捞 server_name。
// 返回 域名 -> 来自哪个文件（方便排查"这域名哪冒出来的"）。
func collectConfDomains() map[string]string {
	out := map[string]string{}
	dirs := append([]string{nginxConfDir()}, extraConfDirs...)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
				continue
			}
			// 单个配置文件不大，超过 256KB 的当异常跳过，别把内存吃了
			info, ierr := e.Info()
			if ierr != nil || info.Size() > 256<<10 {
				continue
			}
			b, rerr := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 -- 只读固定目录下的 .conf
			if rerr != nil {
				continue
			}
			for _, m := range btServerNameRe.FindAllStringSubmatch(string(b), -1) {
				if len(m) < 2 {
					continue
				}
				for _, one := range strings.Fields(m[1]) {
					if d := serverNameUsable(one); d != "" {
						if _, seen := out[d]; !seen {
							out[d] = e.Name()
						}
					}
				}
			}
		}
	}
	// 文件扫出来的漏网之鱼，用 nginx 自己吐的配置补齐
	for d, f := range collectNginxLiveDomains() {
		if _, ok := out[d]; !ok {
			out[d] = f
		}
	}
	return out
}

// collectNginxLiveDomains 直接问 nginx 自己：把当前生效的完整配置打出来（nginx -T），
// 里面每一段前面都标着 "# configuration file /路径:"，那就是这个 server 块从哪个文件来的。
//
// 为什么要多这一道：光去猜"配置放在哪个目录"，总会漏——旧面板的、老版本装在别处的、
// 面板换过数据目录的、有人手写进 nginx.conf 的，都扫不着。可只要你 nginx 里真有这个站，
// nginx -T 就一定能吐出来。用户反映"下拉框里没有明明在跑的域名"，根子就在这。
func collectNginxLiveDomains() map[string]string {
	out, code, err := runRoot("nginx", []string{"-T"}, nginxOpTimeout)
	if err != nil || code != 0 || out == "" {
		return nil
	}
	return parseNginxT(out)
}

// parseNginxT 从 nginx -T 的输出里抠 server_name。
// 输出是"文件头 + 配置正文"交替的长文本，一段一段切。
func parseNginxT(out string) map[string]string {
	res := map[string]string{}
	cur := "系统 nginx"
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# configuration file ") {
			p := strings.TrimSuffix(strings.TrimPrefix(t, "# configuration file "), ":")
			cur = filepath.Base(p)
			continue
		}
		m := btServerNameRe.FindStringSubmatch(t)
		if len(m) < 2 {
			continue
		}
		for _, one := range strings.Fields(m[1]) {
			if d := serverNameUsable(one); d != "" {
				if _, seen := res[d]; !seen {
					res[d] = cur
				}
			}
		}
	}
	return res
}

// resolveOnce 查一个域名现在解析到哪些 IP。
//
// 三种情况必须分开，以前一律当成"还没解析"，等于替用户下了个错的结论：
//   - 查到记录 → ips，err 为 nil
//   - 域名确实没有 A 记录（NXDOMAIN 之类）→ nil，err 为 nil
//   - 查不动（超时、DNS 不通、被劫持）→ nil，err 非 nil
func resolveOnce(domain string, timeout time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, domain)
	if err != nil {
		var de *net.DNSError
		if errors.As(err, &de) && (de.IsNotFound || de.IsTemporary && de.Err == "no such host") {
			return nil, nil
		}
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	ips := make([]string, 0, len(addrs))
	for _, a := range addrs {
		s := a.IP.String()
		if !seen[s] {
			seen[s] = true
			ips = append(ips, s)
		}
	}
	return ips, nil
}

// domainPointsToMe 域名解析结果里有没有本机公网 IP。
func domainPointsToMe(ips []string, myIP string) bool {
	if myIP == "" {
		return false
	}
	for _, ip := range ips {
		if strings.TrimSpace(ip) == myIP {
			return true
		}
	}
	return false
}

// apiSSLDomains 申请证书用的域名候选池。
//
//	GET /api/ssl/domains            候选列表（站点绑定的 + nginx 里写着的）
//	GET /api/ssl/domains?domain=x   只查这一个，手填域名时用来当场校验
func apiSSLDomains(w http.ResponseWriter, r *http.Request) {
	myIP := cachedPublicIP()

	// 单个域名当场校验：用户手敲完域名，先告诉他"这个现在指向别的机器"，
	// 别让人白等十分钟。
	if one := strings.TrimSpace(r.URL.Query().Get("domain")); one != "" {
		d := one
		if ascii, err := domainToASCII(d); err == nil && ascii != "" {
			d = strings.ToLower(ascii)
		}
		if !validDomain(d) {
			failJSON(w, "域名不合法："+one, 1)
			return
		}
		ips, rerr := resolveOnce(d, 3*time.Second)
		okJSON(w, map[string]any{
			"local_ip":  myIP,
			"domain":    d,
			"ips":       ips,
			"points_me": domainPointsToMe(ips, myIP),
			"dns":       dnsState(ips, rerr, domainPointsToMe(ips, myIP)),
		}, "")
		return
	}

	// 候选池：台账里绑了域名的站 + nginx 配置里的 server_name
	type cand struct {
		Domain   string
		FromSite string
		SiteID   int
	}
	cands := map[string]*cand{}
	order := []string{}
	add := func(d, from string, sid int) {
		if d == "" {
			return
		}
		key := strings.ToLower(d)
		if c, exists := cands[key]; exists {
			// 台账里的信息比配置文件准，优先留台账的
			if sid > 0 && c.SiteID == 0 {
				c.SiteID, c.FromSite = sid, from
			}
			return
		}
		cands[key] = &cand{Domain: key, FromSite: from, SiteID: sid}
		order = append(order, key)
	}

	for i := range db.Sites {
		s := &db.Sites[i]
		d := strings.TrimSpace(s.Domain)
		if d == "" {
			continue
		}
		if ascii, err := domainToASCII(d); err == nil && ascii != "" {
			d = strings.ToLower(ascii)
		}
		add(d, s.Name, s.ID)
	}
	conf := collectConfDomains()

	// 一个站常常是 main.com 和 www.main.com 两个名字都解析到本机。
	// 以前只把台账里填的那一个摆出来，用户就会问"我解析了两个，怎么只有一个"。
	// 只要另一个名字在 nginx 里真有，就单独列一条——两条各自显示解析状态，
	// 哪个指对了、哪个还指着别人的机器，一眼就分得清。
	for i := range db.Sites {
		d := strings.ToLower(strings.TrimSpace(db.Sites[i].Domain))
		if d == "" {
			continue
		}
		pair := "www." + d
		if strings.HasPrefix(d, "www.") {
			pair = strings.TrimPrefix(d, "www.")
		}
		if pair == "" || cands[pair] != nil {
			continue
		}
		if file, ok := conf[pair]; ok {
			add(pair, "nginx："+file, 0)
		}
	}

	for d, file := range conf {
		// sanyi-xxx.conf 是面板发布到系统 nginx 的站点配置。台账里还有 xxx 这个站，
		// 它就是活的；台账里找不到，就是上一版留下的孤儿（重装面板、删了站但配置没删干净），
		// 它引用的证书和目录多半都没了，签了也装不上去——别往下拉框里塞。
		if strings.HasPrefix(file, "sanyi-") {
			name := strings.TrimSuffix(strings.TrimPrefix(file, "sanyi-"), ".conf")
			if !siteExistsByName(name) {
				continue
			}
		}
		add(d, "nginx："+file, 0)
	}

	// 并发查 DNS：一份份排队查，二十个域名能等半分钟
	items := make([]map[string]any, 0, len(order))
	type res struct {
		idx int
		ips []string
		err error
	}
	ch := make(chan res, len(order))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, d := range order {
		wg.Add(1)
		go func(i int, d string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ips, rerr := resolveOnce(d, 2500*time.Millisecond)
			ch <- res{idx: i, ips: ips, err: rerr}
		}(i, d)
	}
	wg.Wait()
	close(ch)
	type dnsRes struct {
		ips []string
		err error
	}
	byDomain := make(map[string]dnsRes, len(order))
	for rr := range ch {
		byDomain[order[rr.idx]] = dnsRes{ips: rr.ips, err: rr.err}
	}

	for _, d := range order {
		c := cands[d]
		rr := byDomain[d]
		ips := rr.ips
		cn := domainDisplay(d)
		state := "未解析"
		if len(ips) > 0 {
			state = strings.Join(ips, ",")
		}
		items = append(items, map[string]any{
			"domain":    d,
			"domain_cn": cn,
			"ips":       ips,
			"points_me": domainPointsToMe(ips, myIP),
			"dns":       dnsState(ips, rr.err, domainPointsToMe(ips, myIP)),
			"from":      c.FromSite,
			"site_id":   c.SiteID,
			"dns_state": state,
		})
	}
	// 指向本机的排前面——下拉框第一眼就该看到能直接用的
	rank := func(m map[string]any) int {
		if m["points_me"] == true {
			return 0
		}
		if m["site_id"].(int) > 0 {
			return 1
		}
		return 2
	}
	for i := 1; i < len(items); i++ { // 候选一般就几个，插入排序够用
		for j := i; j > 0 && rank(items[j]) < rank(items[j-1]); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
	okJSON(w, map[string]any{"local_ip": myIP, "items": items}, "")
}

// dnsState 给前端一句话用的档位：指本机 / 指别处 / 没记录 / 查不动。
func dnsState(ips []string, err error, pointsMe bool) string {
	if pointsMe {
		return "point"
	}
	if err != nil {
		return "error"
	}
	if len(ips) == 0 {
		return "none"
	}
	return "other"
}

// siteExistsByName 台账里有没有这个站点。用来分辨"活的站点配置"和"上一版留下的孤儿"。
func siteExistsByName(name string) bool {
	for i := range db.Sites {
		if strings.EqualFold(db.Sites[i].Name, name) {
			return true
		}
	}
	return false
}
