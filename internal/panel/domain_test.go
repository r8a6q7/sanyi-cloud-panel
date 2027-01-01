package panel

import (
	"testing"
)

// ===== 原 domain_conflict_test.go =====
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

// ===== 原 domain_test.go =====

// 两个站绑同一个域名时，nginx 只认第一个，另一个永远不生效。
// 这种问题用户很难自己看出来（页面显示一切正常），所以必须在保存时就拦住。
func TestDomainTakenBlocksDuplicate(t *testing.T) {
	old := db
	defer func() { db = old }()
	if db == nil {
		db = &Store{}
	}
	db.Sites = []Site{
		{ID: 1, Name: "a", Domain: "foo.com"},
		{ID: 2, Name: "b", Domain: "bar.com"},
	}

	if why := domainTaken("foo.com", 0); why == "" {
		t.Fatal("新建时撞域名没拦住")
	}
	if why := domainTaken("FOO.com", 0); why == "" {
		t.Fatal("大小写不同也要算同一个域名")
	}
	if why := domainTaken("foo.com", 1); why != "" {
		t.Fatal("改自己的站、域名没变，不该拦")
	}
	if why := domainTaken("new.com", 0); why != "" {
		t.Fatal("没被占的域名不该拦")
	}
	if why := domainTaken("", 0); why != "" {
		t.Fatal("域名留空（自动生成）不该拦")
	}
}
