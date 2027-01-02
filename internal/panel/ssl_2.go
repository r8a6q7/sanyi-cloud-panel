package panel

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ===== 原 ssl_dns.go =====
// dnsTxtRecord 一条要用户手动添加的 TXT 记录。
// Name 是 acme.sh 要的完整名（ASCII），NameCN 是给用户看的中文形态——
// 中文域名在 DNS 后台里显示的是「测试.王强.中国」，摆一串 xn-- 谁也认不出来。
type dnsTxtRecord struct {
	Name   string `json:"name"`
	NameCN string `json:"name_cn,omitempty"`
	Value  string `json:"value"`
}

// txtNameCN 把 _acme-challenge.测试.王强.中国 这种名字转成中文显示，
// 只转域名主体那一段，前缀原样留着。
func txtNameCN(name string) string {
	const prefix = "_acme-challenge."
	if strings.HasPrefix(strings.ToLower(name), prefix) {
		base := name[len(prefix):]
		return prefix + cnOr(base, base)
	}
	return cnOr(name, name)
}

var (
	acmeDNSNameRe = regexp.MustCompile(`(?m)^[^\n]*Domain:\s*'([^']+)'`)
	acmeDNSTxtRe  = regexp.MustCompile(`(?m)^[^\n]*TXT value:\s*'([^']+)'`)
)

// parseAcmeTXTRecords 从 acme.sh 输出里成对抠出"记录名 + 值"。
// acme.sh 的原文长这样（前面还带时间戳）：
//
//	Add the following TXT record:
//	Domain: '_acme-challenge.example.com'
//	TXT value: 'xxxxxxxx'
//
// 一张证书带两个名字时会打印两段，所以按顺序配对。
func parseAcmeTXTRecords(out string) []dnsTxtRecord {
	names := acmeDNSNameRe.FindAllStringSubmatch(out, -1)
	vals := acmeDNSTxtRe.FindAllStringSubmatch(out, -1)
	n := len(names)
	if len(vals) < n {
		n = len(vals)
	}
	recs := make([]dnsTxtRecord, 0, n)
	for i := 0; i < n; i++ {
		recs = append(recs, dnsTxtRecord{
			Name:   names[i][1],
			NameCN: txtNameCN(names[i][1]),
			Value:  vals[i][1],
		})
	}
	return recs
}

// acmeSaysIssued 判断这一次 acme.sh 是不是"不用验证就签好了"。
//
// 真机上撞到过：域名的授权在发证机构那边还没过期（以前签过），
// DNS-01 就会直接跳过验证把证书签出来，一条 TXT 记录都不打印。
// 这是好事——用户什么都不用加——但必须认得出来，否则会误报"没拿到记录"。
func acmeSaysIssued(out string) bool {
	s := strings.ToLower(out)
	return strings.Contains(s, "your cert is in") || strings.Contains(s, "cert success")
}

// acmeIssueSucceeded 判断一次 --issue --dns 到底成没成。
// 只看输出，不看退出码：手动 DNS 模式正常就是非零退出（它在等用户加记录）。
func acmeIssueSucceeded(out string) bool {
	return len(parseAcmeTXTRecords(out)) > 0 || acmeSaysIssued(out)
}

// acmeIssueDNS 只到"把要加的 TXT 记录要出来"这一步，正常不会签发。
// 少数情况下它会直接签完（见 acmeSaysIssued），所以返回里带了完整输出给上层判断。
//
// 必须带 --force：域名以前签过证书时，acme.sh 会说"域名/授权没变"直接跳过，
// 绕开手动 DNS 模式去走 80 端口验证——这条路本来就是为了 80 端口不通才走的，
// 一绕就等于白点。（真机上两次跑出来的结论，见 git 记录。）
func acmeIssueDNS(names []string) ([]dnsTxtRecord, string, error) {
	bin, err := ensureAcmeBin()
	if err != nil {
		return nil, "", err
	}
	args := []string{"--issue", "--dns"}
	for _, n := range names {
		args = append(args, "-d", n)
	}
	args = append(args,
		"--yes-I-know-dns-manual-mode-enough-go-ahead-please",
		"--keylength", acmeKeyType, "--server", "letsencrypt", "--force")
	out, code, runErr := acmeRun(bin, args, acmeIssueTimeout)
	// 关键：手动 DNS 模式**正常**就是以非零码退出——它在等用户去加记录，
	// 自己把这次当成"还没完"。所以先看输出里有没有记录，有记录就是成功，
	// 不能拿退出码当失败判据。（真机上踩过：记录明明打印出来了，面板却报
	// "80 端口验证没通过"，因为退出码是 1，错怪到别的地方去了。）
	recs := parseAcmeTXTRecords(out)
	if acmeIssueSucceeded(out) {
		return recs, out, nil
	}
	if runErr != nil && code != 0 {
		log.Printf("手动 TXT 模式要记录失败（%s，码 %d）：%s", strings.Join(names, ","), code, tailLogRaw(out))
		return nil, out, fmt.Errorf("%s", acmeHumanHint(out))
	}
	// 没有记录也没签成：把原始输出留日志，页面给一句能动的提示。
	log.Printf("手动 TXT 模式没解析出记录（%s）：%s", strings.Join(names, ","), tailLogRaw(out))
	return nil, out, fmt.Errorf("没拿到要加的 TXT 记录。再点一次试试；一直这样就把面板日志发给我们")
}

