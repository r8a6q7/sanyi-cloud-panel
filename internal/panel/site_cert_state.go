package panel

// 网站列表里那一格「加密锁」到底显示什么。
//
// 以前这一格只看一件事：台账里这个站填了域名没有。没填就直接显示「没域名」，
// 后面查证书那段根本不跑。结果就是——https 明明配好了、浏览器地址栏也有小锁，
// 面板却装作没看见，只写一句「没域名」。从其他面板搬过来的站、别人帮忙配的站，
// 十有八九是这种：站能用、锁也有，面板不认。
//
// 现在反过来：先去读这个站真正发布到 nginx 的配置，看有没有 443、
// 引用的证书文件在不在、到期没有。配置里没有 443 才回落到老逻辑。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	reSSLListen = regexp.MustCompile(`(?m)^\s*listen\s+[^;\n]*\b443\b`)
	reSSLCert   = regexp.MustCompile(`(?m)^\s*ssl_certificate\s+([^;]+);`)
	reConfRoot  = regexp.MustCompile(`(?m)^\s*root\s+([^;]+);`)
)

// confCertPath 站点配置里写的证书文件路径（去掉引号）。没有就返回空。
func confCertPath(name string) (certPath string, has443 bool) {
	for _, p := range []string{
		systemNginxConf(name),                       // 面板发布的正式位置
		filepath.Join(nginxConfDir(), name+".conf"), // 面板数据目录里的原件
	} {
		b, err := os.ReadFile(p) // #nosec G304 -- 路径由受校验的站点名拼出
		if err != nil {
			continue
		}
		s := string(b)
		if !reSSLListen.MatchString(s) {
			continue
		}
		has443 = true
		if m := reSSLCert.FindStringSubmatch(s); len(m) == 2 {
			certPath = strings.Trim(strings.TrimSpace(m[1]), `"'`)
			if certPath != "" {
				return certPath, true
			}
		}
	}
	return "", has443
}

// ---- nginx -T 视角：配置写在哪儿都能认出来 ----
//
// 面板自己建的站，配置一定在 sanyi-<名字>.conf 里，上面那个函数就够了。
// 但从旧面板搬来的、别人手工加上 https 的站，配置可能叫别的名字、放在别的目录——
// 这时候只认文件名就会说"没加锁"，可浏览器明明有小锁。
// 所以再加一层：把 nginx 当前生效的完整配置读出来，按 server 块切，
// 谁的 server_name 对上这个站，它有没有 443、用的是哪张证书，一目了然。
// 结果缓存 60 秒：列表页一刷新就跑一次 nginx -T 太重，一分钟内复用。

type tlsBlock struct {
	file   string
	names  []string
	root   string
	has443 bool
	cert   string
}

var (
	tlsCacheMu   sync.Mutex
	tlsCacheAt   time.Time
	tlsCacheData []tlsBlock
)

func nginxTLSBlocks() []tlsBlock {
	tlsCacheMu.Lock()
	defer tlsCacheMu.Unlock()
	if !tlsCacheAt.IsZero() && time.Since(tlsCacheAt) < 60*time.Second {
		return tlsCacheData
	}
	out, code, err := runRoot("nginx", []string{"-T"}, nginxOpTimeout)
	if err != nil || code != 0 {
		// 读不到就返回空，调用方会回落到按文件名查，不会因此误报"没锁"
		return tlsCacheData
	}
	blocks := parseNginxTLSBlocks(out)
	tlsCacheData, tlsCacheAt = blocks, time.Now()
	return blocks
}

