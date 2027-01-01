package main

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// 报错必须翻成人话：用户看不懂 "a duplicate default server for 0.0.0.0:80 in ..."，
// 也不知道该动哪个文件。这条测试守着"别把英文原文甩出去"。
func TestExplainNginxErr(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // 必须出现的关键信息
	}{
		{
			"重复默认站",
			`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-mywp.conf:3`,
			"默认位",
		},
		{
			"证书没了",
			`nginx: [emerg] cannot load certificate "/var/lib/sanyi-panel/ssl/x/fullchain.pem": BIO_new_file() failed`,
			"证书",
		},
		{
			"老版本指令",
			`nginx: [emerg] unknown directive "http3" in /etc/nginx/conf.d/a.conf:2`,
			"版本太老",
		},
		{
			"目录不存在",
			`nginx: [emerg] open() "/www/wwwroot/gone/index.html" failed (2: No such file or directory)`,
			"不存在",
		},
		{
			"端口被占",
			`nginx: [emerg] bind() to 0.0.0.0:80 failed (98: Address already in use)`,
			"占",
		},
		{
			"listen 后面写了非端口（别的工具的坏配置）",
			`nginx: [emerg] host not found in "abc" of the "listen" directive in /etc/nginx/conf.d/zz-bad.conf:1`,
			"zz-bad.conf 第 1 行",
		},
	}
	for _, c := range cases {
		got := explainNginxErr(c.in)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s：没翻译到位，想要含 %q，实际 %q", c.name, c.want, got)
		}
		if got == c.in {
			t.Errorf("%s：直接把原文返回了", c.name)
		}
	}
	// 认不出来的也不能是空的、不能是整段日志
	if got := explainNginxErr("nginx: [emerg] something weird\n第二行\n第三行"); strings.Contains(got, "\n") {
		t.Errorf("认不出的错误也只该给一行，实际 %q", got)
	}
}

// 孤儿配置的判断标准：系统目录里的 sanyi-xxx.conf，台账里没有 xxx 这个站。
func TestSiteExistsByName(t *testing.T) {
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = oldDB })
	db.Sites = []Site{{Name: "shop"}, {Name: "Blog"}}
	if !siteExistsByName("shop") {
		t.Error("shop 在台账里，应该判为存在")
	}
	if !siteExistsByName("blog") {
		t.Error("名字大小写不该影响判断")
	}
	if siteExistsByName("mywp") {
		t.Error("mywp 不在台账里，应该判为孤儿")
	}
}

// 应用托管的反代配置也发在 /etc/nginx/conf.d，叫 sanyi-app-<应用名>.conf。
// 以前它会被当成"上一版留下的旧站配置"报出来，用户一清，应用当场 502
// （服务的进程还在跑，反而更难查）。
func TestFindOrphanConfsAppConf(t *testing.T) {
	withTestStore(t)
	dir := t.TempDir()
	old := systemNginxConfDir
	systemNginxConfDir = dir
	t.Cleanup(func() { systemNginxConfDir = old })

	isoWrite(t, filepath.Join(dir, "sanyi-myblog.conf"), "server{}")
	isoWrite(t, filepath.Join(dir, "sanyi-app-shop.conf"), "server{}")
	isoWrite(t, filepath.Join(dir, "sanyi-app-gone.conf"), "server{}")
	isoWrite(t, filepath.Join(dir, "sanyi-default.conf"), "server{}")

	db.Sites = []Site{{ID: 1, Name: "myblog"}}
	db.Apps = []App{{ID: 1, Name: "shop"}}

	got := findOrphanConfs()
	if len(got) != 1 {
		t.Fatalf("只该报应用已经不在了的那一份，实际 %d 条：%+v", len(got), got)
	}
	if got[0].File != "sanyi-app-gone.conf" || got[0].Kind != "app" || got[0].Name != "gone" {
		t.Fatalf("认出来的东西不对：%+v", got[0])
	}

	// 台账里没有的应用配置，清理前再核一次仍然算孤儿；台账里回来的就不算
	req := httptest.NewRequest("GET", "/api/sites/orphans", nil)
	if !orphanStillOrphan(req, got[0]) {
		t.Fatalf("应用不在台账里，该算孤儿")
	}
	db.Apps = append(db.Apps, App{ID: 2, Name: "gone"})
	if orphanStillOrphan(req, got[0]) {
		t.Fatalf("应用回到台账里了，不能再当孤儿清掉")
	}
}