// acmeRenewDNS 用户加完记录之后的第二步：让 acme.sh 真去验证并签发。
func acmeRenewDNS(domain string) (string, error) {
	bin, err := ensureAcmeBin()
	if err != nil {
		return "", err
	}
	args := []string{"--renew", "--dns", "-d", domain, "--ecc",
		"--yes-I-know-dns-manual-mode-enough-go-ahead-please"}
	out, code, runErr := acmeRun(bin, args, acmeIssueTimeout)
	if runErr != nil && code != 0 {
		// 同上的坑：看到证书已经落地就算成，别被退出码骗了
		if acmeSaysIssued(out) {
			return out, nil
		}
		log.Printf("手动 TXT 模式续签失败（%s，码 %d）：%s", domain, code, tailLogRaw(out))
		return out, fmt.Errorf("%s", acmeHumanHint(out))
	}
	return out, nil
}

// installCertFilesFor 把 acme.sh 已经签好的证书装到面板统一管理的路径并读回信息。
// 普通申请和 TXT 验证两条路共用，避免两边读证书的细节走岔。
func installCertFilesFor(domain string, names []string) (*SSLCert, error) {
	bin, err := ensureAcmeBin()
	if err != nil {
		return nil, err
	}
	dir := sslDirFor(domain)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("证书目录建不起来：%s", dir)
	}
	fullchain := filepath.Join(dir, "fullchain.pem")
	key := filepath.Join(dir, "key.pem")
	installArgs := []string{"--install-cert", "-d", domain, "--ecc",
		"--fullchain-file", fullchain, "--key-file", key}
	if out, _, err := acmeRun(bin, installArgs, acmeOtherTimeout); err != nil {
		return nil, fmt.Errorf("证书文件没装上：%s", acmeHumanHint(out))
	}
	issuer, validFrom, validTo, err := readCertMeta(fullchain)
	if err != nil {
		return nil, fmt.Errorf("证书读不出来：%s", err)
	}
	return &SSLCert{
		Domain:    domain,
		Domains:   certSANOrNames(fullchain, names),
		Issuer:    issuer,
		ValidFrom: validFrom,
		ValidTo:   validTo,
		Status:    certStatusByExpiry(validTo),
		CertPath:  fullchain,
		KeyPath:   key,
		Remark:    "acme.sh 手动 DNS 验证",
		CreatedAt: now(),
	}, nil
}

// ---------- 记录到底生效没有 ----------

// dnsTXTLookup 查一条 TXT 记录。做成变量是为了测试里换替身——
// 单测不能真去敲公网 DNS，那既慢又不稳，还会因为网络不通误报。
var dnsTXTLookup = func(name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupTXT(ctx, name)
}

// dnsTxtCheck 一条记录的检查结果。
type dnsTxtCheck struct {
	Name   string `json:"name"`
	NameCN string `json:"name_cn,omitempty"`
	Value  string `json:"value"`
	Found  bool   `json:"found"` // 查到了、而且值跟我们要的一模一样
	Seen   int    `json:"seen"`  // 这个记录名下现在有几条 TXT（多条很常见，所以只认值）
	Err    string `json:"err,omitempty"`
}

// normTXT 比较前统一一下：去空白、去两头引号、转小写。
// 服务商后台粘值的时候经常连引号一起带上，不加这一步会冤枉用户"没加对"。
func normTXT(v string) string {
	v = strings.TrimSpace(v)
	v = strings.Trim(v, `"`)
	v = strings.Trim(v, "'")
	return strings.ToLower(strings.TrimSpace(v))
}