// parseNginxTLSBlocks 把 nginx -T 的输出切成 server 块。
// 只关心三件事：这个块从哪个文件来、它管哪些名字、它有没有开 443 用什么证书。
func parseNginxTLSBlocks(out string) []tlsBlock {
	var res []tlsBlock
	file := ""
	var cur *tlsBlock
	depth := 0
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# configuration file ") {
			p := strings.TrimSuffix(strings.TrimPrefix(t, "# configuration file "), ":")
			file = filepath.Base(p)
			continue
		}
		if t == "server {" || strings.HasPrefix(t, "server{") {
			cur = &tlsBlock{file: file}
			depth = 0
		}
		if cur == nil {
			continue
		}
		depth += strings.Count(t, "{") - strings.Count(t, "}")
		if m := btServerNameRe.FindStringSubmatch(t); len(m) >= 2 {
			cur.names = append(cur.names, strings.Fields(m[1])...)
		}
		if reSSLListen.MatchString(t) {
			cur.has443 = true
		}
		if m := reSSLCert.FindStringSubmatch(t); len(m) == 2 {
			cur.cert = strings.Trim(strings.TrimSpace(m[1]), `"'`)
		}
		if m := reConfRoot.FindStringSubmatch(t); len(m) == 2 {
			cur.root = strings.TrimSuffix(strings.Trim(strings.TrimSpace(m[1]), `"'`), "/")
		}
		if depth <= 0 && strings.Contains(t, "}") {
			res = append(res, *cur)
			cur = nil
		}
	}
	return res
}

// tlsForSite 在 nginx 当前配置里找这个站的 server 块。
// 三种认法，从准到松：面板自己的文件名 → 网站根目录对得上 → 台账域名对得上。
// 加"根目录"这一条是因为：没绑域名的站，配置里就是 server_name _，
// 光看名字永远对不上；可它的 root 一定是自己那个目录，一比对就出来了。
func tlsForSite(name, domain, rootPath string) (tlsBlock, bool) {
	want := strings.ToLower(strings.TrimSpace(domain))
	if ascii, err := domainToASCII(want); err == nil && ascii != "" {
		want = strings.ToLower(ascii)
	}
	own := systemNginxPrefix + name + ".conf"
	blocks := nginxTLSBlocks()
	root := strings.TrimSuffix(strings.TrimSpace(rootPath), "/")
	var byDomain, byRoot *tlsBlock
	for i := range blocks {
		b := blocks[i]
		if b.file == own && b.has443 {
			return b, true
		}
		if byRoot == nil && b.has443 && root != "" && b.root == root {
			bb := b
			byRoot = &bb
		}
		if want == "" || byDomain != nil {
			continue
		}
		for _, n := range b.names {
			if strings.EqualFold(strings.TrimSpace(n), want) {
				bb := b
				byDomain = &bb
				break
			}
		}
	}
	if byDomain != nil {
		return *byDomain, true
	}
	if byRoot != nil {
		return *byRoot, true
	}
	return tlsBlock{}, false
}

// siteCertState 网站列表这一格的最终答案。site 传进来是为了拿到名字和台账域名。
func siteCertState(site *Site) (state, text string) {
	if site == nil {
		return "none", "没加锁"
	}
	certPath, has443 := confCertPath(site.Name)
	if !has443 {
		// 面板自己的配置里没开 https。可能这个站的配置压根不在面板手里
		// （旧面板搬来的、别人手工配的），再去 nginx 当前生效的配置里找一遍。
		if b, found := tlsForSite(site.Name, site.Domain, site.RootPath); found && b.has443 {
			has443, certPath = true, b.cert
		}
	}
	if !has443 {
		// 真的没开 https：有域名就提示去申请，没域名就说没域名
		return siteCertBrief(site.Domain)
	}
	if certPath == "" {
		// 开了 443 却没写证书路径，nginx 起不来，这比"没加锁"严重
		return "broken", "配置缺证书"
	}
	if st, err := os.Stat(certPath); err != nil || st.IsDir() {
		// 证书文件没了：https 会直接挂，而且整机 nginx 重载都会失败
		return "broken", "证书文件丢了"
	}
	_, _, validTo, err := readCertMeta(certPath)
	if err != nil {
		// 文件在但不是能认的 PEM：至少说明"有锁"，别硬说到底哪天到期
		return "ok", "已装好"
	}
	t := certExpiryTime(validTo)
	if t.IsZero() {
		return "ok", "已装好"
	}
	now := time.Now()
	if now.After(t) {
		return "expired", "已过期"
	}
	days := int(t.Sub(now) / (24 * time.Hour))
	if days <= 14 {
		if days <= 0 {
			return "soon", "今天到期"
		}
		return "soon", "还剩 " + itoa(days) + " 天"
	}
	return "ok", "有效至 " + t.Format("01-02")
}
