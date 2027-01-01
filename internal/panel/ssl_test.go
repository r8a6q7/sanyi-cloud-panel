package panel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 ssl_san_names_test.go =====
// 证书文件里只有主域名时，台账就不许写两个名字。
func TestCertSANOrNamesPrefersCertFile(t *testing.T) {
	dir := t.TempDir()
	p := writeCertWithNames(t, dir, "example.com", []string{"example.com"})
	got := certSANOrNames(p, []string{"example.com", "www.example.com"})
	if len(got) != 1 || got[0] != "example.com" {
		t.Fatalf("应该以证书文件为准（只有主域名），实际 %v", got)
	}
}

// 证书里有 www 时照样要读出来，别反过来把 www 丢了。
func TestCertSANOrNamesKeepsWWW(t *testing.T) {
	dir := t.TempDir()
	p := writeCertWithNames(t, dir, "example.com", []string{"example.com", "www.example.com"})
	got := certSANOrNames(p, []string{"example.com"})
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, "www.example.com") {
		t.Fatalf("证书里有 www，不该丢：%v", got)
	}
}

// 文件读不出来（还没装上、路径不对）才退回申请名单，不能返回空。
func TestCertSANOrNamesFallbackWhenUnreadable(t *testing.T) {
	got := certSANOrNames("/nonexistent/x.pem", []string{"a.com", "www.a.com"})
	if len(got) != 2 {
		t.Fatalf("读不出证书时应该退回申请名单，实际 %v", got)
	}
}

func TestMissingCertNames(t *testing.T) {
	miss := missingCertNames([]string{"A.com", "www.a.com"}, []string{"a.com"})
	if len(miss) != 1 || miss[0] != "www.a.com" {
		t.Fatalf("应该报出没签上的 www，实际 %v", miss)
	}
	if got := missingCertNames([]string{"a.com"}, []string{"a.com"}); len(got) != 0 {
		t.Fatalf("都签上了不该报，实际 %v", got)
	}
}

func TestNameHasNoDNSRecord(t *testing.T) {
	cases := []struct {
		name string
		ips  []string
		err  error
		want bool
	}{
		{"有解析", []string{"1.2.3.4"}, nil, false},
		{"查到了但列表空", nil, nil, true},
		{"明确没有这条记录", nil, &net.DNSError{IsNotFound: true}, true},
		{"查询超时不算没解析", nil, &net.DNSError{IsTimeout: true}, false},
		{"别的错误也不算", nil, errors.New("网络断了"), false},
	}
	for _, c := range cases {
		if got := nameHasNoDNSRecord(c.ips, c.err); got != c.want {
			t.Errorf("%s：得到 %v，应该是 %v", c.name, got, c.want)
		}
	}
}

func TestPruneUnresolvedCertNames(t *testing.T) {
	old := certNameResolves
	defer func() { certNameResolves = old }()

	// www 明确没记录：剔掉，主域名留着
	certNameResolves = func(n string) ([]string, error) {
		if n == "www.a.com" {
			return nil, &net.DNSError{IsNotFound: true}
		}
		return []string{"1.2.3.4"}, nil
	}
	kept, dropped := pruneUnresolvedCertNames([]string{"a.com", "www.a.com"})
	if len(kept) != 1 || kept[0] != "a.com" {
		t.Fatalf("应该只留主域名，实际 %v", kept)
	}
	if len(dropped) != 1 || dropped[0] != "www.a.com" {
		t.Fatalf("应该报出被剔的 www，实际 %v", dropped)
	}

	// 只剩一个名字时不动它（主域名剔掉就等于什么都没申请）
	kept2, dropped2 := pruneUnresolvedCertNames([]string{"a.com"})
	if len(kept2) != 1 || len(dropped2) != 0 {
		t.Fatalf("单个名字不该被剔：kept=%v dropped=%v", kept2, dropped2)
	}

	// 查询超时不能当成"没解析"，否则机器这一会儿 DNS 抖动就会少签一个名字
	certNameResolves = func(string) ([]string, error) {
		return nil, &net.DNSError{IsTimeout: true}
	}
	kept3, dropped3 := pruneUnresolvedCertNames([]string{"a.com", "www.a.com"})
	if len(kept3) != 2 || len(dropped3) != 0 {
		t.Fatalf("超时不该剔名字：kept=%v dropped=%v", kept3, dropped3)
	}

	// 解析指向别处（接在 CDN 上）也不剔
	certNameResolves = func(string) ([]string, error) {
		return []string{"9.9.9.9"}, nil
	}
	kept4, dropped4 := pruneUnresolvedCertNames([]string{"a.com", "www.a.com"})
	if len(kept4) != 2 || len(dropped4) != 0 {
		t.Fatalf("指向别处不该剔：kept=%v dropped=%v", kept4, dropped4)
	}
}

// 中文域名：申请名单写"测试.王强.中国"，证书里是 xn--。两边必须能对上，
// 否则会把签上的名字报成"没签上"，也可能把好名字当"没解析"剔掉。
func TestCertNameKeyMatchesChineseAndPunycode(t *testing.T) {
	cn := "测试.王强.中国"
	px, err := domainToASCII(cn)
	if err != nil || px == "" {
		t.Fatalf("中文域名转 ASCII 失败：%v", err)
	}
	if got := certNameKey(cn); got != px {
		t.Fatalf("certNameKey 应转成 %q，实际 %q", px, got)
	}
	// 证书里只有主域名，名单里带中文的 www：只有 www 算没签上
	miss := missingCertNames([]string{cn, "www." + cn}, []string{px})
	if len(miss) != 1 || miss[0] != "www."+cn {
		t.Fatalf("应只报 www 没签上，实际 %v", miss)
	}
	// 中文名和 xn-- 是同一个名字时不该报差集
	if miss2 := missingCertNames([]string{cn}, []string{px}); len(miss2) != 0 {
		t.Fatalf("同一个名字不该报差集，实际 %v", miss2)
	}
}

