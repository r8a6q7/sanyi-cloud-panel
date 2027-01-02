package panel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 acme_test.go =====
func bigSerial(t *testing.T) *big.Int {
	t.Helper()
	s, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func pkixName(cn string) pkix.Name { return pkix.Name{CommonName: cn} }

func TestValidDomain(t *testing.T) {
	good := []string{"example.com", "www.example.com", "a-b.c.example.org", "x.io"}
	bad := []string{"", "bad domain", "a;rm -rf /", "1.2.3.4", "example..com",
		"no_tld", "exa mple.com", "example.123", strings.Repeat("a", 250) + ".com"}
	for _, d := range good {
		if !validDomain(d) {
			t.Errorf("合法域名被拒: %q", d)
		}
	}
	for _, d := range bad {
		if validDomain(d) {
			t.Errorf("非法域名通过: %q", d)
		}
	}
}

func TestAcmeHumanHint(t *testing.T) {
	cases := map[string]string{
		"Verify error: Connection refused": "80 端口验证没通过",
		// NXDOMAIN 是"这个域名根本查不到"，不能再说成"A 记录没指对"，否则用户白折腾解析
		"NXDOMAIN looking up AAAA":                               "查不到",
		"no valid IP addresses found for a.example":              "解析还没指过来",
		`"type":"urn:ietf:params:acme:error:rejectedIdentifier"`: "不认这个域名",
		"too many rate limit":                                    "限流",
		"some unknown weird error":                               "证书没申请成功",
	}
	for in, want := range cases {
		if got := acmeHumanHint(in); !strings.Contains(got, want) {
			t.Errorf("输入 %q 期望包含 %q，实际 %q", in, want, got)
		}
	}
}

// TestReadCertMeta 用真实生成的 x509 证书验证解析路径，等同签发成功后的读取环节。
func TestReadCertMeta(t *testing.T) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nb := time.Now().Add(-time.Hour).UTC()
	na := time.Now().Add(90 * 24 * time.Hour).UTC()
	tmpl := x509.Certificate{
		SerialNumber: bigSerial(t),
		Subject:      pkixName("测试签发机构"),
		Issuer:       pkixName("测试签发机构"),
		NotBefore:    nb,
		NotAfter:     na,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fullchain.pem")
	pemBlock := &pem.Block{Type: "CERTIFICATE", Bytes: der}
	if err := os.WriteFile(path, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	issuer, vf, vt, err := readCertMeta(path)
	if err != nil {
		t.Fatal(err)
	}
	if issuer != "测试签发机构" {
		t.Errorf("签发机构不对: %q", issuer)
	}
	// readCertMeta 换成本机时区再格式化；比对也要走本地时区，
	// 否则本地 0 点到 8 点之间跑（UTC 还在前一天）会假报失败。
	if !strings.Contains(vf, nb.Local().Format("2006-01-02")) || !strings.Contains(vt, na.Local().Format("2006-01-02")) {
		t.Errorf("有效期不对: %q 至 %q", vf, vt)
	}
	if got := certStatusByExpiry(vt); got != "valid" {
		t.Errorf("状态应为 valid，实际 %q", got)
	}
}

// 面板是 systemd 拉起来的，环境里可能没有 HOME。acme.sh 的安装脚本用
// "$HOME/.acme.sh"，HOME 空着就装到根目录 "/.acme.sh"，脚本自己还说成功，
// 面板按 /root 去找找不到，用户只看到"安装失败"。真机上撞过这一次。
func TestAcmeInstallCmdSetsHome(t *testing.T) {
	if !strings.Contains(acmeInstallCmd, "export HOME=") {
		t.Fatalf("安装命令必须显式给 HOME，现在是：%s", acmeInstallCmd)
	}
	if !strings.Contains(acmeInstallCmd, "get.acme.sh") {
		t.Fatalf("安装命令得还是官方那个脚本：%s", acmeInstallCmd)
	}
}

// 装歪在 "/.acme.sh" 的机器也要能认出来，不然只能手删重装。
func TestAcmeCandidatesIncludeRootDotAcme(t *testing.T) {
	found := false
	for _, c := range acmeCandidates() {
		if c == "/.acme.sh/acme.sh" {
			found = true
		}
	}
	if !found {
		t.Fatalf("候选里少了 /.acme.sh/acme.sh，装歪的机器认不出来：%v", acmeCandidates())
	}
	// 正规位置排在最前面：修好 HOME 之后新装的那份要优先被用上
	if got := acmeCandidates()[0]; got != "/root/.acme.sh/acme.sh" {
		t.Fatalf("第一个候选应该是 /root 下那份，现在是 %s", got)
	}
}

// 每次调 acme.sh 都要带固定 HOME / LE_WORKING_DIR，不能靠继承来的环境。
func TestAcmeEnvPinsHome(t *testing.T) {
	env := acmeEnv()
	var hasHome, hasWork bool
	for _, e := range env {
		if e == "HOME=/root" {
			hasHome = true
		}
		if e == "LE_WORKING_DIR=/root/.acme.sh" {
			hasWork = true
		}
	}
	if !hasHome || !hasWork {
		t.Fatalf("acme.sh 的环境没钉死，证书会存到 /.acme.sh 去：%v", env[len(env)-4:])
	}
}

// 旧版装歪时留下的续期任务必须被换掉，否则它每 6 小时跑一个不存在的脚本，
// 不报错、没人知道，九十天后证书过期网站打不开。
func TestRewriteAcmeCronReplacesStale(t *testing.T) {
	bin := "/root/.acme.sh/acme.sh"
	stale := "39 4,10,16,22 * * * \"/.acme.sh\"/acme.sh --cron --home \"/.acme.sh\" > /dev/null\n" +
		"0 3 * * * /usr/bin/backup.sh\n"
	got, changed := rewriteAcmeCron(stale, bin)
	if !changed {
		t.Fatal("指向 /.acme.sh 的旧任务没被换掉")
	}
	if strings.Contains(got, "/.acme.sh") && !strings.Contains(got, "/root/.acme.sh") {
		t.Fatalf("还留着错误路径：%s", got)
	}
	if !strings.Contains(got, "/root/.acme.sh/acme.sh") {
		t.Fatalf("没写进正确的续期任务：%s", got)
	}
	if !strings.Contains(got, "/usr/bin/backup.sh") {
		t.Fatalf("别人的定时任务被误删了：%s", got)
	}
}

// 已经正确的时候别乱动。
func TestRewriteAcmeCronIdempotent(t *testing.T) {
	bin := "/root/.acme.sh/acme.sh"
	cur := acmeCronLine(bin) + "\n"
	got, changed := rewriteAcmeCron(cur, bin)
	if changed {
		t.Fatalf("本来是好的却说要改：%s", got)
	}
	if strings.Count(got, "--cron") != 1 {
		t.Fatalf("续期任务重复了：%s", got)
	}
}

// 重复的续期任务要去重，只留一条。
func TestRewriteAcmeCronDedup(t *testing.T) {
	bin := "/root/.acme.sh/acme.sh"
	line := acmeCronLine(bin)
	got, changed := rewriteAcmeCron(line+"\n"+line+"\n", bin)
	if !changed || strings.Count(got, "--cron") != 1 {
		t.Fatalf("重复的没去干净：%s", got)
	}
}

// acme.sh 在"还没到续期时间"时会打一句话并以非零码退出。这不是失败，
// 早先面板把它当签发失败，让用户去查安全组和域名解析，白折腾一圈。
func TestAcmeSaysSkip(t *testing.T) {
	yes := []string{
		`[Wed Dec 16 05:16:35 PM CST 2026] Skipping. Next renewal time is: 2027-02-14T17:15:16Z`,
		`Skip, Next renewal time is: 2027-02-14T17:15:16Z`,
		`Next renewal time is: 2027-02-14T17:15:16Z`,
	}
	for _, s := range yes {
		if !acmeSaysSkip(s) {
			t.Fatalf("该认成跳过却没认出来：%s", s)
		}
	}
	no := []string{
		`Verify error: Invalid response from http://example.com/.well-known/acme-challenge/xxx`,
		`Problem binding to port 80: Could not bind to IPv4`,
		``,
	}
	for _, s := range no {
		if acmeSaysSkip(s) {
			t.Fatalf("真失败被当成了跳过：%s", s)
		}
	}
}

// "谁签的"那一列要给人看得懂的名字。Let's Encrypt 的中间证书 CN 是随机代号
// （YE1/YE2/E5…），直接摆上去用户只看到一个代号，不知道是不是正经机构。
func TestIssuerFriendly(t *testing.T) {
	cases := []struct {
		name pkix.Name
		want string
	}{
		{pkix.Name{CommonName: "YE2", Organization: []string{"Let's Encrypt"}}, "Let's Encrypt（免费）"},
		{pkix.Name{CommonName: "R11", Organization: []string{"Let's Encrypt"}}, "Let's Encrypt（免费）"},
		{pkix.Name{CommonName: "ZeroSSL RSA Domain Secure Site CA", Organization: []string{"ZeroSSL"}}, "ZeroSSL（免费）"},
		{pkix.Name{CommonName: "DigiCert Global G2 TLS RSA SHA256 2020 CA1", Organization: []string{"DigiCert Inc"}}, "DigiCert Inc"},
		{pkix.Name{CommonName: "Some CA"}, "Some CA"},
		{pkix.Name{}, "（没读到）"},
	}
	for _, c := range cases {
		if got := issuerFriendly(c.name); got != c.want {
			t.Errorf("%v => %q，想要 %q", c.name, got, c.want)
		}
	}
}

// 证书里是 UTC，给人看要换成本机时区，不然显示的时间比实际差 8 小时。
func TestReadCertMetaUsesLocalTime(t *testing.T) {
	// 造一张自签证书，已知 UTC 时间
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Skip("生成密钥失败，跳过")
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test.example"},
		NotBefore:    time.Date(2026, 12, 16, 8, 25, 34, 0, time.UTC),
		NotAfter:     time.Date(2027, 3, 16, 8, 25, 33, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Skip("生成证书失败，跳过")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "c.pem")
	f, _ := os.Create(p)
	_ = pem.Encode(f, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	f.Close()
	_, vf, vt, err := readCertMeta(p)
	if err != nil {
		t.Fatal(err)
	}
	wantFrom := time.Date(2026, 12, 16, 8, 25, 34, 0, time.UTC).Local().Format("2006-01-02 15:04:05")
	wantTo := time.Date(2027, 3, 16, 8, 25, 33, 0, time.UTC).Local().Format("2006-01-02 15:04:05")
	if vf != wantFrom || vt != wantTo {
		t.Fatalf("时间没换成本机时区：%s / %s，想要 %s / %s", vf, vt, wantFrom, wantTo)
	}
}

func TestStripCertNoise(t *testing.T) {
	in := `Challenge failed for domain www.x.com Error getting validation data ` +
		`{"type": "urn:acme:error:unauthorized", "detail": "Invalid response", "identifier": { "type": "dns", "value": "www.x.com" } } [Thu Dec 17 11:15:31 AM CST 2026]`
	got := stripCertNoise(in)
	for _, bad := range []string{"{", "}", `"`, "[", "]"} {
		if strings.Contains(got, bad) {
			t.Fatalf("还留着 %q：%s", bad, got)
		}
	}
	if !strings.Contains(got, "Challenge failed") {
		t.Fatalf("关键句被吃掉了：%s", got)
	}
}

func TestTailLogDropsURLAndParams(t *testing.T) {
	in := `[Thu Dec 17 11:15:31 AM CST 2026] Getting webroot for domain='www.x.com'
[Thu Dec 17 11:15:31 AM CST 2026] https://acme-v02.api.letsencrypt.org/directory
[Thu Dec 17 11:15:31 AM CST 2026] Multi domain='DNS:www.x.com,DNS:x.com'
[Thu Dec 17 11:15:31 AM CST 2026] Challenge failed for domain www.x.com
[Thu Dec 17 11:15:31 AM CST 2026] Error getting validation data {"type":"dns"}`
	got := tailLog(in)
	if strings.Contains(got, "http") || strings.Contains(got, "Multi domain") || strings.Contains(got, "webroot") {
		t.Fatalf("还留着杂音：%s", got)
	}
	if !strings.Contains(got, "Challenge failed") || !strings.Contains(got, "Error getting validation data") {
		t.Fatalf("关键句丢了：%s", got)
	}
}

// ===== 原 acme_timeout_test.go =====
// 超时必须真的兜住：跑一个"自己再 fork 一层、孙子进程握着输出管道"的假 acme.sh。
// 这正是真机上遇到的问题——只杀最外层，Run 会一直等管道关闭，界面永远停在"正在申请"。
func TestAcmeRunTimeoutKillsWholeGroup(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "fake-acme.sh")
	body := "#!/bin/sh\n# 孙子进程继承 stdout，故意不去关它\nsh -c 'sleep 30' &\nsleep 30\n"
	if err := os.WriteFile(sh, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, code, err := acmeRun(sh, nil, 1*time.Second)
	used := time.Since(start)
	if err == nil {
		t.Fatalf("应当报超时，实际没报错（code=%d）", code)
	}
	if code != -1 {
		t.Fatalf("超时的退出码应当是 -1，实际 %d", code)
	}
	// 1 秒超时 + 5 秒兜底，留足余量算 15 秒；超过就说明又卡住了
	if used > 15*time.Second {
		t.Fatalf("超时没兜住，卡了 %v", used)
	}
}

// 正常退出的命令要原样把输出和退出码带回来，不能被超时逻辑改坏。
func TestAcmeRunNormalExit(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "ok.sh")
	if err := os.WriteFile(sh, []byte("#!/bin/sh\necho hello-from-acme\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code, err := acmeRun(sh, nil, 10*time.Second)
	if err != nil || code != 0 {
		t.Fatalf("正常命令不该报错：err=%v code=%d", err, code)
	}
	if out != "hello-from-acme" {
		t.Fatalf("输出没带回来：%q", out)
	}
}

// 退出码非 0 的命令，要把码带回来（业务层靠它判断"签没签成"）。
func TestAcmeRunNonZero(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "bad.sh")
	if err := os.WriteFile(sh, []byte("#!/bin/sh\necho boom >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code, _ := acmeRun(sh, nil, 10*time.Second)
	if code != 2 {
		t.Fatalf("退出码应当是 2，实际 %d", code)
	}
	if out != "boom" {
		t.Fatalf("stderr 应当被收进输出：%q", out)
	}
}

// ===== 原 acme_domain_test.go =====
// 证书是按域名放进 DataDir/ssl/<域名>/ 的，域名来自前端填的表单。
// 正常域名直接过，带路径的东西必须被洗干净——不能被 ".." 带出 ssl 目录。
func TestSafeDomainDirNameNeverEscapes(t *testing.T) {
	for _, in := range []string{
		"example.com",
		"Example.COM",
		"../../etc/cron.d",
		"..",
		".",
		"",
		"a..b",
		"a/b/c",
		"exa mple.com",
		`x\..\..\windows`,
		"中文.com",
	} {
		got := safeDomainDirName(in)
		if got == "" {
			t.Fatalf("%q 洗出来是空的，目录会变成 DataDir/ssl 本身", in)
		}
		if strings.ContainsAny(got, `/\`) || strings.Contains(got, "..") {
			t.Fatalf("%q 洗完还带着能穿越的东西：%q", in, got)
		}
		if got != strings.ToLower(got) {
			t.Fatalf("%q 洗完没转小写：%q", in, got)
		}
	}
}

func TestSSLDirStaysUnderSSL(t *testing.T) {
	old := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = old }()

	for _, in := range []string{"example.com", "../../etc/cron.d", "a..b"} {
		got := sslDirFor(in)
		want := filepath.Join(DataDir, "ssl")
		if !strings.HasPrefix(got, want+string(filepath.Separator)) {
			t.Fatalf("%q 的证书目录跑到 ssl 外面去了：%q", in, got)
		}
	}
}

// 前端填的域名本身要过 validDomain，这一条是给用户看的那句拒绝理由的依据。
func TestValidDomainRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"../../etc", "a/b", "exa mple.com", "..", "a..b", "example", "-a.com"} {
		if validDomain(bad) {
			t.Fatalf("%q 被当成合法域名了", bad)
		}
	}
	for _, good := range []string{"example.com", "a.example.com", "xn--fiqs8s.com"} {
		if !validDomain(good) {
			t.Fatalf("%q 是正常域名，却被拒了", good)
		}
	}
}

// 面板日志和用户文案要分开看：日志里必须留住 "Verify error:Invalid response from http://…"，
// 否则失败只剩一句 "Signing failed:"，出问题只能靠猜；而给用户看的 tailLog 依旧不许甩 URL。
// 这一条同时钉住两件事，改任何一边都会红。
func TestTailLogRawKeepsVerifyError(t *testing.T) {
	in := "Verify error:Invalid response from http://xn--0zwm56d.xn--41t256b.xn--fiqs8s/.well-known/acme-challenge/AbC123: 404\n" +
		"Signing failed:\n" +
		"Multi domain='DNS:x.com,DNS:www.x.com'"
	raw := tailLogRaw(in)
	if !strings.Contains(raw, "Verify error") {
		t.Fatalf("日志里没留住验证失败的原因：%s", raw)
	}
	if !strings.Contains(raw, "well-known") {
		t.Fatalf("日志里没留住具体路径，排查时看不出是哪一步 404：%s", raw)
	}
	if strings.Contains(raw, "Multi domain") {
		t.Fatalf("记账行不该进日志：%s", raw)
	}
	// 给用户看的那份仍然要脱敏
	if got := tailLog(in); strings.Contains(got, "http") {
		t.Fatalf("用户文案里不该出现内部 URL：%s", got)
	}
}

// 挑不出关键词时不能返回空串——日志里空着等于没记。
func TestTailLogRawFallsBackToTail(t *testing.T) {
	in := "line one\nline two\nline three"
	if got := tailLogRaw(in); strings.TrimSpace(got) == "" {
		t.Fatalf("没有关键词时返回了空串")
	}
}
