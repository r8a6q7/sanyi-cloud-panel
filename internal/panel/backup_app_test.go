package panel

// 应用进备份包的测试。
//
// 盯四件事：
//  1. 全量包必须带应用；自选里勾了应用也得带上；勾了已经删掉的应用要当场报，不许静默少备
//  2. 只有落在网站目录里的程序目录才进包——/home /opt 那种只记台账，说明里要讲清楚
//  3. 恢复时目录按新机器的网站目录重新定位，绝对路径不跨机器用
//  4. 域名撞车（撞站或撞应用）在预检里就要拦住，不能等导到一半才发现

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func appTestApp(name, domain, target string) App {
	return App{ID: 1, Name: name, Kind: "proxy", Domain: domain, Path: "/",
		Target: target, Status: 1, Run: appSvcRunManual, CreatedAt: "2026-12-29 10:00:00"}
}

func TestParseBackupPlanIncludesApps(t *testing.T) {
	withTestDB(t, func() {
		db.Apps = []App{
			appTestApp("order", "order.example.com", "127.0.0.1:3000"),
			appTestApp("crm", "crm.example.com", "127.0.0.1:3001"),
		}

		// 全量：两条都要在
		p, msg := parseBackupPlan(map[string]any{"all": "1"})
		if p == nil {
			t.Fatalf("全量解析失败：%s", msg)
		}
		if len(p.Apps) != 2 {
			t.Fatalf("全量包没带应用：%d 条", len(p.Apps))
		}
		if !strings.Contains(p.scopeDesc(), "2 个应用") {
			t.Fatalf("包描述要写清带了几条应用，实际：%q", p.scopeDesc())
		}

		// 自选：只勾一条
		p, msg = parseBackupPlan(map[string]any{"apps": []any{"order"}})
		if p == nil {
			t.Fatalf("自选应用解析失败：%s", msg)
		}
		if len(p.Apps) != 1 || p.Apps[0].Name != "order" {
			t.Fatalf("自选应用没选对：%+v", p.Apps)
		}
		// 只勾一条应用也要能出包，不能被"一个都没选"拦住
		if !strings.Contains(p.scopeDesc(), "1 个应用") {
			t.Fatalf("自选描述不对：%q", p.scopeDesc())
		}

		// 勾了已经不存在的应用：必须报错，不许悄悄少备
		if p2, why := parseBackupPlan(map[string]any{"apps": []any{"gone"}}); p2 != nil {
			t.Fatalf("勾了不存在的应用应当报错，实际放过了：%+v", p2.Apps)
		} else if !strings.Contains(why, "gone") {
			t.Fatalf("报错要说清是哪个应用，实际：%s", why)
		}
	})
}