// 剔名字时传给 DNS 的必须是 xn-- 形态：拿中文去查，解析器一律说"查不到"。
func TestPruneQueriesPunycodeForChineseNames(t *testing.T) {
	old := certNameResolves
	defer func() { certNameResolves = old }()
	cn := "测试.王强.中国"
	px, _ := domainToASCII(cn)
	var asked []string
	certNameResolves = func(n string) ([]string, error) {
		asked = append(asked, n)
		return []string{"1.2.3.4"}, nil
	}
	kept, dropped := pruneUnresolvedCertNames([]string{cn, "www." + cn})
	if len(kept) != 2 || len(dropped) != 0 {
		t.Fatalf("解析到本机就不该剔：kept=%v dropped=%v", kept, dropped)
	}
	if len(asked) != 1 || asked[0] != "www."+px {
		t.Fatalf("查 DNS 应该用 xn-- 形态，实际查了 %v", asked)
	}
}

// 台账写着两个名字、证书文件只覆盖一个：页面必须按文件说，并点出台账多出来的那个。
func TestCertCoverMismatchPointsAtLedgerExtra(t *testing.T) {
	dir := t.TempDir()
	certPath := writeCertWithNames(t, dir, "a.com", []string{"a.com"})
	c := SSLCert{Domain: "a.com", Domains: []string{"a.com", "www.a.com"}, CertPath: certPath}
	note, actual := certCoverMismatch(c)
	if len(actual) != 1 || actual[0] != "a.com" {
		t.Fatalf("实际覆盖应只有 a.com，得到 %v", actual)
	}
	if note == "" || !strings.Contains(note, "www.a.com") {
		t.Fatalf("提示要点出台账多出来的 www.a.com，得到 %q", note)
	}
	// 一致的时候不该说话
	c2 := SSLCert{Domain: "a.com", Domains: []string{"a.com"}, CertPath: certPath}
	if note2, _ := certCoverMismatch(c2); note2 != "" {
		t.Fatalf("一致时不该提示，得到 %q", note2)
	}
	// 证书文件不在（搬机器、手删过）也别乱吓人
	c3 := SSLCert{Domain: "a.com", Domains: []string{"a.com", "www.a.com"}, CertPath: filepath.Join(dir, "nope.pem")}
	if note3, actual3 := certCoverMismatch(c3); note3 != "" || actual3 != nil {
		t.Fatalf("读不出文件时应该什么都不说，得到 %q / %v", note3, actual3)
	}
}

