package panel

// 手动 TXT 验证（DNS-01）：80 端口从外面连不进来时，这是唯一还能签下证书的路。
//
// 为什么是"手动"：要自动加 TXT，得让面板拿着用户在阿里云/腾讯云的 API 密钥，
// 那等于把整个域名管理权限交出去——面板的口径一直是不存第三方密钥。所以改成
// 把 acme.sh 要的那条 TXT 记录原样摆出来，用户自己去域名后台加，加完点继续。
//
// 这条路的两个阶段：
//  1. 要记录：acme.sh --issue --dns ... 会停下并打印 Domain / TXT value；
//  2. 续签：acme.sh --renew --dns ... 真去让 Let's Encrypt 查那条记录。
//
// 用户最常撞的坑是"记录刚加就去点继续"，那时 DNS 还没传播，验证必然失败。
// 所以失败时要明说"再等两分钟重试"，别让他以为加错了。

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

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
		log.Printf("手动 TXT 模式要记录失败（%s，码 %d）：%s", strings.Join(names, ","), code, tailLog(out))
		return nil, out, fmt.Errorf("%s", acmeHumanHint(out))
	}
	// 没有记录也没签成：把原始输出留日志，页面给一句能动的提示。
	log.Printf("手动 TXT 模式没解析出记录（%s）：%s", strings.Join(names, ","), tailLog(out))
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
		log.Printf("手动 TXT 模式续签失败（%s，码 %d）：%s", domain, code, tailLog(out))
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