func TestAppFilesSubOnlyInsideWebRoot(t *testing.T) {
	oldWeb := NginxWebRoot
	defer func() { NginxWebRoot = oldWeb }()
	NginxWebRoot = t.TempDir()

	// 网站目录里的：进包，相对段给恢复用
	dir := filepath.Join(NginxWebRoot, "order")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := App{Name: "order", Run: appSvcRunManual, WorkDir: dir}
	if _, sub, webSub := appFilesSub(a); sub != "files/app-order" || webSub != "order" {
		t.Fatalf("网站目录里的程序目录应当进包，实际 sub=%q webSub=%q", sub, webSub)
	}

	// 网站目录外面的（/opt）：只记台账，不进包
	out := t.TempDir()
	if err := os.MkdirAll(filepath.Join(out, "crm"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := App{Name: "crm", Run: appSvcRunManual, WorkDir: filepath.Join(out, "crm")}
	if _, sub, _ := appFilesSub(b); sub != "" {
		t.Fatalf("网站目录外的程序目录不该进包，实际 sub=%q", sub)
	}
}

func TestAppRestoreDirUsesWebSub(t *testing.T) {
	oldWeb := NginxWebRoot
	defer func() { NginxWebRoot = oldWeb }()
	newRoot := t.TempDir()
	NginxWebRoot = newRoot

	// 包里带了相对段：按这台机器的网站目录落，不照抄原机器绝对路径
	got := appRestoreDir(manifestApp{Name: "order", WorkDir: "/www/wwwroot/order", WebSub: "order"})
	if got != filepath.Join(newRoot, "order") {
		t.Fatalf("应当按本机网站目录定位，实际：%s", got)
	}

	// 没带文件、原目录也不合法（不在允许的根下）：退回网站目录下的同名子目录
	got = appRestoreDir(manifestApp{Name: "crm", WorkDir: "/etc/crm"})
	if got != filepath.Join(newRoot, "crm") {
		t.Fatalf("不合规的目录不该照它建，实际：%s", got)
	}
}

func TestRewriteAppCommand(t *testing.T) {
	got := rewriteAppCommand("/www/wwwroot/order/server -port 3000", "/www/wwwroot/order", "/data/www/order")
	if got != "/data/www/order/server -port 3000" {
		t.Fatalf("命令里的旧目录要跟着换，实际：%q", got)
	}
	// 跟目录无关的命令不动
	if got := rewriteAppCommand("/usr/bin/php-fpm", "/www/order", "/data/order"); got != "/usr/bin/php-fpm" {
		t.Fatalf("不相干的命令不该改：%q", got)
	}
}

func TestEntriesCarryAppManifest(t *testing.T) {
	oldData, oldWeb := DataDir, NginxWebRoot
	defer func() { DataDir, NginxWebRoot = oldData, oldWeb }()
	dir := t.TempDir()
	DataDir = filepath.Join(dir, "data")
	NginxWebRoot = filepath.Join(dir, "wwwroot")
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	appDirPath := filepath.Join(NginxWebRoot, "order")
	if err := os.MkdirAll(appDirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDirPath, "marker.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	withTestDB(t, func() {
		a := appTestApp("order", "order.example.com", "127.0.0.1:3000")
		a.WorkDir = appDirPath
		p := &backupPlan{All: true, Apps: []App{a}}

		entries, man, err := p.entries()
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, e := range entries {
			names[e.name] = true
		}
		if !names["files/app-order/marker.txt"] && !names["files/app-order"] {
			t.Fatalf("应用的程序目录没进包：%v", names)
		}
		if len(man.Apps) != 1 {
			t.Fatalf("清单里没有应用那一条：%+v", man.Apps)
		}
		m := man.Apps[0]
		if m.FilesSub != "files/app-order" || !m.HasFiles || m.WebSub != "order" {
			t.Fatalf("清单里的应用信息不全：%+v", m)
		}
	})
}

func TestAppPrecheckBlocksDomainClash(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{mkSite(1, 0, "shop")}
		man := &backupManifest{Apps: []manifestApp{
			{Name: "order", Domain: "shop.example.com", Target: "127.0.0.1:3000"},
		}}
		issues := appPrecheck(man, false)
		blocked := false
		for _, it := range issues {
			if it.Level == "block" && strings.Contains(it.Text, "shop") {
				blocked = true
			}
		}
		if !blocked {
			t.Fatalf("应用域名撞站点必须拦住，实际结论：%+v", issues)
		}
	})
}

func TestAppPrecheckWarnsMissingFiles(t *testing.T) {
	withTestDB(t, func() {
		man := &backupManifest{Apps: []manifestApp{
			{Name: "order", Domain: "order.example.com", Target: "127.0.0.1:3000"},
		}}
		issues := appPrecheck(man, false)
		warned := false
		for _, it := range issues {
			if it.Level == "warn" && strings.Contains(it.Text, "程序文件没进包") {
				warned = true
			}
		}
		if !warned {
			t.Fatalf("没带程序的包要说清楚，实际结论：%+v", issues)
		}
	})
}
