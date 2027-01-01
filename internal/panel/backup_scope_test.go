// 备份范围解析的测试。重点不是「能备份」，是「选了站就得把它的命根子一起带上」，
// 以及「一个都没选的时候别悄悄备份成空包」。
package panel

import (
	"os"
	"path/filepath"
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

// 外部库不能进全量包。理由是硬的：本机 dump 按库名走 mariadb-dump，
// 那台机器上的库在本机根本不存在，一 dump 就失败——整份备份跟着作废。
// 换句话说，只要登记过一个云数据库，不修这条的话「全量备份」从此永远失败。
func TestFullBackupSkipsExternalDBs(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{mkSite(1, 0, "a")}
		db.Dbs = []Database{
			{ID: 1, Name: "localdb", SiteName: "a"},
			{ID: 2, Name: "clouddb", SiteName: "a", External: true, Host: "10.0.0.8", Port: 3307},
		}

		p, msg := parseBackupPlan(map[string]any{"all": "1"})
		if p == nil {
			t.Fatalf("全量解析失败：%s", msg)
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "localdb" {
			t.Fatalf("外部库不该进包，实际带了 %d 个：%+v", len(p.Dbs), p.Dbs)
		}
		if len(p.ExtSkipped) != 1 || p.ExtSkipped[0] != "clouddb" {
			t.Fatalf("被跳过的外部库要记下来，实际：%v", p.ExtSkipped)
		}
		if !strings.Contains(p.scopeDesc(), "外部库不在包里") {
			t.Fatalf("包说明得讲清楚少了一个库，实际：%q", p.scopeDesc())
		}
	})
}

// 自选「只备库」时，手选外部库也不能进包
func TestSelectiveBackupSkipsExternalDBs(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{
			{ID: 1, Name: "localdb"},
			{ID: 2, Name: "clouddb", External: true, Host: "10.0.0.8"},
		}
		p, msg := parseBackupPlan(map[string]any{"dbs": []any{"localdb", "clouddb"}})
		if p == nil {
			t.Fatalf("解析失败：%s", msg)
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "localdb" {
			t.Fatalf("外部库不该进包，实际：%+v", p.Dbs)
		}
	})
}

// 站目录不在了：自选备份要点名报错，全量备份跳过但要写进说明。
// 静默跳过最坑——用户看到"备份成功"，真出事要恢复才发现包里一个文件都没有。
func TestBackupEntriesRefuseMissingSiteDir(t *testing.T) {
	withTestDB(t, func() {
		base := t.TempDir()
		have := filepath.Join(base, "have")
		if err := os.MkdirAll(have, 0o755); err != nil {
			t.Fatal(err)
		}
		db.Sites = []Site{
			{Name: "have", RootPath: have},
			{Name: "ghost", RootPath: filepath.Join(base, "gone")},
		}

		p, msg := parseBackupPlan(map[string]any{"sites": []any{"ghost"}})
		if p == nil {
			t.Fatalf("选一个存在的站不该在解析阶段失败：%s", msg)
		}
		if _, _, err := p.entries(); err == nil || !strings.Contains(err.Error(), "已经不在了") {
			t.Fatalf("自选备份的站目录不在，必须当场说清楚，不能备成空包：%v", err)
		}

		all, msg := parseBackupPlan(map[string]any{})
		if all == nil {
			t.Fatalf("全量备份解析失败：%s", msg)
		}
		_, man, err := all.entries()
		if err != nil {
			t.Fatalf("全量备份不该因为一个站目录丢了就整份做不成：%v", err)
		}
		hit := false
		for _, n := range man.Notes {
			if strings.Contains(n, "ghost") && strings.Contains(n, "已经不在了") {
				hit = true
			}
		}
		if !hit {
			t.Fatalf("全量备份跳过了 ghost，却没在说明里写出来：%v", man.Notes)
		}
	})
}
