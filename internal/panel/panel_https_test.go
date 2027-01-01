package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 验证阶段只开 80，绝不能提前把 443 写进去：证书还没到手，写了 nginx 直接就起不来。
func TestPanelNginxStageOne(t *testing.T) {
	conf := panelNginxStageOne("panel.example.com")
	for _, want := range []string{
		"listen 80;",
		"server_name panel.example.com;",
		"/.well-known/acme-challenge/",
		"proxy_pass http://127.0.0.1:",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("验证阶段配置缺了关键行 %q\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "listen 443") {
		t.Fatalf("验证阶段不该出现 443，证书还没签下来\n%s", conf)
	}
}

// 完整配置必须四件事齐全：80 跳转、443 证书、反代头、上传大小。
func TestPanelNginxFull(t *testing.T) {
	conf := panelNginxFull("panel.example.com", "/data/ssl/_panel/fullchain.pem", "/data/ssl/_panel/key.pem")
	for _, want := range []string{
		"listen 80;",
		"listen 443 ssl;",
		"return 301 https://$host$request_uri;",
		"ssl_certificate     /data/ssl/_panel/fullchain.pem;",
		"ssl_certificate_key /data/ssl/_panel/key.pem;",
		"proxy_set_header X-Forwarded-Proto $scheme;",
		"proxy_set_header X-Real-IP $remote_addr;",
		"client_max_body_size 2048m;",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("完整配置缺了关键行 %q\n%s", want, conf)
		}
	}
}

// 自签证书要能真的生成出来，并且带 SAN——没有 SAN 的证书现代浏览器直接拒收。
func TestSelfSignedCert(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("本机没有 openssl，跳过")
	}
	old := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = old }()

	certPath, keyPath, err := selfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("自签失败：%v", err)
	}
	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("证书没落盘：%v", err)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("私钥没落盘：%v", err)
	}
	fi, err := os.Stat(keyPath)
	if err == nil && fi.Mode().Perm() != 0o600 {
		t.Fatalf("私钥权限应该是 0600，实际 %o", fi.Mode().Perm())
	}
	// 证书里必须带 IP SAN，否则浏览器不认
	out, err := exec.Command("openssl", "x509", "-in", certPath, "-noout", "-text").Output()
	if err != nil {
		t.Fatalf("读不出证书内容：%v", err)
	}
	if !strings.Contains(string(out), "IP Address:127.0.0.1") {
		t.Fatalf("证书里没有 IP SAN，浏览器会拒收\n%s", string(out))
	}
}

// 证书路径要落在数据目录下，别写到系统别的角落。
func TestPanelSSLDir(t *testing.T) {
	old := DataDir
	DataDir = "/tmp/sanyi-test-data"
	defer func() { DataDir = old }()
	want := filepath.Join("/tmp/sanyi-test-data", "ssl", "_panel")
	if got := panelSSLDir(); got != want {
		t.Fatalf("证书目录应该是 %s，实际 %s", want, got)
	}
}

// 域名比较要忽略大小写和 www 前缀，否则 www.a.com 和 a.com 会被当成两个站，
// 面板就会和网站抢同一个域名。
func TestSameDomain(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"sishuix.com", "sishuix.com", true},
		{"SISHUIX.com", "sishuix.com", true},
		{"www.sishuix.com", "sishuix.com", true},
		{"sishuix.com", "www.sishuix.com", true},
		{"panel.sishuix.com", "sishuix.com", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := sameDomain(c.a, c.b); got != c.want {
			t.Fatalf("sameDomain(%q,%q)=%v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}
