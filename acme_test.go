package main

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
		"NXDOMAIN looking up AAAA":         "域名解析有问题",
		"too many rate limit":              "限流",
		"some unknown weird error":         "证书没申请成功",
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
	if !strings.Contains(vf, nb.Format("2006-01-02")) || !strings.Contains(vt, na.Format("2006-01-02")) {
		t.Errorf("有效期不对: %q 至 %q", vf, vt)
	}
	if got := certStatusByExpiry(vt); got != "valid" {
		t.Errorf("状态应为 valid，实际 %q", got)
	}
}