// checkDNSRecords 逐条去公网查。只做"告诉用户现在生效没有"，
// 判断能不能签发还是交给 acme.sh——我们查到的缓存/线路未必跟发证机构一致。
func checkDNSRecords(recs []dnsTxtRecord) (out []dnsTxtCheck, allOK bool) {
	allOK = len(recs) > 0
	for _, r := range recs {
		c := dnsTxtCheck{Name: r.Name, NameCN: r.NameCN, Value: r.Value}
		vals, err := dnsTXTLookup(r.Name)
		if err != nil {
			c.Err = dnsLookupErrHint(err)
			allOK = false
			out = append(out, c)
			continue
		}
		c.Seen = len(vals)
		want := normTXT(r.Value)
		for _, v := range vals {
			if normTXT(v) == want {
				c.Found = true
				break
			}
		}
		if !c.Found {
			allOK = false
		}
		out = append(out, c)
	}
	return out, allOK
}

// dnsLookupErrHint 把 DNS 查询的报错翻成一句人话，别把 Go 的原文甩给用户。
func dnsLookupErrHint(err error) string {
	e := strings.ToLower(err.Error())
	switch {
	case strings.Contains(e, "no such host"), strings.Contains(e, "nxdomain"), strings.Contains(e, "not found"):
		return "这个名字现在还查不到任何记录（多半是刚加、还没生效）。等一两分钟再查"
	case strings.Contains(e, "timeout"), strings.Contains(e, "deadline"), strings.Contains(e, "i/o"):
		return "查 DNS 超时了。这台机器可能连不上外面的 DNS，稍后再点一次；要是老这样，就在自己电脑上用 nslookup 查一下"
	default:
		return "这次没查动（" + err.Error() + "）。稍后再点一次"
	}
}

// ---------- 状态机上的两个动作 ----------

// waitDNS 进入"等你加记录"状态：没在跑，是有事要用户干。
func (b *sslJobState) waitDNS(records []dnsTxtRecord) {
	b.mu.Lock()
	b.phase = "dns"
	b.dnsRecords = records
	b.running = false
	b.step = 2
	b.stage = "在等你加 TXT 记录"
	if len(b.steps) >= 2 {
		b.steps[1].State = stepRun
		b.steps[1].Note = "等你去域名后台加一条 TXT 记录，加完点「加好了，继续」"
		if b.steps[1].At == "" {
			b.steps[1].At = now()
		}
	}
	b.mu.Unlock()
	b.persist()
}

// resumeDNS 用户点了"加好了，继续"：重新进入运行态，接着往下走。
func (b *sslJobState) resumeDNS() {
	b.mu.Lock()
	b.running = true
	b.phase = "dns"
	b.stage = "正在验证 TXT 记录并签发"
	// 上一轮失败把第 2 步标红了，这一轮重新点起来就得灭掉，
	// 否则页面显示"正在验证"同时挂着个红叉，自己跟自己打架
	if len(b.steps) >= 2 {
		b.steps[1].State = stepRun
		b.steps[1].Note = "正在让发证机构去查这条记录"
	}
	b.mu.Unlock()
	b.persist()
}

// clearPhase 证书装好或最终失败时，把 TXT 提示收掉，别让页面一直挂着记录。
func (b *sslJobState) clearPhase() {
	b.mu.Lock()
	b.phase = ""
	b.dnsRecords = nil
	b.mu.Unlock()
	b.persist()
}

// dnsPending 给"加好了，继续"接口用：现在等的是哪个域名、处于哪一步、有没有在跑。
func (b *sslJobState) dnsPending() (domain, phase string, running bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.domain, b.phase, b.running
}

// currentDomain 给"已经有一个在跑"的提示文案用。
func (b *sslJobState) currentDomain() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.domain
}

// ---------- 两个后台任务 ----------

