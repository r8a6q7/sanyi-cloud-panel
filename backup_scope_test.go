// 备份范围解析的测试。重点不是「能备份」，是「选了站就得把它的命根子一起带上」，
// 以及「一个都没选的时候别悄悄备份成空包」。
package main

import (
	"strings"
	"testing"
)

func TestParseBackupPlanAllByDefault(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{mkSite(1, 0, "a"), mkSite(2, 0, "b")}
		db.Dbs = []Database{{Name: "adb", SiteName: "a"}}
		db.Crons = []CronJob{{ID: 1, Command: "/www/wwwroot/a/run.sh"}}

		p, msg := parseBackupPlan(map[string]any{})
		if p == nil {
			t.Fatalf("空选择应当是全量，却报错：%s", msg)
		}
		if !p.All || len(p.Sites) != 2 || len(p.Dbs) != 1 || len(p.Crons) != 1 {
			t.Fatalf("全量包没把东西带全：all=%v sites=%d dbs=%d crons=%d",
				p.All, len(p.Sites), len(p.Dbs), len(p.Crons))
		}
	})
}

func TestParseBackupPlanSitePullsDeps(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{
			{Domain: "shop.example.com", Name: "shop", RootPath: "/www/wwwroot/shop"},
			{Domain: "blog.example.com", Name: "blog", RootPath: "/www/wwwroot/blog"},
		}
		db.Dbs = []Database{
			{Name: "shopdb", SiteName: "shop"},
			{Name: "blogdb", SiteName: "blog"},
			{Name: "loosedb", SiteName: ""},
		}
		db.Certs = []SSLCert{
			{Domain: "shop.example.com", CertPath: "/x/shop.crt"},
			{Domain: "WWW.blog.example.com", CertPath: "/x/blog.crt"},
		}
		db.Crons = []CronJob{
			{ID: 1, Command: "/www/wwwroot/shop/cron.sh"},
			{ID: 2, Command: "/www/wwwroot/blog/cron.sh"},
			{ID: 3, Command: "/usr/bin/echo hi"},
		}

		p, msg := parseBackupPlan(map[string]any{"sites": []any{"shop"}})
		if p == nil {
			t.Fatalf("选一个站不该失败：%s", msg)
		}
		if len(p.Sites) != 1 || p.Sites[0].Name != "shop" {
			t.Fatalf("站点没对上：%+v", p.Sites)
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "shopdb" {
			t.Fatalf("站点自己的库没带上：%+v", p.Dbs)
		}
		if len(p.Certs) != 1 || p.Certs[0].Domain != "shop.example.com" {
			t.Fatalf("证书没按域名带上：%+v", p.Certs)
		}
		if len(p.Crons) != 1 || p.Crons[0].ID != 1 {
			t.Fatalf("跑这个站的计划任务没带上：%+v", p.Crons)
		}
	})
}

func TestParseBackupPlanDbOnly(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Domain: "a.com", Name: "a", RootPath: "/www/wwwroot/a"}}
		db.Dbs = []Database{{Name: "onlydb", SiteName: "a"}}

		p, msg := parseBackupPlan(map[string]any{"dbs": []any{"onlydb"}})
		if p == nil {
			t.Fatalf("只勾库是合法用法，不该失败：%s", msg)
		}
		if len(p.Sites) != 0 {
			t.Fatal("只勾库却把网站也带上了，方向反了")
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "onlydb" {
			t.Fatalf("库没选上：%+v", p.Dbs)
		}
	})
}

func TestParseBackupPlanRejectsUnknownSite(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Domain: "a.com", Name: "a"}}
		p, msg := parseBackupPlan(map[string]any{"sites": []any{"a", "ghost"}})
		if p != nil {
			t.Fatal("选了不存在的站应当直接拦住，别备份出一份残缺的包")
		}
		if !strings.Contains(msg, "刷新") {
			t.Fatalf("提示要能指导用户，实际：%s", msg)
		}
	})
}

func TestParseBackupPlanEmptyIsAllNotNothing(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Domain: "a.com", Name: "a"}}
		// 前端传了三个空数组：等价于没选，按全量走，不能备份成空包
		p, _ := parseBackupPlan(map[string]any{"sites": []any{}, "dbs": []any{}, "crons": []any{}})
		if p == nil || !p.All {
			t.Fatal("三个空数组应当按全量处理")
		}
	})
}

func TestScopeDesc(t *testing.T) {
	p := &backupPlan{Sites: []Site{{}, {}}, Dbs: []Database{{}}}
	got := p.scopeDesc()
	if !strings.Contains(got, "2 个网站") || !strings.Contains(got, "1 个库") {
		t.Fatalf("描述不准确：%s", got)
	}
}
