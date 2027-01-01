package panel

// 无域名站点必须能拿 IP 直接打开：小白没有域名，这是能不能用起来的分水岭。
// 这些测试钉住"谁占 80 默认位、谁必须走独立端口"的规则，防止以后改回去。

import (
	"net/http"
	"strings"
	"testing"
)

func mustReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	r, err := http.NewRequest("GET", raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func withEmptyStore(t *testing.T) {
	t.Helper()
	old := db
	db = &Store{}
	t.Cleanup(func() { db = old })
}

// 唯一一个无域名站：配置里必须有 default_server，server_name 用 _，
// 这样用户直接输 IP 就能打开它。
func TestUnboundSiteTakesDefault80(t *testing.T) {
	withEmptyStore(t)
	c, err := renderNginxConf("demo", "", "/www/wwwroot/demo", 80, 0, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "listen 80 default_server;") {
		t.Fatalf("唯一的无域名站没占 80 默认位，IP 访问会落到兜底页：\n%s", c)
	}
	if !strings.Contains(c, "server_name _;") {
		t.Fatalf("无域名站的 server_name 必须是 _：\n%s", c)
	}
	if strings.Contains(c, "www.") {
		t.Fatalf("无域名站不该再拼 www 域名：\n%s", c)
	}
}

// 第二个无域名站不能也抢 80 默认位，否则 nginx -t 直接失败、整机站全挂。
func TestSecondUnboundSiteNotDefault(t *testing.T) {
	withEmptyStore(t)
	db.Sites = []Site{{ID: 1, Name: "first", Port: 80, Status: 1}}
	c, err := renderNginxConf("second", "", "/www/wwwroot/second", 80, 0, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c, "default_server") {
		t.Fatalf("第二个无域名站不能抢默认位：\n%s", c)
	}
}

// 有域名的站永远按域名匹配，不能被当成 IP 默认站。
func TestDomainSiteNeverDefault(t *testing.T) {
	withEmptyStore(t)
	c, err := renderNginxConf("a", "a.com", "/www/wwwroot/a", 80, 0, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c, "default_server") {
		t.Fatalf("有域名的站不该占 default_server：\n%s", c)
	}
	if !strings.Contains(c, "server_name a.com www.a.com;") {
		t.Fatalf("域名站 server_name 不对：\n%s", c)
	}
}

// 停用的无域名站不算数，不能挡住别人占默认位。
func TestStoppedUnboundSiteDoesNotBlock(t *testing.T) {
	withEmptyStore(t)
	db.Sites = []Site{{ID: 1, Name: "stopped", Port: 80, Status: 0}}
	c, err := renderNginxConf("live", "", "/www/wwwroot/live", 80, 0, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "default_server") {
		t.Fatalf("停用站不该占着默认位不放：\n%s", c)
	}
}

// 访问地址：有域名走域名；没域名用请求主机 + 端口，80 不带端口。
func TestAccessURLFor(t *testing.T) {
	r := mustReq(t, "http://203.0.113.9:8888/api/sites")
	if got := accessURLFor(r, "a.com", 80); got != "http://a.com/" {
		t.Fatalf("域名站地址不对：%s", got)
	}
	if got := accessURLFor(r, "", 80); got != "http://203.0.113.9/" {
		t.Fatalf("80 端口不该带端口号：%s", got)
	}
	if got := accessURLFor(r, "", 8081); got != "http://203.0.113.9:8081/" {
		t.Fatalf("独立端口地址不对：%s", got)
	}
}