// runSSLApplyDNS 第一阶段：查解析（只记录）+ 把 TXT 记录要出来。
func runSSLApplyDNS(domain string, names []string, email, user string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("TXT 模式申请证书 panic（%s）: %v", domain, r)
			sslJob.failWith(domain, "申请证书出了内部错误，已自动停下，看面板日志排查")
		}
	}()
	if len(names) == 0 {
		names = []string{domain}
	}
	sslJob.mu.Lock()
	sslJob.names = names
	sslJob.email = email
	sslJob.mu.Unlock()

	sslJob.setStep(1, "正在查域名解析（这条路靠 TXT 记录，不靠 80 端口）")
	sslJob.markStep(1, stepOK, sslCheckDNS(domain))

	sslJob.setStep(2, "正在向 Let's Encrypt 要一条 TXT 记录")
	recs, out, err := acmeIssueDNS(names)
	if err != nil {
		storeMu.Lock()
		db.logOp(user, "TXT 模式申请证书失败", domain)
		storeMu.Unlock()
		sslJob.failWith(domain, err.Error())
		return
	}
	if len(recs) == 0 {
		// 发证机构那边这个域名的授权还没过期，直接签完了，用户什么都不用加。
		// 这是最好的结果，别反过来报"没拿到记录"。
		if acmeSaysIssued(out) {
			sslJob.markStep(2, stepOK, "发证机构认得这个域名，不用加记录就签了")
			sslJob.setStep(3, "证书拿到了，正在装到面板并重发站点配置")
			cert, ierr := installCertFilesFor(domain, names)
			if ierr != nil {
				sslJob.failWith(domain, ierr.Error())
				return
			}
			sslJob.clearPhase()
			if cert.ValidTo != "" {
				sslJob.setExpiry(cert.ValidTo)
			}
			finishCertInstall(cert, domain, user)
			return
		}
		sslJob.failWith(domain, "没拿到要加的 TXT 记录，也没签成。再点一次试试；一直这样就把面板日志发给我们")
		return
	}
	sslJob.waitDNS(recs)
}

// runSSLApplyDNSFinish 第二阶段：用户加完记录后，真去验证并装证书。
func runSSLApplyDNSFinish(domain, user string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("TXT 模式续签 panic（%s）: %v", domain, r)
			sslJob.failWith(domain, "续签出了内部错误，已自动停下，看面板日志排查")
		}
	}()
	sslJob.mu.Lock()
	names := sslJob.names
	sslJob.mu.Unlock()
	if len(names) == 0 {
		names = []string{domain}
	}

	sslJob.setStep(2, "正在让 Let's Encrypt 去查那条 TXT 记录（刚加的记录要等一两分钟才生效）")
	if _, err := acmeRenewDNS(domain); err != nil {
		storeMu.Lock()
		db.logOp(user, "TXT 模式续签失败", domain)
		storeMu.Unlock()
		// 这里的文案不能借用 acmeHumanHint：它会说"去放行 80 端口"，
		// 而这条路本来就没走 80 端口，照着做只会白折腾。
		sslJob.markStep(2, stepFail, "没查到这条 TXT 记录")
		// 留在 dns 状态，用户改完还能再点一次，不用从头要记录
		sslJob.failWith(domain, "发证机构没查到那条 TXT 记录。两个常见原因：记录刚加、还没生效（等一两分钟）；或者主机记录、记录值填错了一个字符。改好再点一次「加好了，继续」；老是不过就回域名后台核对一遍")
		sslJob.mu.Lock()
		sslJob.phase = "dns-failed"
		sslJob.mu.Unlock()
		sslJob.persist()
		return
	}
	sslJob.markStep(2, stepOK, "TXT 记录验过了")

	sslJob.setStep(3, "证书拿到了，正在装到面板并重发站点配置")
	cert, err := installCertFilesFor(domain, names)
	if err != nil {
		sslJob.failWith(domain, err.Error())
		return
	}
	sslJob.clearPhase()
	if cert.ValidTo != "" {
		sslJob.setExpiry(cert.ValidTo)
	}
	finishCertInstall(cert, domain, user)
}

// ===== 原 ssl_domains.go =====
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

// ===== 原 ssl_dns_api.go =====
// sslDomainAndNames 从请求里取域名和要覆盖的名字，规矩跟普通申请完全一致：
// 认 site_id、认中文域名、单站点令牌不许越界。
func sslDomainAndNames(w http.ResponseWriter, r *http.Request, m map[string]any) (string, []string, bool) {
	domain := strings.TrimSpace(strVal(m, "domain"))
	if sid := intFromAny(m["site_id"], 0); sid > 0 && domain == "" {
		var site *Site
		for i := range db.Sites {
			if db.Sites[i].ID == sid {
				site = &db.Sites[i]
				break
			}
		}
		if site == nil {
			failJSON(w, "选的那个网站已经不在了，刷新页面重选一次", 1)
			return "", nil, false
		}
		if !canTouchSite(r, site) {
			failJSON(w, "这个网站不归你管，不能给它申请证书", 1)
			return "", nil, false
		}
		if strings.TrimSpace(site.Domain) == "" {
			failJSON(w, "这个网站还没绑域名。先去「网站」里给它绑个域名，再来申请证书", 1)
			return "", nil, false
		}
		domain = site.Domain
	}
	if domain == "" {
		failJSON(w, "域名不能为空", 1)
		return "", nil, false
	}
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		failJSON(w, "域名不合法："+domain, 1)
		return "", nil, false
	}
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		if bound == "" {
			failJSON(w, "绑定的站点已经不在了，这串令牌没法用", 1)
			return "", nil, false
		}
		if !strings.EqualFold(bound, domain) {
			failJSON(w, "这串令牌只能给它绑定的站点（"+bound+"）申请证书", 1)
			return "", nil, false
		}
	}
	withWWW := true
	if v, ok := m["with_www"]; ok {
		withWWW = boolFromAny(v, true)
	}
	names := certNames(domain, withWWW)
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		kept := []string{}
		for _, n := range names {
			if strings.EqualFold(n, bound) || strings.EqualFold(n, "www."+strings.ToLower(bound)) ||
				strings.EqualFold("www."+n, bound) {
				kept = append(kept, n)
			}
		}
		if len(kept) == 0 {
			kept = []string{domain}
		}
		names = kept
	}
	return domain, names, true
}

