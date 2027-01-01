package panel

import (
	"strings"
	"testing"
)

// parseNginxTLSBlocks 是"加密锁那一格"的地基：切错了，列表就会瞎报。
func TestParseNginxTLSBlocks(t *testing.T) {
	out := strings.Join([]string{
		"# configuration file /etc/nginx/nginx.conf:",
		"http {",
		"    # configuration file /etc/nginx/conf.d/demo1-tls.conf:",
		"    server {",
		"        listen 80;",
		"        server_name _;",
		"        root /www/wwwroot/demo1;",
		"    }",
		"    server {",
		"        listen 443 ssl;",
		"        server_name demo1.com www.demo1.com;",
		"        root /www/wwwroot/demo1;",
		"        ssl_certificate /var/lib/sanyi-panel/ssl/demo/fullchain.pem;",
		"        ssl_certificate_key /var/lib/sanyi-panel/ssl/demo/privkey.pem;",
		"        location / {",
		"            try_files $uri $uri/ =404;",
		"        }",
		"    }",
		"}",
	}, "\n")

	blocks := parseNginxTLSBlocks(out)
	if len(blocks) != 2 {
		t.Fatalf("应该切出 2 个 server 块，实际 %d：%+v", len(blocks), blocks)
	}
	plain, tls := blocks[0], blocks[1]
	if plain.has443 || plain.cert != "" {
		t.Fatalf("80 那个块不该有 443/证书：%+v", plain)
	}
	if plain.root != "/www/wwwroot/demo1" {
		t.Fatalf("根目录没认出来：%q", plain.root)
	}
	if !tls.has443 {
		t.Fatalf("443 没认出来：%+v", tls)
	}
	if tls.cert != "/var/lib/sanyi-panel/ssl/demo/fullchain.pem" {
		t.Fatalf("证书路径没认出来：%q", tls.cert)
	}
	if len(tls.names) != 2 || tls.names[0] != "demo1.com" || tls.names[1] != "www.demo1.com" {
		t.Fatalf("server_name 没切干净：%v", tls.names)
	}
	if tls.file != "demo1-tls.conf" {
		t.Fatalf("来源文件名不对：%q", tls.file)
	}
}

// 配置里没写 443 的站，不能被当成有证书。
func TestParseNginxTLSBlocksNoTLS(t *testing.T) {
	out := "# configuration file /etc/nginx/conf.d/sanyi-a.conf:\nserver {\n    listen 80;\n    server_name a.com;\n}\n"
	blocks := parseNginxTLSBlocks(out)
	if len(blocks) != 1 || blocks[0].has443 {
		t.Fatalf("不该识别出 443：%+v", blocks)
	}
}
