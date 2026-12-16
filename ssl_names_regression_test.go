package main

// 复核补的回归测试：这一版改了三处「证书名单」的边界，
// 每一处坏掉都不会在页面上报错，只会让 https 某天悄悄失效。
// 所以逐条钉住。

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
				nginxOpts{PreferWWW: true})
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
