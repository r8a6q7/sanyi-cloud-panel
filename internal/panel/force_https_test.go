package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 把证书文件真造出来，让 siteCertFor 认账（它要求两个文件都在盘上）。
func putTestCert(t *testing.T, domain string) {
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
	db.Certs = []SSLCert{{ID: 1, Domain: domain, CertPath: certP, KeyPath: keyP}}
}

// 没证书还开"只让 https"：等于把站关了一半。配置必须保持原样，别跳。
func TestForceHTTPSWithoutCertStaysOn80(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			conf, err := renderNginxConf("demo", "demo.test", "/www/wwwroot/demo", 80, 0, "", true)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "301 https://") {
				t.Fatal("没证书也往 https 跳，用户点开就是一串安全警告")
			}
			if !strings.Contains(conf, "try_files $uri $uri/ =404;") {
				t.Fatal("没证书的站要照常出内容，不该只剩一条跳转")
			}
			if strings.Contains(conf, "443") {
				t.Fatal("没证书却生成了 443 段")
			}
		})
	})
}

// 有证书 + 开了开关：80 上只留续期验证和一条 301。
func TestForceHTTPSWithCertRedirects(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			putTestCert(t, "demo.test")
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", true)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "return 301 https://$host$request_uri;") {
				t.Fatal("开了「只让 https」却没有跳转")
			}
			// 续期验证必须放行：acme 是往站点根写文件再从 80 取回来，
			// 80 全跳走以后续期要么跟丢、要么撞上一张快过期的证书。
			if !strings.Contains(conf, "location ^~ /.well-known/acme-challenge/") {
				t.Fatal("80 段把续期验证也挡了，证书到期续不上")
			}
			if !strings.Contains(conf, "root "+root+";") {
				t.Fatal("续期验证的目录没指到站点根，acme 找不到文件")
			}
			// 只看 80 那一块：443 段里照常要出内容，别被它带偏
			blocks := strings.Split(conf, "# 三亿控云生成")
			var s80 string
			for _, b := range blocks {
				if strings.Contains(b, "listen 80;") {
					s80 = b
				}
			}
			if s80 == "" {
				t.Fatal("找不到 80 段")
			}
			if strings.Contains(s80, "try_files $uri $uri/") {
				t.Fatal("已经全跳 https 了，80 上不该再出内容")
			}
			if !strings.Contains(s80, "server_name demo.test www.demo.test;") {
				t.Fatal("80 段没写对域名，跳过去会落到别人的站上")
			}
			if !strings.Contains(conf, "listen 443 ssl;") {
				t.Fatal("开了「只让 https」却没有 443 段，跳过去也是打不开")
			}
		})
	})
}

// 开关关着的时候就是老样子：80 正常出内容，https 能开就开。
func TestForceHTTPSOffKeepsPlain80(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			putTestCert(t, "demo.test")
			conf, err := renderNginxConf("demo", "demo.test", "/www/wwwroot/demo", 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "301 https://") {
				t.Fatal("开关没开却自动跳 https 了")
			}
			if !strings.Contains(conf, "listen 80;") || !strings.Contains(conf, "listen 443 ssl;") {
				t.Fatal("80 和 443 都要在")
			}
		})
	})
}

// 站点根自己放了 404.html，就让它当找不到页面时给的那一页。
func TestRenderUsesSiteOwn404Page(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "404.html"), []byte("自己的404"), 0o644); err != nil {
				t.Fatal(err)
			}
			conf, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "error_page 404 /404.html;") {
				t.Fatal("站点根有 404.html 却没用上")
			}
		})
	})
}

// 没有 404.html 的站绝不能写这条：指向不存在的文件，nginx 会一路 404 下去。
func TestRenderSkips404PageWhenMissing(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			root := t.TempDir()
			conf, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "error_page 404") {
				t.Fatal("没有 404.html 却写了 error_page")
			}
		})
	})
}

// WordPress 这类跑 PHP 的站，404 是程序自己算出来渲染的，
// 硬塞一只 html 会把人家那只顶掉。
func TestRenderKeepsPHP404Alone(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			ver := firstRunningPHPVersion()
			if ver == "" {
				t.Skip("这台机器没装 PHP，跳过")
			}
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "404.html"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			conf, err := renderNginxConf("wp", "wp.test", root, 80, 1, ver, false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(conf, "error_page 404") {
				t.Fatal("PHP 站被塞了静态 404，WordPress 自己的 404 页会看不见")
			}
		})
	})
}
