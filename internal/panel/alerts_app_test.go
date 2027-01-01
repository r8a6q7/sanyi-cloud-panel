package panel

// 应用探活告警：后面那个程序没在跑，首页要说出来。
// 这是真机上最容易翻车、又最安静的一种：nginx 正常、证书正常、站点正常，
// 只有访客点进去看到 502。

import (
	"net"
	"strings"
	"testing"
)

// freePort 拿一个当前没人听的端口号。
func deadPortAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestAlertAppsReportsDeadPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	live := ln.Addr().String()
	dead := deadPortAddr(t)

	apps := []App{
		{Name: "order", Domain: "order.example.com", Target: live},
		{Name: "crm", Domain: "crm.example.com", Target: dead},
	}
	got := alertApps(apps)
	if len(got) != 1 {
		t.Fatalf("应当只有 crm 报一条，实际 %d 条：%+v", len(got), got)
	}
	a := got[0]
	if a.Key != "app:crm" || a.Level != stError {
		t.Fatalf("告警条目不对：%+v", a)
	}
	if a.Page != "/hosting" {
		t.Fatalf("要去应用页处理，实际：%s", a.Page)
	}
	// 详情里要有域名和它连的地址：用户照着这两样就能判断是自己把程序停了还是程序崩了
	for _, want := range []string{"crm.example.com", dead, "502"} {
		if !strings.Contains(a.Detail, want) {
			t.Fatalf("详情里少了「%s」：%s", want, a.Detail)
		}
	}
}