// ===== 原 ssl_files_test.go =====
func TestSSLListMarksMissingFiles(t *testing.T) {
	withTestStore(t)
	dir := t.TempDir()
	cert := filepath.Join(dir, "fullchain.pem")
	key := filepath.Join(dir, "privkey.pem")
	if err := os.WriteFile(cert, []byte("cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	db.Certs = []SSLCert{
		{ID: 1, Domain: "here.com", Status: "valid", CertPath: cert, KeyPath: key},
		{ID: 2, Domain: "gone.com", Status: "valid",
			CertPath: filepath.Join(dir, "gone.pem"), KeyPath: filepath.Join(dir, "gone.key")},
		{ID: 3, Domain: "nopath.com", Status: "valid"},
	}

	r := withSession(httptest.NewRequest(http.MethodGet, "/api/ssl", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiSSLList(w, r)

	var resp struct {
		Code int       `json:"code"`
		Data []SSLCert `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if resp.Code != 0 || len(resp.Data) != 3 {
		t.Fatalf("列表该有 3 条，实际 code=%d n=%d body=%s", resp.Code, len(resp.Data), w.Body.String())
	}
	byID := map[int]SSLCert{}
	for _, c := range resp.Data {
		byID[c.ID] = c
	}
	if byID[1].FileGone {
		t.Fatalf("文件都在的证书不该标「文件不在了」")
	}
	if !byID[2].FileGone {
		t.Fatalf("磁盘上没有证书文件的必须标出来，否则页面显示「有效」而站点其实打不开")
	}
	if !byID[3].FileGone {
		t.Fatalf("台账里连路径都没有的，也算用不了")
	}
	// 标出来的是现场算的，不许写进台账：下次文件恢复了就该回到正常
	for _, c := range db.Certs {
		if c.FileGone {
			t.Fatalf("file_gone 是现场判断，不能落到台账里（ID %d 被写脏了）", c.ID)
		}
	}
}

// 页面渲染也只能看、不能写台账。管理员那条路 visibleCerts / visibleSites
// 递出来的就是 db.Certs / db.Sites 本体，页面代码里往字段上写字，
// 等于"打开一次页面、台账被顺手改一遍"。
func TestHandleSSLDoesNotTouchLedger(t *testing.T) {
	withTestStore(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	db.Certs = []SSLCert{{
		ID: 1, Domain: "xn--fiqs8s", Status: "valid",
		Domains: []string{"xn--fiqs8s", "www.xn--fiqs8s"},
	}}
	r := withSession(httptest.NewRequest(http.MethodGet, "/ssl", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	handleSSL(w, r)

	got := db.Certs[0].Domains
	if len(got) != 2 || got[0] != "xn--fiqs8s" {
		t.Fatalf("台账里的域名字段被页面改写了：%v（页面要的是中文，台账必须留 ASCII）", got)
	}
	if db.Certs[0].DomainCN != "" {
		t.Fatalf("页面用的中文域名被写回台账了：%q", db.Certs[0].DomainCN)
	}
}

// 统计卡片也不能虚报：文件不在的那张不许算进"有效"。
func TestHandleSSLCountExcludesGoneFiles(t *testing.T) {
	withTestStore(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	dir := t.TempDir()
	cert := filepath.Join(dir, "c.pem")
	key := filepath.Join(dir, "k.pem")
	for _, f := range []string{cert, key} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db.Certs = []SSLCert{
		{ID: 1, Domain: "ok.com", Status: "valid", CertPath: cert, KeyPath: key},
		{ID: 2, Domain: "gone.com", Status: "valid",
			CertPath: filepath.Join(dir, "nope.pem"), KeyPath: filepath.Join(dir, "nope.key")},
	}
	r := withSession(httptest.NewRequest(http.MethodGet, "/ssl", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	handleSSL(w, r)

	body := w.Body.String()
	if !strings.Contains(body, "另有 1 张的证书文件不在服务器上") {
		t.Fatalf("文件缺失的张数该在卡片上说出来，实际页面里没有这句话")
	}
}

func TestHandleSitesDoesNotTouchLedger(t *testing.T) {
	withTestStore(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	db.Sites = []Site{{ID: 1, Name: "iso", Domain: "iso.local", Status: 1, Isolated: 1, PHPEnabled: 1}}
	r := withSession(httptest.NewRequest(http.MethodGet, "/sites", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	handleSites(w, r)

	// 机器上没有这个站的池，页面上要显示成"没隔离"（这是对的）；
	// 但台账里那句"独立运行"不能被页面抹掉，否则下次重建池的入口就没了。
	if db.Sites[0].Isolated != 1 {
		t.Fatalf("台账里的独立运行标记被页面改掉了（Isolated=%d）", db.Sites[0].Isolated)
	}
}

// 老版本打开一次证书页会把中文域名写进台账。加载时统一转回 ASCII，
// 否则配置里的 server_name、按证书改台账全都对不上，页面上还看着正常。
func TestNormalizeCertDomains(t *testing.T) {
	s := &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	s.Certs = []SSLCert{
		{ID: 1, Domain: "xn--fiqs8s", Domains: []string{"测试.中国", "www.测试.中国"}},
		{ID: 2, Domain: "Plain.COM", Domains: []string{"plain.com", "PLAIN.com"}},
	}
	s.normalizeCertDomains()

	if s.Certs[0].Domains[0] != "xn--0zwm56d.xn--fiqs8s" {
		t.Fatalf("中文域名该转成 xn-- 形态，实际 %q", s.Certs[0].Domains[0])
	}
	if s.Certs[1].Domain != "plain.com" {
		t.Fatalf("大小写该统一成小写，实际 %q", s.Certs[1].Domain)
	}
	if len(s.Certs[1].Domains) != 1 {
		t.Fatalf("同一个名字写两遍该去重，实际 %v", s.Certs[1].Domains)
	}
}

// ===== 原 ssl_dns_check_test.go =====
// 手动 TXT 那条路上，用户最贵的资源是"每小时 5 次验证机会"。
// 所以面板要能自己先查一遍记录生效没有，别让人盲试。
// 这些测试全部走替身，不真去敲公网 DNS（又慢又会被网络环境影响）。

func stubTXTLookup(t *testing.T, m map[string][]string, errs map[string]error) {
	t.Helper()
	old := dnsTXTLookup
	dnsTXTLookup = func(name string) ([]string, error) {
		if errs != nil {
			if e, ok := errs[name]; ok {
				return nil, e
			}
		}
		if v, ok := m[name]; ok {
			return v, nil
		}
		return nil, errStr("no such host")
	}
	t.Cleanup(func() { dnsTXTLookup = old })
}

func TestCheckDNSRecordsBothFound(t *testing.T) {
	stubTXTLookup(t, map[string][]string{
		"_acme-challenge.example.com": {"other-value", "AAA111"},
		"_acme-challenge.www.example.com": {
			"'" + "bbb222" + "'", // 服务商把引号一起存进去的常见情况
		},
	}, nil)
	recs := []dnsTxtRecord{
		{Name: "_acme-challenge.example.com", Value: "aaa111"},
		{Name: "_acme-challenge.www.example.com", Value: "BBB222"},
	}
	checks, allOK := checkDNSRecords(recs)
	if !allOK {
		t.Fatalf("两条都对上了，却判成没生效：%+v", checks)
	}
	if len(checks) != 2 || !checks[0].Found || !checks[1].Found {
		t.Fatalf("单条结果不对：%+v", checks)
	}
	if checks[0].Seen != 2 {
		t.Errorf("第一个名字下现有 2 条 TXT，应该报 2，实际 %d", checks[0].Seen)
	}
	if checks[1].Err != "" {
		t.Errorf("带引号的值应该能认出来，不该报错：%q", checks[1].Err)
	}
}

// 同一个名字下有多条 TXT 是常态（同一张证书的 www 那条可能就挂在这），
// 只加了一条也够——只要我们要的那个值在，就不能报"没生效"。
func TestCheckDNSRecordsOneOfManyMatches(t *testing.T) {
	stubTXTLookup(t, map[string][]string{
		"_acme-challenge.example.com": {"x", "y", "needle"},
	}, nil)
	checks, allOK := checkDNSRecords([]dnsTxtRecord{{Name: "_acme-challenge.example.com", Value: "needle"}})
	if !allOK || len(checks) != 1 || !checks[0].Found {
		t.Fatalf("值在三条里，应该算查到：%+v allOK=%v", checks, allOK)
	}
}

func TestCheckDNSRecordsMissAndLookupError(t *testing.T) {
	stubTXTLookup(t,
		map[string][]string{"_acme-challenge.a.com": {"别的值"}},
		map[string]error{"_acme-challenge.b.com": errStr("lookup _acme-challenge.b.com: no such host")})
	checks, allOK := checkDNSRecords([]dnsTxtRecord{
		{Name: "_acme-challenge.a.com", Value: "want"},
		{Name: "_acme-challenge.b.com", Value: "want"},
	})
	if allOK {
		t.Fatal("都没对上却判成生效了")
	}
	if checks[0].Found || checks[0].Seen != 1 {
		t.Errorf("第一条应该『没查到值、名下有一条别人的』，实际 %+v", checks[0])
	}
	if checks[1].Err == "" {
		t.Error("查不动的那条必须带一句人话原因")
	}
	if !strings.Contains(checks[1].Err, "查不到任何记录") {
		t.Errorf("no such host 应该翻成『查不到任何记录』，实际 %q", checks[1].Err)
	}
}

func TestCheckDNSRecordsEmptyMeansNotOK(t *testing.T) {
	stubTXTLookup(t, map[string][]string{}, nil)
	if _, allOK := checkDNSRecords(nil); allOK {
		t.Fatal("一条记录都没有，不能算『都查到了』")
	}
}

// 接口层：状态机里挂着两条记录，GET 一次要回两条结果 + 一句人话。
func TestAPISSLDNSCheckReportsPerRecord(t *testing.T) {
	testSite(t)
	stubTXTLookup(t, map[string][]string{"_acme-challenge.example.com": {"good"}}, nil)

	oldJob := sslJob
	sslJob = &sslJobState{steps: newSSLSteps()}
	t.Cleanup(func() { sslJob = oldJob })
	sslJob.mu.Lock()
	sslJob.domain = "example.com"
	sslJob.phase = "dns"
	sslJob.running = false
	sslJob.dnsRecords = []dnsTxtRecord{
		{Name: "_acme-challenge.example.com", Value: "good"},
		{Name: "_acme-challenge.www.example.com", Value: "bad"},
	}
	sslJob.mu.Unlock()

	w := httptest.NewRecorder()
	apiSSLDNSCheck(w, testReq("GET", "/api/ssl/dns/check", ""))
	if w.Code != 200 {
		t.Fatalf("状态码 %d：%s", w.Code, w.Body.String())
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			AllOK   bool          `json:"all_ok"`
			Records []dnsTxtCheck `json:"records"`
			Msg     string        `json:"msg"`
			Domain  string        `json:"domain"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的 JSON 读不动：%v（%s）", err, w.Body.String())
	}
	if resp.Code != 0 {
		t.Fatalf("code=%d", resp.Code)
	}
	if resp.Data.AllOK {
		t.Error("还有一条没查到，all_ok 不能是 true")
	}
	if len(resp.Data.Records) != 2 || !resp.Data.Records[0].Found || resp.Data.Records[1].Found {
		t.Fatalf("两条的结论不对：%+v", resp.Data.Records)
	}
	if resp.Data.Msg == "" || resp.Data.Domain != "example.com" {
		t.Errorf("缺少人话结论或域名：%+v", resp.Data)
	}
}

// 没在等记录时（比如普通方式在跑），查这个接口要如实说没东西可查，别回空成功。
func TestAPISSLDNSCheckNothingPending(t *testing.T) {
	testSite(t)
	oldJob := sslJob
	sslJob = &sslJobState{steps: newSSLSteps()}
	t.Cleanup(func() { sslJob = oldJob })

	w := httptest.NewRecorder()
	apiSSLDNSCheck(w, testReq("GET", "/api/ssl/dns/check", ""))
	// 这个项目的失败回的是 200 + code=1（前端认 code，不认状态码），所以这里看 code
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的 JSON 读不动：%v（%s）", err, w.Body.String())
	}
	if resp.Code == 0 {
		t.Fatalf("没有在等记录却回了成功：%s", w.Body.String())
	}
	if !strings.Contains(resp.Msg, "没有在等 TXT 记录") {
		t.Errorf("提示没写清：%s", resp.Msg)
	}
}

// ===== 原 ssl_multi_test.go =====
// 「要不要连 www 一起」这块的测试。
//
// 要守住的行为只有一条：勾上以后这一张证书能同时被 example.com 和
// www.example.com 两个站用上。不勾就还是老样子，只认一个名字——
// 老用户升级后不能因为改了匹配规则而突然拿到别人的证书。

func TestCertNames(t *testing.T) {
	cases := []struct {
		primary string
		withWWW bool
		want    []string
	}{
		{"example.com", true, []string{"example.com", "www.example.com"}},
		{"example.com", false, []string{"example.com"}},
		// 用户直接填 www. 开头：补的是不带 www 的那个，不能变成 www.www.
		{"www.example.com", true, []string{"www.example.com", "example.com"}},
		{"www.example.com", false, []string{"www.example.com"}},
		// 大小写和空格要收干净，不然同一个名字会被当成两个
		{"  Example.COM ", true, []string{"example.com", "www.example.com"}},
		{"", true, nil},
		// 只有 "www." 四个字符的怪输入，不能补出个空名字
		{"www.", true, []string{"www."}},
	}
	for _, c := range cases {
		got := certNames(c.primary, c.withWWW)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("certNames(%q, %v) = %v，应该是 %v", c.primary, c.withWWW, got, c.want)
		}
	}
}

func TestCertCoversDomain(t *testing.T) {
	multi := SSLCert{Domain: "example.com", Domains: []string{"example.com", "www.example.com"}}
	single := SSLCert{Domain: "only.com"} // 老记录：没有 Domains 字段
	empty := SSLCert{Domain: "a.com", Domains: nil}

	cases := []struct {
		cert   SSLCert
		domain string
		want   bool
	}{
		{multi, "example.com", true},
		{multi, "www.example.com", true},
		{multi, "WWW.Example.com", true}, // 大小写不影响
		{multi, "other.com", false},
		// 关键的防越界：不能"sub.example.com 也算覆盖"
		{multi, "sub.example.com", false},
		{multi, "notexample.com", false},
		{single, "only.com", true},
		{single, "www.only.com", false},
		{empty, "a.com", true},
		{empty, "", false},
	}
	for _, c := range cases {
		if got := certCoversDomain(c.cert, c.domain); got != c.want {
			t.Errorf("certCoversDomain(%v, %q) = %v，应该是 %v", c.cert.Domains, c.domain, got, c.want)
		}
	}
}

// 真造两张证书文件，确认 www 站能拿到 apex 那张。
func putMultiCert(t *testing.T, domain string, names []string) {
	t.Helper()
	dir := t.TempDir()
	certP := filepath.Join(dir, "fullchain.pem")
	keyP := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certP, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyP, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.Certs = append(db.Certs, SSLCert{ID: 1, Domain: domain, Domains: names, CertPath: certP, KeyPath: keyP})
}

func TestSiteCertForCoversWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "example.com", []string{"example.com", "www.example.com"})

			for _, d := range []string{"example.com", "www.example.com"} {
				cp, kp := siteCertFor(d)
				if cp == "" || kp == "" {
					t.Fatalf("%s 应该能用上这张证书，现在拿不到", d)
				}
			}
			// 不相关的域名不能被这张证书"顺带罩住"
			if cp, _ := siteCertFor("other.com"); cp != "" {
				t.Fatal("别的域名不该用上 example.com 的证书")
			}
		})
	})
}

