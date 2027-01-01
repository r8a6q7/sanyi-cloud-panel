package panel

// 「让 www 当主地址」的测试。
//
// 要守住的三条：
//  1. 勾上以后，主配置只认 www，裸域另开一个 server 301 过去，路径原样带过去；
//  2. 不勾的站，配置跟以前一个字都不能差；
//  3. 没证书 / 证书只管一个名字时，保存就得拦下来，不能让人点完才发现半截打不开。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreferWWWBlocks(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "example.com", []string{"example.com", "www.example.com"})
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "example.com", root, 80, 0, "", true,
				nginxOpts{PreferWWW: 1})
			if err != nil {
				t.Fatal(err)
			}
			// 主块只认 www：老写法 "example.com www.example.com" 不许再出现
			if strings.Contains(conf, "server_name example.com www.example.com;") {
				t.Fatal("勾了跳转，主块还同时认裸域，等于两套并行")
			}
			if !strings.Contains(conf, "server_name www.example.com;") {
				t.Fatal("主块应该只认 www")
			}
			// 裸域那一个 server 要 301 到 www，且把路径带走
			if !strings.Contains(conf, "return 301 https://www.example.com$request_uri;") {
				t.Fatal("裸域没有跳到 www，或者把路径丢了")
			}
			// 裸域在 80 和 443 上各要有一个 server
			if n := strings.Count(conf, "server_name example.com;"); n != 2 {
				t.Fatalf("裸域应该有 80 和 443 两个 server，实际 %d 个", n)
			}
			// 续期验证必须放行两处（主块 80 + 裸域块 80），不然续期抓不到文件
			if n := strings.Count(conf, "/.well-known/acme-challenge/"); n != 2 {
				t.Fatalf("续期验证路径应该放行两次（主块和裸域块），实际 %d 处", n)
			}
		})
	})
}

func TestPreferWWWOffKeepsOldShape(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "example.com", []string{"example.com", "www.example.com"})
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "example.com", root, 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "server_name example.com www.example.com;") {
				t.Fatal("没勾跳转的站，还是两个地址都能开，写法不能改")
			}
			if strings.Contains(conf, "www.example.com$request_uri") {
				t.Fatal("没勾跳转却出现了跳到 www 的 301")
			}
		})
	})
}

// 没证书也开了跳转（比如证书后来被删了）：裸域只能在同一协议内挪过去，
// 不许凭空生成 443 段——那会让 nginx 直接起不来。
func TestPreferWWWWithoutCertStaysHTTP(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			conf, err := renderNginxConf("demo", "example.com", t.TempDir(), 80, 0, "", true,
				nginxOpts{PreferWWW: 1})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "return 301 http://www.example.com$request_uri;") {
				t.Fatal("没证书时裸域应该挪到 http 的 www")
			}
			if strings.Contains(conf, "listen 443") {
				t.Fatal("没证书绝不能生成 443 段")
			}
		})
	})
}

func TestPreferWWWIgnoredOnOtherPort(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "example.com", []string{"example.com", "www.example.com"})
			conf, err := renderNginxConf("demo", "example.com", t.TempDir(), 8081, 0, "", false,
				nginxOpts{PreferWWW: 1})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "www.example.com$request_uri") {
				t.Fatal("靠端口访问的站不该出现域名跳转")
			}
		})
	})
}

// 站长填的就是 www.sishuix.com：照样认，裸域那头跳过来。
func TestPreferWWWDomainAlreadyWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "www.example.com", []string{"www.example.com", "example.com"})
			conf, err := renderNginxConf("demo", "www.example.com", t.TempDir(), 80, 0, "", false,
				nginxOpts{PreferWWW: 1})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "return 301 http://www.example.com$request_uri;") {
				t.Fatal("绑的是 www，裸域也要跳过来")
			}
			if !strings.Contains(conf, "server_name example.com;") {
				t.Fatal("裸域那个 server 没生成")
			}
			// 不能补出 www.www
			if strings.Contains(conf, "www.www.") {
				t.Fatal("补出了 www.www")
			}
		})
	})
}

func TestCheckPreferWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			mkCert := func(domain string, names []string) SSLCert {
				cp := filepath.Join(dir, domain+"-cert.pem")
				kp := filepath.Join(dir, domain+"-key.pem")
				if err := os.WriteFile(cp, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(kp, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return SSLCert{Domain: domain, Domains: names, CertPath: cp, KeyPath: kp}
			}
			// 只管一个名字的证书
			one := mkCert("one.com", []string{"one.com"})
			// 两个名字都管的证书
			two := mkCert("two.com", []string{"two.com", "www.two.com"})

			db.Certs = []SSLCert{one, two}

			cases := []struct {
				name string
				site Site
				want int
				hit  string // 期望拦人理由里出现的关键词，空表示放行
			}{
				{"关着不用校验", Site{Domain: "", Port: 80}, 0, ""},
				{"没绑域名", Site{Domain: "", Port: 80}, 1, "还没绑域名"},
				{"走的是别的端口", Site{Domain: "two.com", Port: 8081}, 1, "端口"},
				{"一张证书都没有", Site{Domain: "none.com", Port: 80}, 1, "还没有 https 证书"},
				{"证书只管一个名字", Site{Domain: "one.com", Port: 80}, 1, "只管一个名字"},
				{"两个名字都有", Site{Domain: "two.com", Port: 80}, 1, ""},
				{"绑的就是 www", Site{Domain: "www.two.com", Port: 80}, 1, ""},
			}
			for _, c := range cases {
				got := checkPreferWWW(c.site, c.want)
				if c.hit == "" {
					if got != "" {
						t.Errorf("%s：应该放行，却被拦了（%s）", c.name, got)
					}
					continue
				}
				if !strings.Contains(got, c.hit) {
					t.Errorf("%s：拦人理由里应该有「%s」，实际 %q", c.name, c.hit, got)
				}
			}
		})
	})
}

// TestPreferApex 反方向：裸域当唯一地址，www 301 跳过来。
// 用户填的是裸域名时（一条龙里最常见），就得按这个方向归一，
// 不能一律把人推到 www 去。
func TestPreferApex(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "example.com", []string{"example.com", "www.example.com"})
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "example.com", root, 80, 0, "", true,
				nginxOpts{PreferWWW: 2})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "server_name example.com www.example.com;") {
				t.Fatal("归一开着，主块不该同时认两个名字")
			}
			if !strings.Contains(conf, "server_name example.com;") {
				t.Fatal("主块应该只认裸域")
			}
			if !strings.Contains(conf, "return 301 https://example.com$request_uri;") {
				t.Fatal("www 没跳回裸域，或者把路径丢了")
			}
			if n := strings.Count(conf, "server_name www.example.com;"); n != 2 {
				t.Fatalf("www 应该有一个 80 和一个 443 的跳转块，实际 %d 个", n)
			}
			if n := strings.Count(conf, "return 301 https://example.com$request_uri;"); n != 2 {
				t.Fatalf("80 和 443 都该跳回裸域，实际 %d 处", n)
			}
			if n := strings.Count(conf, "/.well-known/acme-challenge/"); n != 2 {
				t.Fatalf("续期验证路径应该放行两次，实际 %d 处", n)
			}
		})
	})
}

// 站点台账里本来就是 www.example.com 的，归一方向也要能反过来算。
func TestPreferApexFromWWWDomain(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			putMultiCert(t, "www.example.com", []string{"example.com", "www.example.com"})
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "www.example.com", root, 80, 0, "", true,
				nginxOpts{PreferWWW: 2})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "server_name example.com;") {
				t.Fatal("主块应该只认裸域")
			}
			if !strings.Contains(conf, "return 301 https://example.com$request_uri;") {
				t.Fatal("www 没跳回裸域")
			}
		})
	})
}
