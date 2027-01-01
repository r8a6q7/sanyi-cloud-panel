package panel

// 证书"到底覆盖了哪几个名字"这套判定的回归测试。
//
// 起因（2026-12-28 真机核实）：申请名单里带了 www，返回消息也写着两个名字，
// 但机器上那张证书的 SAN 里只有主域名。用户以为 www 也有锁，访客一打开是
// 证书不匹配的红页面。这里钉住三条边界：以证书文件里的 SAN 为准、少签的名字
// 要说出来、申请前只在"完全没有解析记录"时才剔名字（超时不剔、指向别处不剔）。

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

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