// 一张证书覆盖两个名字时，两个站点的 https 配置都要能真出来。
func TestRenderConfUsesMultiCertForWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "example.com", []string{"example.com", "www.example.com"})
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "example.com", root, 80, 0, "", true)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "443 ssl") {
				t.Fatal("有能覆盖的证书却没生成 443 段")
			}
			if !strings.Contains(conf, "ssl_certificate ") {
				t.Fatal("443 段里没有证书路径")
			}
			if !strings.Contains(conf, "return 301 https://$host$request_uri;") {
				t.Fatal("开了「只让 https」却没跳转")
			}
		})
	})
}

// 校验必须在真去跑 acme.sh 之前拦下来（下面这些都在联网之前返回）。
func TestIssueMultiRejectsBadInput(t *testing.T) {
	bad := [][]string{
		{},
		{""},
		{"bad domain"},
		{"a;rm -rf /"},
		{"1.2.3.4"},
		// 混进一个坏的，整单都要停，不能"能签的先签了"
		{"good.com", "bad domain"},
	}
	for _, names := range bad {
		if _, err := issueCertificateFilesMulti(names, ""); err == nil {
			t.Errorf("%v 应该被拦下", names)
		}
	}

	many := make([]string, 0, 21)
	for i := 0; i < 21; i++ {
		many = append(many, "d"+string(rune('a'+i))+".com")
	}
	if _, err := issueCertificateFilesMulti(many, ""); err == nil {
		t.Error("超过 20 个名字应该被拦下")
	}

	// 邮箱格式不对，也得在动手之前停
	if _, err := issueCertificateFilesMulti([]string{"good.com"}, "not-an-email"); err == nil {
		t.Error("邮箱不合法应该被拦下")
	}
}

