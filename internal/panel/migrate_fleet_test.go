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

// 整机搬迁比单站导入更危险：一次动的是整台机器的所有站。
// 所以这里测的全是"宁可少搬，也不能搬错/搬坏"的边界。

func TestReadFleetManifest(t *testing.T) {
	good := `{"format":"sanyi-migrate-1","from":"old-box","sites":[{"name":"a.com","domains":["a.com"],"root":"/www/wwwroot/a.com","php":"83","dbs":["sanyi_a"],"cert":1}],"dbs":[{"name":"sanyi_a","file":"dbs/sanyi_a.sql.gz"}]}`

	// 1) 根目录直接有清单
	d1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(d1, "manifest.json"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	mf, dir, err := readFleetManifest(d1)
	if err != nil || mf == nil {
		t.Fatalf("根目录有清单却读不出来：%v", err)
	}
	if len(mf.Sites) != 1 || mf.Sites[0].Name != "a.com" || dir != d1 {
		t.Fatalf("读出来的内容不对：%+v dir=%s", mf, dir)
	}

	// 2) 旧面板的包习惯多套一层目录
	d2 := t.TempDir()
	inner := filepath.Join(d2, "sanyi-migrate-20261214")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "manifest.json"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if mf2, dir2, err := readFleetManifest(d2); err != nil || mf2 == nil || dir2 != inner {
		t.Fatalf("套一层目录就读不出来：%v dir=%s", err, dir2)
	}

	// 3) format 不是我们的：不能硬导
	d3 := t.TempDir()
	other := `{"format":"someone-else","sites":[{"name":"x"}]}`
	if err := os.WriteFile(filepath.Join(d3, "manifest.json"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readFleetManifest(d3); err == nil {
		t.Fatal("别人的格式也被认成整机包了，会导出一堆乱七八糟的东西")
	}

	// 4) 完全没有清单
	if _, _, err := readFleetManifest(t.TempDir()); err == nil {
		t.Fatal("空目录也返回成功？")
	}
}

func TestPickFleetDomain(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"a.com"}, "a.com"},
		{[]string{"A.COM", "www.a.com"}, "a.com"},
		{[]string{"_"}, ""},                  // 默认站，不是域名
		{[]string{"*.a.com"}, ""},            // 通配符不能当站点域名
		{[]string{"a.com:8080"}, ""},         // 带端口
		{[]string{"1.2.3.4"}, "1.2.3.4"},     // IP 可以
		{[]string{"", "  ", "b.cn"}, "b.cn"}, // 空的跳过
		{[]string{"not a domain"}, ""},       // 中间有空格
		{[]string{}, ""},                     // 压根没写
	}
	for _, c := range cases {
		got := pickFleetDomain(fleetSiteIn{Domains: c.in})
		if got != c.want {
			t.Errorf("pickFleetDomain(%v) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

func TestFleetTaken(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{ID: 1, Name: "a.com", Domain: "a.com"}}
		db.Dbs = []Database{{ID: 1, Name: "sanyi_a"}}

		if !fleetNameTaken("a.com") {
			t.Error("同名站没认出来，会覆盖用户的站")
		}
		if !fleetNameTaken("A.COM") {
			t.Error("大小写不同也是同一个站")
		}
		if fleetNameTaken("b.com") {
			t.Error("不存在的站被当成冲突了")
		}
		if !fleetDomainTaken("a.com") {
			t.Error("同域名没拦住，nginx 两个 server 抢同一域名")
		}
		if fleetDomainTaken("") {
			t.Error("空域名不该算冲突（按 IP 访问的站很常见）")
		}
		if !fleetDBTaken("sanyi_a") {
			t.Error("同名库没拦住，导入会撞库名已存在")
		}
		if fleetDBTaken("sanyi_b") {
			t.Error("不存在的库被当成冲突了")
		}
	})
}

// 造一对自签证书，返回证书 PEM 和私钥 PEM。
func mkSelfSigned(t *testing.T, cn string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return string(certPEM), string(keyPEM)
}

func TestImportBtCert(t *testing.T) {
	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	withTestDB(t, func() {
		certPEM, keyPEM := mkSelfSigned(t, "a.com")

		// 1) 缺私钥：必须拒绝，不能只装半个
		d1 := t.TempDir()
		_ = os.WriteFile(filepath.Join(d1, "fullchain.pem"), []byte(certPEM), 0o600)
		if _, err := importBtCert(d1, "a.com"); err == nil {
			t.Fatal("只有证书没有私钥也装上了？")
		}

		// 2) 证书和私钥不是一对：必须拒绝
		//    装错了 nginx -t 过不了，整台机器的所有站一起起不来
		_, key2 := mkSelfSigned(t, "b.com")
		d2 := t.TempDir()
		_ = os.WriteFile(filepath.Join(d2, "fullchain.pem"), []byte(certPEM), 0o600)
		_ = os.WriteFile(filepath.Join(d2, "privkey.pem"), []byte(key2), 0o600)
		if _, err := importBtCert(d2, "a.com"); err == nil {
			t.Fatal("私钥和证书不是一对也被装了，这会把 nginx 弄崩")
		}

		// 3) 正常一对：装上、落盘、进台账
		d3 := t.TempDir()
		_ = os.WriteFile(filepath.Join(d3, "fullchain.pem"), []byte(certPEM), 0o600)
		_ = os.WriteFile(filepath.Join(d3, "privkey.pem"), []byte(keyPEM), 0o600)
		if _, err := importBtCert(d3, "a.com"); err != nil {
			t.Fatalf("正常证书装不上：%v", err)
		}
		cp := filepath.Join(sslDirFor("a.com"), "fullchain.pem")
		kp := filepath.Join(sslDirFor("a.com"), "key.pem")
		if _, err := os.Stat(cp); err != nil {
			t.Fatal("证书没落到 ssl 目录")
		}
		// 旧面板叫 privkey.pem，我们统一叫 key.pem
		if _, err := os.Stat(kp); err != nil {
			t.Fatal("私钥没按我们的命名 key.pem 落盘")
		}
		found := false
		for _, c := range db.Certs {
			if c.Domain == "a.com" && c.Status == "valid" && c.CertPath == cp {
				found = true
			}
		}
		if !found {
			t.Fatal("证书装上了但没进台账，SSL 页看不到")
		}

		// 4) 同一个域名再导一次：更新那一条，不该堆两条
		if _, err := importBtCert(d3, "a.com"); err != nil {
			t.Fatalf("重复导入报错了：%v", err)
		}
		n := 0
		for _, c := range db.Certs {
			if strings.EqualFold(c.Domain, "a.com") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("同域名证书堆了 %d 条，SSL 页会重复显示", n)
		}
	})
}

func TestFleetDBSkip(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{{ID: 1, Name: "in_ledger"}}
		real := map[string]bool{"really_there": true}

		if why := fleetDBSkip("in_ledger", real); why == "" {
			t.Error("台账里有的库没跳过，导入会撞库名已存在")
		}
		// 台账没有、数据库里真有——这是最容易漏的一种：用户以前手工建过库
		if why := fleetDBSkip("really_there", real); why == "" {
			t.Error("数据库里真有的库没跳过，会把现有数据灌进去")
		}
		if why := fleetDBSkip("brand_new", real); why != "" {
			t.Errorf("新库被当成冲突了：%s", why)
		}
		// 查不到真实库列表时（数据库挂了），只能靠台账判断，不能因为这个直接全跳过
		if why := fleetDBSkip("brand_new", nil); why != "" {
			t.Errorf("真实列表不可用时不该拦新库：%s", why)
		}
	})
}
