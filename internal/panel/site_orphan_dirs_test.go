package panel

// 网站目录里不归面板管的东西：列出来、点一下能清干净。
// 两条底线：台账认下的（站点根、应用目录、面板自己的 .sanyi-*）一个都不许动；
// 删之前再确认一次台账，锁外那几秒里刚好有人建了同名站，也不能被删。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func setupOrphanDirs(t *testing.T) {
	t.Helper()
	withTestStore(t)
	// NginxWebRoot 已经被 withTestStore 指到临时目录
	mk := func(p string, files ...string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(p, f), []byte("0123456789"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk(filepath.Join(NginxWebRoot, "keepme"), "index.html")
	mk(filepath.Join(NginxWebRoot, "stray"), "a.txt", "b.txt")
	mk(filepath.Join(NginxWebRoot, ".sanyi-expired"), "x.conf")
	if err := os.WriteFile(filepath.Join(NginxWebRoot, "loose.zip"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 1, Name: "keepme", Domain: "keep.example", Status: 1}}
	db.Apps = nil
}

func TestFindOrphanSiteDirs(t *testing.T) {
	setupOrphanDirs(t)
	items := findOrphanSiteDirs(orphanKnownPaths())

	got := map[string]orphanDir{}
	for _, it := range items {
		got[it.Name] = it
	}
	if _, ok := got["keepme"]; ok {
		t.Fatalf("台账里的站点目录被当成孤儿了，一键清理会把正在用的站删掉")
	}
	if _, ok := got[".sanyi-expired"]; ok {
		t.Fatalf("面板自己的 .sanyi-* 目录被当成孤儿了")
	}
	stray, ok := got["stray"]
	if !ok {
		t.Fatalf("台账里没有的目录必须列出来，实际：%v", items)
	}
	if stray.Size != 20 || stray.Entries < 3 {
		t.Fatalf("大小/条目数算错了：size=%d entries=%d（两个 10 字节文件 + 目录本身）", stray.Size, stray.Entries)
	}
	if f, ok := got["loose.zip"]; !ok || f.IsDir {
		t.Fatalf("网站目录下散落的文件也该列出来，并标成不是目录：%+v", f)
	}
	// 占得多的排前面
	if len(items) > 1 && items[0].Size < items[len(items)-1].Size {
		t.Fatalf("该按占用从大到小排")
	}
}

// 站点根被挪到别处（RootPath 写了别的路径）时，wwwroot 下那个同名目录就没人管了，
// 必须算孤儿——不然它永远清不掉。
func TestOrphanDirsHonorCustomRootPath(t *testing.T) {
	setupOrphanDirs(t)
	elsewhere := t.TempDir()
	db.Sites = []Site{{ID: 1, Name: "keepme", Domain: "keep.example", Status: 1, RootPath: elsewhere}}

	items := findOrphanSiteDirs(orphanKnownPaths())
	found := false
	for _, it := range items {
		if it.Name == "keepme" {
			found = true
		}
	}
	if !found {
		t.Fatalf("站点根搬到别处以后，wwwroot 下那个同名目录已经没人用了，该列出来")
	}
}

func TestPurgeOrphanSiteDirs(t *testing.T) {
	setupOrphanDirs(t)
	req := httptest.NewRequest(http.MethodPost, "/api/sites/orphans/dirs/purge", nil)
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	apiSiteOrphanDirsPurge(w, r)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("该清干净，实际 code=%v msg=%v", resp["code"], resp["msg"])
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "stray")); !os.IsNotExist(err) {
		t.Fatalf("孤儿目录没删掉")
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "loose.zip")); !os.IsNotExist(err) {
		t.Fatalf("孤立的散文件没删掉")
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "keepme", "index.html")); err != nil {
		t.Fatalf("台账里的站点文件被误删了：%v", err)
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, ".sanyi-expired", "x.conf")); err != nil {
		t.Fatalf("面板自己的目录被误删了：%v", err)
	}
}

// 删之前再确认一次台账：锁外那几秒里刚好建了同名站，就不能删。
func TestPurgeSkipWhenSiteAppearsMeanwhile(t *testing.T) {
	setupOrphanDirs(t)
	// 模拟"就在点清理的这几秒里，有人建了个叫 stray 的站"
	db.Sites = append(db.Sites, Site{ID: 2, Name: "stray", Domain: "stray.example", Status: 1})

	req := httptest.NewRequest(http.MethodPost, "/api/sites/orphans/dirs/purge", nil)
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiSiteOrphanDirsPurge(w, r)

	if _, err := os.Stat(filepath.Join(NginxWebRoot, "stray", "a.txt")); err != nil {
		t.Fatalf("这个目录刚被登记成站点，不该删：%v", err)
	}
}
