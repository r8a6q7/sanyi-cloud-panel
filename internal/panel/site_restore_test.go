package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 删站点 → 回收站 → 还原：站本身也得回来，不能只还一堆文件。
// 以前点"恢复"只把目录搬回去，用户还得自己去建个同名站，端口域名备注全重填。
func TestSiteRestoreRebuildsStation(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		root := filepath.Join(web, "back1")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		site := mkSite(7, 0, "back1")
		site.RootPath = root
		site.Domain = "back1.example.com"
		site.Port = 8083
		site.Remark = "客户A的主站"
		db.Sites = []Site{site}

		// 删站：目录进回收站，站点设置跟着记一条
		item, err := moveToTrash(site.RootPath)
		if err != nil {
			t.Fatalf("挪进回收站失败：%v", err)
		}
		markTrashSite(item.ID, site)
		db.Sites = nil

		// 回收站里的那条得带着站点设置
		var saved TrashItem
		for _, it := range db.Trash {
			if it.ID == item.ID {
				saved = it
			}
		}
		if saved.Site == nil {
			t.Fatal("回收站没记住站点设置，还原时站就回不来")
		}
		if saved.Site.Remark != "客户A的主站" {
			t.Fatalf("备注没存上：%q", saved.Site.Remark)
		}

		// 还原文件
		if err := restoreTrash(item.ID); err != nil {
			t.Fatalf("还原文件失败：%v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "index.html")); err != nil {
			t.Fatal("文件没还原回来")
		}

		// 还原站点
		msg, rerr := rebuildSiteFromTrash(saved)
		if rerr != nil {
			t.Fatalf("站点没接回来：%v", rerr)
		}
		if len(db.Sites) != 1 || db.Sites[0].Name != "back1" {
			t.Fatalf("台账里没有这个站：%+v", db.Sites)
		}
		if db.Sites[0].Port != 8083 || db.Sites[0].Remark != "客户A的主站" {
			t.Fatalf("设置没还原：端口 %d 备注 %q", db.Sites[0].Port, db.Sites[0].Remark)
		}
		if db.Sites[0].Status != 1 {
			t.Fatal("还原后站点应该是开着的")
		}
		if _, err := os.Stat(filepath.Join(DataDir, "nginx", "back1.conf")); err != nil {
			t.Fatal("站点配置没重新生成")
		}
		if !strings.Contains(msg, "back1.example.com") {
			t.Fatalf("提示里应该说怎么打开：%s", msg)
		}
	})
}

// 端口被别的程序占了：还原站不能硬抢，换一个空的，并且告诉用户换了。
func TestSiteRestoreAvoidsBusyPort(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return p == 8083 }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		root := filepath.Join(web, "back2")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		site := mkSite(8, 0, "back2")
		site.RootPath = root
		site.Port = 8083

		msg, err := rebuildSiteFromTrash(TrashItem{Site: &site})
		if err != nil {
			t.Fatalf("还原失败：%v", err)
		}
		if db.Sites[0].Port == 8083 {
			t.Fatal("端口被占还硬用，站会打不开")
		}
		if !strings.Contains(msg, "端口") {
			t.Fatalf("换了端口得告诉用户：%s", msg)
		}
	})
}

// 同名站点已经在的时候，别把两个站塞成一团。
func TestSiteRestoreRefusesDuplicateName(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		root := filepath.Join(web, "back3")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		site := mkSite(9, 0, "back3")
		site.RootPath = root
		db.Sites = []Site{site}

		if _, err := rebuildSiteFromTrash(TrashItem{Site: &site}); err == nil {
			t.Fatal("同名站点已经存在，应该拒绝重建")
		}
		if len(db.Sites) != 1 {
			t.Fatalf("台账被改乱了：%+v", db.Sites)
		}
	})
}

// 原来的编号被别的站占了：还原时要换新号，而且新号不能跟任何现有站撞。
// 这里曾经把自增表名写成 "site"（应为 "sites"），号从 1 开始发，
// 第一次撞上 id=1 的站就会把人家顶掉。
func TestSiteRestoreNewIDDoesNotCollide(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		// 现有站占着 1、2，回收站里那条原来也是 2（删掉之后 2 被新人用了）
		a := mkSite(1, 0, "a")
		a.RootPath = filepath.Join(web, "a")
		b := mkSite(2, 0, "b")
		b.RootPath = filepath.Join(web, "b")
		db.Sites = []Site{a, b}
		db.Seq["sites"] = 2

		old2 := mkSite(2, 0, "gone")
		old2.RootPath = filepath.Join(web, "gone")
		if err := os.MkdirAll(old2.RootPath, 0o755); err != nil {
			t.Fatal(err)
		}
		db.Trash = []TrashItem{{ID: 1, Name: "gone", OriginalPath: old2.RootPath, IsDir: true, Site: &old2}}

		msg, err := rebuildSiteFromTrash(db.Trash[0])
		if err != nil {
			t.Fatalf("还原失败：%v", err)
		}
		if msg == "" {
			t.Fatal("应该给一句说明")
		}
		if len(db.Sites) != 3 {
			t.Fatalf("站没建回来：%d 个", len(db.Sites))
		}
		seen := map[int]string{}
		for _, s := range db.Sites {
			if prev, dup := seen[s.ID]; dup {
				t.Fatalf("编号 %d 被「%s」和「%s」同时用了", s.ID, prev, s.Name)
			}
			seen[s.ID] = s.Name
		}
		if _, ok := seen[1]; !ok {
			t.Fatal("原来的站 a 被顶掉了")
		}
	})
}