// 老接口的表现不能变：一个域名进去，还是一张只认一个名字的证书。
func TestIssueCertificateFilesSingleKeepsOldShape(t *testing.T) {
	names := certNames("old.com", false)
	if len(names) != 1 || names[0] != "old.com" {
		t.Fatalf("不勾 www 时应该只有一个名字，现在 %v", names)
	}
}

// ===== 原 ssl_names_regression_test.go =====
// 造一张带 SAN 名字的证书文件，返回路径。
func writeCertWithNames(t *testing.T, dir, cn string, names []string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: bigSerial(t),
		Subject:      pkixName(cn),
		Issuer:       pkixName("测试签发机构"),
		NotBefore:    time.Now().Add(-time.Hour).UTC(),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour).UTC(),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		DNSNames:     names,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, cn+".pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// 证书文件里的 SAN 才是"这张证书到底管哪些名字"的真答案。
func TestReadCertDNSNames(t *testing.T) {
	dir := t.TempDir()
	p := writeCertWithNames(t, dir, "example.com", []string{"example.com", "www.example.com"})
	got := readCertDNSNames(p)
	if len(got) != 2 {
		t.Fatalf("应该读出两个名字，实际 %v", got)
	}
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, "example.com") || !strings.Contains(joined, "www.example.com") {
		t.Fatalf("读出来的名字不对：%v", got)
	}
	// 读不出来不能崩，返回空就行
	if names := readCertDNSNames(filepath.Join(dir, "没有这个文件.pem")); len(names) != 0 {
		t.Fatalf("文件不在应该返回空，实际 %v", names)
	}
}

