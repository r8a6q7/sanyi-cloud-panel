package panel

import "testing"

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
