package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