// 续期、手工登记这类"只带主域名回来"的写入，不许把覆盖名单抹掉。
func TestUpsertCertKeepsDomains(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = []SSLCert{{
				ID: 7, Domain: "example.com",
				Domains:  []string{"example.com", "www.example.com"},
				CertPath: "/old/cert.pem", KeyPath: "/old/key.pem",
			}}
			// 模拟续期回写：只有主域名、没有名单
			upsertCert(&SSLCert{Domain: "example.com", CertPath: "/new/cert.pem", KeyPath: "/new/key.pem"})
			if len(db.Certs) != 1 {
				t.Fatalf("续期不该新增记录，现在 %d 条", len(db.Certs))
			}
			if db.Certs[0].ID != 7 {
				t.Fatalf("ID 应该沿用 7，实际 %d", db.Certs[0].ID)
			}
			if len(db.Certs[0].Domains) != 2 {
				t.Fatalf("续期把覆盖名单抹掉了：%v", db.Certs[0].Domains)
			}
			if db.Certs[0].CertPath != "/new/cert.pem" {
				t.Fatal("证书路径没更新")
			}
		})
	})
}

// 续期那条路要把证书文件里的 SAN 读回来写进台账。
func TestUpsertRenewedCertReadsNames(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			// 面板按 <DataDir>/ssl/<域名>/ 找文件
			old := DataDir
			DataDir = dir
			defer func() { DataDir = old }()

			sdir := sslDirFor("example.com")
			if err := os.MkdirAll(sdir, 0o700); err != nil {
				t.Fatal(err)
			}
			p := writeCertWithNames(t, t.TempDir(), "example.com", []string{"example.com", "www.example.com"})
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sdir, "fullchain.pem"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sdir, "key.pem"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			db.Certs = nil
			if err := upsertRenewedCert("example.com"); err != nil {
				t.Fatal(err)
			}
			if len(db.Certs) != 1 {
				t.Fatalf("应该记一条，实际 %d 条", len(db.Certs))
			}
			if len(db.Certs[0].Domains) != 2 {
				t.Fatalf("续期后名单应该从证书里读回来，实际 %v", db.Certs[0].Domains)
			}
		})
	})
}

// 要跳 www，但证书并不覆盖 www（改了域名、证书被换过）：配置必须自己退回
// 老样子，不能生成一个过去了就报证书错的跳转。
func TestRenderDropsJumpWhenCertMissesWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			cp := filepath.Join(dir, "c.pem")
			kp := filepath.Join(dir, "k.pem")
			if err := os.WriteFile(cp, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(kp, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			// 只管 apex 一个名字
			db.Certs = []SSLCert{{ID: 1, Domain: "example.com", CertPath: cp, KeyPath: kp}}

			conf, err := renderNginxConf("demo", "example.com", t.TempDir(), 80, 0, "", true,
				nginxOpts{PreferWWW: 1})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "www.example.com$request_uri") {
				t.Fatal("证书不管 www 还生成跳转，点过去就是一串证书警告")
			}
			if !strings.Contains(conf, "server_name example.com www.example.com;") {
				t.Fatal("放弃跳转时要回到老写法，两个名字都能开")
			}
		})
	})
}

// ===== 原 ssl_dns_test.go =====
const acmeDNSSample = `[Fri Dec 18 22:31:07 CST 2026] Using CA: https://acme-v02.api.letsencrypt.org/directory
[Fri Dec 18 22:31:07 CST 2026] Create account key ok.
[Fri Dec 18 22:31:12 CST 2026] Add the following TXT record:
[Fri Dec 18 22:31:12 CST 2026] Domain: '_acme-challenge.example.com'
[Fri Dec 18 22:31:12 CST 2026] TXT value: '2m55JBBeNDxG81xiMGJgUd7Ntr29LaNG38n7i_pkQvo'
[Fri Dec 18 22:31:12 CST 2026] Please add the TXT records to the domains, and re-run with --renew.
`

func TestParseAcmeTXTRecords(t *testing.T) {
	recs := parseAcmeTXTRecords(acmeDNSSample)
	if len(recs) != 1 {
		t.Fatalf("应该抠出 1 条记录，实际 %d 条", len(recs))
	}
	if recs[0].Name != "_acme-challenge.example.com" {
		t.Errorf("记录名不对：%q", recs[0].Name)
	}
	if recs[0].Value != "2m55JBBeNDxG81xiMGJgUd7Ntr29LaNG38n7i_pkQvo" {
		t.Errorf("记录值不对：%q", recs[0].Value)
	}
}

