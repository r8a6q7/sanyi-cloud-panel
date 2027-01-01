package panel

import (
	"os"
	"path/filepath"
	"testing"
)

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
