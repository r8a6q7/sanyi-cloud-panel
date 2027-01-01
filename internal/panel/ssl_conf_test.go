package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// "申请证书成功，已经装好"这句话，只有在站点配置真的引用了这张证书之后才算数。
// 只登记台账不改配置的话，用户点完去开 https 是连不上的。
func TestRenderNginxConfAdds443WhenCertExists(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			certP := filepath.Join(dir, "fullchain.pem")
			keyP := filepath.Join(dir, "key.pem")
			_ = os.WriteFile(certP, []byte("x"), 0o600)
			_ = os.WriteFile(keyP, []byte("x"), 0o600)

			conf, err := renderNginxConf("demo", "demo.test", "/www/wwwroot/demo", 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "443") {
				t.Fatal("没证书却生成了 443 段")
			}

			db.Certs = []SSLCert{{ID: 1, Domain: "demo.test", CertPath: certP, KeyPath: keyP}}
			conf2, err := renderNginxConf("demo", "demo.test", "/www/wwwroot/demo", 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf2, "listen 443 ssl;") {
				t.Fatal("有证书却没生成 443 段，https 根本不会通")
			}
			if !strings.Contains(conf2, certP) || !strings.Contains(conf2, keyP) {
				t.Fatal("443 段没引用证书文件")
			}
			// 80 段必须还在：http 还要能访问、ACME 续期也要走 80
			if !strings.Contains(conf2, "listen 80;") {
				t.Fatal("加了 https 就把 80 弄丢了")
			}
		})
	})
}

// 台账里有证书、文件却被删了：配置里绝不能引用不存在的路径，
// 否则 nginx -t 失败，整台机器所有站点一起起不来。
func TestRenderNginxConfSkipsMissingCertFiles(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = []SSLCert{{ID: 1, Domain: "demo.test",
				CertPath: "/nonexistent/fullchain.pem", KeyPath: "/nonexistent/key.pem"}}
			conf, err := renderNginxConf("demo", "demo.test", "/www/wwwroot/demo", 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "ssl_certificate") {
				t.Fatal("证书文件都不在了还写进配置，nginx -t 会炸，全机站点跟着挂")
			}
		})
	})
}