// 一张证书带两个名字时 acme.sh 会打印两段，必须按顺序配上，不能串了。
func TestParseAcmeTXTRecordsTwoNames(t *testing.T) {
	out := acmeDNSSample +
		"[Fri Dec 18 22:31:13 CST 2026] Add the following TXT record:\n" +
		"[Fri Dec 18 22:31:13 CST 2026] Domain: '_acme-challenge.www.example.com'\n" +
		"[Fri Dec 18 22:31:13 CST 2026] TXT value: 'SECONDVALUE'\n"
	recs := parseAcmeTXTRecords(out)
	if len(recs) != 2 {
		t.Fatalf("应该抠出 2 条记录，实际 %d 条", len(recs))
	}
	if recs[1].Name != "_acme-challenge.www.example.com" || recs[1].Value != "SECONDVALUE" {
		t.Errorf("第二条配错了：%+v", recs[1])
	}
}

// 没记录也不能瞎编：宁可为空让上层报错，也不能给用户一条假的 TXT 去加。
func TestParseAcmeTXTRecordsEmpty(t *testing.T) {
	if got := parseAcmeTXTRecords("Skipping. Next renewal time is: ..."); len(got) != 0 {
		t.Fatalf("没有记录时应该返回空，实际 %+v", got)
	}
}

// 中文域名不能甩 xn-- 给用户，DNS 后台里认的是「测试.王强.中国」。
func TestTxtNameCN(t *testing.T) {
	cn := txtNameCN("_acme-challenge.xn--0zwm56d.xn--41t256b.xn--fiqs8s")
	if !strings.HasPrefix(cn, "_acme-challenge.") {
		t.Fatalf("_acme-challenge 前缀得留着，实际 %q", cn)
	}
	if strings.Contains(cn, "xn--") {
		t.Errorf("还甩着 xn-- 呢：%q", cn)
	}
	if !strings.Contains(cn, "中国") && !strings.Contains(cn, "王强") {
		t.Errorf("没转回中文：%q", cn)
	}
	// 纯英文域名原样返回，别画蛇添足
	if got := txtNameCN("_acme-challenge.example.com"); got != "_acme-challenge.example.com" {
		t.Errorf("英文域名被改坏了：%q", got)
	}
}

// 等用户加记录的这一步必须能跨重启活着：面板一升级就得重新要记录，
// 用户刚加的那条 TXT 就白加了。
func TestDNSWaitSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	sslJob = &sslJobState{steps: newSSLSteps()}
	recs := []dnsTxtRecord{{
		Name:   "_acme-challenge.example.com",
		NameCN: "_acme-challenge.example.com",
		Value:  "abc",
	}}
	sslJob.waitDNS(recs)

	if _, err := os.Stat(filepath.Join(dir, sslJobFileName)); err != nil {
		t.Fatalf("状态没落盘：%v", err)
	}

	// 模拟重启
	sslJob = &sslJobState{steps: newSSLSteps()}
	loadSSLJob()

	sslJob.mu.Lock()
	phase := sslJob.phase
	got := sslJob.dnsRecords
	running := sslJob.running
	sslJob.mu.Unlock()

	if phase != "dns" {
		t.Errorf("重启后 phase 应该是 dns，实际 %q", phase)
	}
	if running {
		t.Error("等用户加记录时不该是 running，页面会以为还在跑")
	}
	if len(got) != 1 || got[0].Value != "abc" {
		t.Errorf("重启后记录丢了：%+v", got)
	}
}

// 这条是给真机踩过的坑上锁：手动 DNS 模式**正常**非零退出（它在等用户加记录），
// 早先面板拿退出码当失败，明明记录都打出来了却报"80 端口验证没通过"。
// 判定只看输出，不看退出码。
func TestAcmeIssueSucceededIgnoresExitCode(t *testing.T) {
	if !acmeIssueSucceeded(acmeDNSSample) {
		t.Fatal("打印了 TXT 记录就应该算成功，跟退出码无关")
	}
	issued := "[x] Your cert is in: /root/.acme.sh/a_ecc/a.cer\n"
	if !acmeIssueSucceeded(issued) {
		t.Fatal("直接签成了也该算成功（授权还有效，不用加记录）")
	}
	if acmeIssueSucceeded("error: some unrelated failure") {
		t.Fatal("既没记录也没签成，不能算成功")
	}
}

// ===== 原 ssl_domains_test.go =====
// server_name 里能当域名用的那部分：占位符、通配、正则、IP、端口都得挡掉，
// 挡不住就会拿一个 "_" 去申请证书，白等十分钟。
func TestServerNameUsable(t *testing.T) {
	ok := map[string]string{
		"example.com":        "example.com",
		" WWW.Example.COM ":  "www.example.com",
		"a.com:8080":         "a.com",
		"王强.中国":              "xn--41t256b.xn--fiqs8s",
		"test.王强.中国":         "test.xn--41t256b.xn--fiqs8s",
		"sub.a.b.com":        "sub.a.b.com",
		"xn--fiqs8s.example": "xn--fiqs8s.example",
	}
	for in, want := range ok {
		if got := serverNameUsable(in); got != want {
			t.Fatalf("serverNameUsable(%q) = %q，期望 %q", in, got, want)
		}
	}
	for _, bad := range []string{"_", "*", "*.a.com", "~^www", "127.0.0.1", "localhost", "", "a b", "http://a.com",
		"sanyi-unbound.invalid", "box.local", "db.internal"} {
		if got := serverNameUsable(bad); got != "" {
			t.Fatalf("serverNameUsable(%q) = %q，应该挡掉", bad, got)
		}
	}
}