func apiSSLApplyDNS(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain, names, ok := sslDomainAndNames(w, r, m)
	if !ok {
		return
	}
	if !sslJob.begin(domain) {
		failJSON(w, "已经有一个证书在申请/续期了（"+sslJob.currentDomain()+"），等它完事再来", 1)
		return
	}
	email := strings.TrimSpace(strVal(m, "email"))
	user := sessionOf(r).Username
	go runSSLApplyDNS(domain, names, email, user)
	okJSON(w, map[string]any{"job": true, "domain": domain, "names": names},
		"正在跟 Let's Encrypt 要 TXT 记录，要回来我摆在页面上")
}

func apiSSLApplyDNSFinish(w http.ResponseWriter, r *http.Request) {
	domain, phase, running := sslJob.dnsPending()
	if domain == "" {
		failJSON(w, "现在没有在等 TXT 记录，先点一次「申请证书」", 1)
		return
	}
	if phase != "dns" && phase != "dns-failed" {
		failJSON(w, "这次申请不是 TXT 方式，等它自己跑完就行", 1)
		return
	}
	if running {
		failJSON(w, "正在验证，稍等一会儿看进度", 1)
		return
	}
	sslJob.resumeDNS()
	user := sessionOf(r).Username
	go runSSLApplyDNSFinish(domain, user)
	okJSON(w, map[string]any{"job": true, "domain": domain}, "开始验证 TXT 记录，通常十几秒到一分钟")
}

// dnsRecordsNow 抄一份"现在等的是哪几条记录"。没有记录时返回 nil。
func dnsRecordsNow() (string, string, []dnsTxtRecord) {
	sslJob.mu.Lock()
	defer sslJob.mu.Unlock()
	recs := make([]dnsTxtRecord, len(sslJob.dnsRecords))
	copy(recs, sslJob.dnsRecords)
	return sslJob.domain, sslJob.phase, recs
}

// apiSSLDNSCheck 让用户"加完先查一下生效没有"，别拿每小时只有 5 次的验证机会去盲试。
//
// 只回"我们这边查到什么"，不给结论性的"一定能过"：面板查的 DNS 跟发证机构走的
// 不一定同一条线，缓存也未必同步。真签发还是 acme.sh 说了算。
func apiSSLDNSCheck(w http.ResponseWriter, r *http.Request) {
	domain, phase, recs := dnsRecordsNow()
	if domain == "" || len(recs) == 0 {
		failJSON(w, "现在没有在等 TXT 记录。先点一次「申请免费证书」（或「换个方式签」）再查", 1)
		return
	}
	if phase != "dns" && phase != "dns-failed" {
		failJSON(w, "这次申请不是 TXT 方式，不用加记录；看上面的进度就行", 1)
		return
	}
	checks, allOK := checkDNSRecords(recs)
	msg := "两条记录都查到了，可以点「加好了，继续」"
	if !allOK {
		msg = "还没全查到。刚加完一般要等一两分钟，稍等再点一次「查一下生效了没」"
	}
	if len(checks) == 1 && allOK {
		msg = "记录查到了，可以点「加好了，继续」"
	}
	okJSON(w, map[string]any{
		"domain":       domain,
		"domain_cn":    cnOr(domain, domain),
		"phase":        phase,
		"records":      checks,
		"all_ok":       allOK,
		"checked_at":   now(),
		"msg":          msg,
		"acme_hint_zh": "面板查到不等于发证机构一定看得到，真要签发还是点「加好了，继续」",
	}, "")
}
