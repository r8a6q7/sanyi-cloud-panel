package main

// 建站时的域名冲突判定：站点侧必须也查应用。
//
// 真机复现（2026-12-29，测试机 7475）：先建应用绑 dup.t1.wq.cn（成功），
// 再建站填同一个域名（也成功）——两份 server 抢同一个 server_name，
// nginx -t 不报错，最后谁生效看配置顺序。应用侧 appDomainConflict 是
// 双向查的，站点侧 domainTaken 当时只遍历站点。这个测试把那半边钉住。

import (
	"testing"
)

func TestDomainTakenAlsoSeesApps(t *testing.T) {
	oldDB := db
	defer func() { db = oldDB }()
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	db.Apps = []App{{ID: 1, Name: "order", Domain: "dup.example.com"}}

	cases := []struct {
		domain string
		want   bool // true = 必须被拦
		desc   string
	}{
		{"dup.example.com", true, "和应用主域名完全相同"},
		{"www.dup.example.com", true, "应用连 www 变体一起占"},
		{"DUP.EXAMPLE.COM", true, "大小写不算区别"},
		{"other.example.com", false, "不相干的域名不能误伤"},
		{"dup2.example.com", false, "前缀相近但不是一个域名"},
	}
	for _, c := range cases {
		got := domainTaken(c.domain, 0)
		if c.want && got == "" {
			t.Fatalf("%s：域名 %s 应该被拦，实际放过了", c.desc, c.domain)
		}
		if !c.want && got != "" {
			t.Fatalf("%s：域名 %s 不该被拦，实际返回「%s」", c.desc, c.domain, got)
		}
	}

	// 反方向再确认一遍：应用侧本来就会拦站点，别在修站点侧时把那边改坏。
	if why := appDomainConflict("dup.example.com", 0); why == "" {
		t.Fatalf("应用侧应该认出站点/应用已占用，实际放过了")
	}
}