func TestDomainPointsToMe(t *testing.T) {
	if !domainPointsToMe([]string{"1.1.1.1", "203.0.113.10"}, "203.0.113.10") {
		t.Fatal("解析结果里有本机 IP，应判为指向本机")
	}
	if domainPointsToMe([]string{"1.1.1.1"}, "203.0.113.10") {
		t.Fatal("不包含本机 IP，不能判为指向本机")
	}
	// 读不到本机公网 IP 时一律不认——宁可让用户自己核对，也不能瞎打勾
	if domainPointsToMe([]string{"203.0.113.10"}, "") {
		t.Fatal("本机 IP 为空时不能打勾")
	}
}

// 从 nginx 配置里捞域名：面板自己的目录要捞，重复的要去重。
func TestCollectConfDomains(t *testing.T) {
	old := DataDir
	dir := t.TempDir()
	DataDir = dir
	defer func() { DataDir = old }()

	confDir := filepath.Join(dir, "nginx")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(confDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.conf", "server {\n  listen 80;\n  server_name a.com www.a.com;\n}\n")
	write("b.conf", "server {\n  listen 80;\n  server_name a.com _ 1.2.3.4 sanyi-unbound.invalid;\n}\n")
	write("c.txt", "server_name ignored.test;") // 不是 .conf，不读

	got := collectConfDomains()
	for _, want := range []string{"a.com", "www.a.com"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("没捞到 %s，实际 %v", want, got)
		}
	}
	for _, bad := range []string{"_", "1.2.3.4", "ignored.test", "sanyi-unbound.invalid"} {
		if _, ok := got[bad]; ok {
			t.Fatalf("不该出现 %s，实际 %v", bad, got)
		}
	}
}

// nginx -T 的输出是"文件头 + 正文"交替。这条测试守着解析逻辑：
// 用户抱怨"下拉框里没有明明在跑的域名"，靠的就是把这玩意儿解析对。
func TestParseNginxT(t *testing.T) {
	out := `# configuration file /etc/nginx/nginx.conf:
user nginx;
http {
    include /etc/nginx/conf.d/*.conf;
}
# configuration file /etc/nginx/conf.d/sanyi-shop.conf:
server {
    listen 80;
    server_name shop.example.com www.shop.example.com;
}
# configuration file /etc/nginx/conf.d/bota.conf:
server {
    listen 80 default_server;
    server_name _;
}
server {
    listen 443 ssl;
    server_name 测试.王强.中国;
}
`
	got := parseNginxT(out)
	if got["shop.example.com"] != "sanyi-shop.conf" {
		t.Errorf("shop.example.com 应来自 sanyi-shop.conf，实际 %q", got["shop.example.com"])
	}
	if got["www.shop.example.com"] != "sanyi-shop.conf" {
		t.Errorf("www 别名也要认，实际 %q", got["www.shop.example.com"])
	}
	if got["xn--0zwm56d.xn--41t256b.xn--fiqs8s"] != "bota.conf" {
		t.Errorf("中文域名要转成 ASCII，实际 %v", got)
	}
	if _, bad := got["_"]; bad {
		t.Error("`_` 不是域名，不该进来")
	}
}

// ===== 原 ssl_job_test.go =====
func TestSSLJobStateMachine(t *testing.T) {
	old := sslJob
	sslJob = &sslJobState{}
	defer func() { sslJob = old }()

	if !sslJob.begin("a.example.com") {
		t.Fatal("第一次应该能开始")
	}
	if sslJob.begin("b.example.com") {
		t.Fatal("已经在跑了，第二次必须拒绝")
	}
	sslJob.setStage("正在申请")
	if s := sslJob.snapshot(); s["domain"] != "a.example.com" || s["stage"] != "正在申请" {
		t.Fatalf("状态不对：%v", s)
	}
	sslJob.failWith("a.example.com", "80 端口连不上")
	s := sslJob.snapshot()
	if s["running"].(bool) || s["fail"] != "80 端口连不上" {
		t.Fatalf("失败后状态不对：%v", s)
	}
	if !sslJob.begin("c.example.com") {
		t.Fatal("失败之后应该能重新开始")
	}
	sslJob.succeed("c.example.com", "证书已装好")
	s = sslJob.snapshot()
	if s["running"].(bool) || s["last_domain"] != "c.example.com" {
		t.Fatalf("成功后状态不对：%v", s)
	}
}

// 申请证书的入口只做校验+下单，绝不能在这里同步跑 acme。
func TestSSLApplyRejectsBadInput(t *testing.T) {
	old := sslJob
	sslJob = &sslJobState{}
	defer func() { sslJob = old }()

	cases := []struct {
		body string
		want string
	}{
		{`{}`, "域名不能为空"},
		{`{"domain":"   "}`, "域名不能为空"},
		{`{"domain":"not a domain!"}`, "域名不合法"},
		{`{"domain":"a.example.com","email":"bad-mail"}`, "邮箱格式不对"},
	}
	for _, c := range cases {
		r := adminReq("POST", "/api/ssl/apply")
		r.Body = io.NopCloser(strings.NewReader(c.body))
		rec := httptest.NewRecorder()
		apiSSLApply(rec, r)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s 返回的不是 JSON：%s", c.body, rec.Body.String())
		}
		if resp["code"].(float64) == 0 {
			t.Fatalf("%s 应该被拦下", c.body)
		}
		if msg, _ := resp["msg"].(string); !strings.Contains(msg, c.want) {
			t.Fatalf("%s 提示不对：%s", c.body, msg)
		}
		if sslJob.snapshot()["running"].(bool) {
			t.Fatal("被拦下的请求不该启动后台任务")
		}
	}
}

var _ http.Handler = http.HandlerFunc(apiSSLApply)
