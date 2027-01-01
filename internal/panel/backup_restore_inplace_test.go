// 自选包"就地恢复"的测试。
//
// 这一组的来历是个真坑：站还在的时候点恢复，以前直接报"网站名已经有了，先改名或删掉"。
// 用户最常用的场景（把站倒回昨天那份备份）因此根本走不通。这里的用例钉住三件事：
// 同名站/库不该拦、文件要真盖回去旧的进回收站、台账一个字段都不能被自选包改动。
package panel

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// inPlaceEnv 造一套最小的运行环境：数据目录、站根、台账、备份目录。
func inPlaceEnv(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	oldData, oldDBPath, oldWeb, oldFree := DataDir, DBPath, NginxWebRoot, freeBytesAt
	DataDir = root
	DBPath = filepath.Join(root, "store.json")
	NginxWebRoot = filepath.Join(root, "wwwroot")
	freeBytesAt = func(string) int64 { return 1 << 30 }
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	pub := publishNginxFn
	publishNginxFn = func(name, localConf string) error {
		// 测试里没有真 nginx：只确认配置确实写出来了
		if _, err := os.Stat(localConf); err != nil {
			t.Fatalf("配置没写出来：%v", err)
		}
		return nil
	}
	t.Cleanup(func() {
		DataDir, DBPath, NginxWebRoot, freeBytesAt = oldData, oldDBPath, oldWeb, oldFree
		db = oldDB
		publishNginxFn = pub
	})
	for _, d := range []string{NginxWebRoot, filepath.Join(root, "backups"), filepath.Join(root, "nginx")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return db, root
}

// 预检：同名站点只是 warn（要说清旧文件进回收站），不是 block。
func TestPrecheckRestoreExistingSiteIsWarn(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Sites = []Site{{ID: 1, Name: "blog", Domain: "blog.example.com", RootPath: filepath.Join(root, "wwwroot", "blog"), Port: 8091, Status: 1}}
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "files", "blog"), 0o755); err != nil {
		t.Fatal(err)
	}
	man := &backupManifest{Kind: "selective"}
	man.Sites = append(man.Sites, manifestSite{Name: "blog", Domain: "blog.example.com", Port: 8091})

	issues := precheckRestore(man, pkg)
	blocked, warned := false, false
	for _, it := range issues {
		if it.Level == "block" {
			blocked = true
		}
		if it.Level == "warn" && strings.Contains(it.Text, "盖回去") {
			warned = true
		}
	}
	if blocked {
		t.Fatalf("同名站点不该拦：%v", issues)
	}
	if !warned {
		t.Fatalf("该提醒会就地盖回、旧文件进回收站：%v", issues)
	}
}

// 预检：包里缺站文件仍然要拦（恢复过去是个空站）。
func TestPrecheckRestoreMissingFilesBlocks(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Sites = []Site{{ID: 1, Name: "blog", RootPath: filepath.Join(root, "wwwroot", "blog")}}
	man := &backupManifest{Kind: "selective"}
	man.Sites = append(man.Sites, manifestSite{Name: "blog"})
	issues := precheckRestore(man, filepath.Join(root, "nopkg"))
	found := false
	for _, it := range issues {
		if it.Level == "block" {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺文件的包该拦：%v", issues)
	}
}

// 预检：同名库存在且包里有 SQL，是"会覆盖"的 warn，不是 block。
func TestPrecheckRestoreExistingDBIsWarn(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Dbs = []Database{{ID: 1, Name: "wpdb", Account: "wp"}}
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "sql"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "sql", "wpdb.sql"), []byte("select 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	man := &backupManifest{Kind: "selective"}
	man.Databases = append(man.Databases, manifestDB{Name: "wpdb"})
	issues := precheckRestore(man, pkg)
	for _, it := range issues {
		if it.Level == "block" {
			t.Fatalf("同名库不该拦：%v", issues)
		}
		if strings.Contains(it.Text, "覆盖") {
			return
		}
	}
	t.Fatalf("该说清库里数据会被覆盖：%v", issues)
}

// 就地恢复：文件盖回、旧文件进回收站、台账不动、配置按台账重生成。
func TestRestoreSiteInPlace(t *testing.T) {
	store, root := inPlaceEnv(t)
	webRoot := filepath.Join(root, "wwwroot", "blog")
	site := Site{ID: 7, Name: "blog", Domain: "blog.example.com", RootPath: webRoot,
		Port: 8091, PHPEnabled: 0, PHPVersion: "", ForceHTTPS: 1, Status: 1, OwnerID: 3, Remark: "老备注"}
	store.Sites = []Site{site}
	store.save()

	// 现在的站：index.html 被改坏了，还多了一个 extra.txt
	if err := os.MkdirAll(webRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webRoot, "index.html"), []byte("BROKEN"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webRoot, "extra.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 包里的站：index.html 是好内容，另带一个子目录
	src := filepath.Join(root, "pkg", "files", "blog")
	if err := os.MkdirAll(filepath.Join(src, "wp-content"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>GOOD</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "wp-content", "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	ok, msg := restoreSiteInPlace(site, src, false)
	if !ok {
		t.Fatalf("就地恢复该成功：%s", msg)
	}

	got, err := os.ReadFile(filepath.Join(webRoot, "index.html"))
	if err != nil || string(got) != "<h1>GOOD</h1>" {
		t.Fatalf("index.html 没被盖回去：%q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(webRoot, "wp-content", "a.txt")); err != nil {
		t.Fatalf("子目录没恢复回来：%v", err)
	}
	// 新的还没进包、包里没有的文件按"合并"口径保留，但要说清
	if _, err := os.Stat(filepath.Join(webRoot, "extra.txt")); err != nil {
		t.Fatalf("包里没有的文件不该被删：%v", err)
	}
	// 旧 index.html 进了回收站
	foundTrash := false
	for _, it := range db.Trash {
		if strings.Contains(it.Name, "index.html") || strings.Contains(it.OriginalPath, "index.html") {
			foundTrash = true
		}
	}
	if !foundTrash {
		t.Fatalf("旧文件该进回收站：%+v", db.Trash)
	}
	// 配置按台账重生成：端口还是 8091、强制 https 还在
	conf, err := os.ReadFile(filepath.Join(root, "nginx", "blog.conf"))
	if err != nil {
		t.Fatalf("配置没写出来：%v", err)
	}
	if !strings.Contains(string(conf), "8091") || !strings.Contains(string(conf), "blog.example.com") {
		t.Fatalf("配置跟台账对不上：%s", conf)
	}
	// 台账一个字段都不许被自选包改动
	after := findSiteByName("blog")
	if after == nil {
		t.Fatal("站不见了")
	}
	if after.ID != 7 || after.OwnerID != 3 || after.Remark != "老备注" || after.Port != 8091 || after.ForceHTTPS != 1 || after.Domain != "blog.example.com" {
		t.Fatalf("台账被自选包动了：%+v", *after)
	}
}

// 走完整接口：自选包 + 同名站，以前这里会说"先改名或删掉"，现在必须成功。
func TestRestoreSelectiveOverExistingSiteEndToEnd(t *testing.T) {
	store, root := inPlaceEnv(t)
	webRoot := filepath.Join(root, "wwwroot", "blog")
	store.Sites = []Site{{ID: 1, Name: "blog", RootPath: webRoot, Port: 8091, Status: 1}}
	store.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "tk"}}
	store.Backups = []BackupItem{{ID: 5, Filename: "sel.tar.gz", Kind: "selective"}}
	store.save()

	if err := os.MkdirAll(webRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webRoot, "index.html"), []byte("BROKEN"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 搭一个自选包：files/blog/index.html + manifest.json
	pkg := filepath.Join(root, "backups", "sel.tar.gz")
	mkSelectivePkg(t, pkg, "blog", "<h1>FROM-BACKUP</h1>")

	r := restoreReqAsAdmin(t, "5")
	w := newRecorder()
	apiBackupRestore(w, r)
	if w.Code != 200 {
		t.Fatalf("同名站恢复不该失败：%d %s", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(webRoot, "index.html"))
	if err != nil || string(got) != "<h1>FROM-BACKUP</h1>" {
		t.Fatalf("文件没恢复：%q %v", got, err)
	}
	// 恢复前快照必须留
	hasSnap := false
	for _, b := range db.Backups {
		if strings.HasPrefix(b.Filename, "pre-restore-") {
			hasSnap = true
		}
	}
	if !hasSnap {
		t.Fatalf("没留恢复前快照：%+v", db.Backups)
	}
}

// mkSelectivePkg 造一个自选包：files/<站名>/index.html + manifest.json。
func mkSelectivePkg(t *testing.T, path, siteName, indexHTML string) {
	t.Helper()
	data, err := json.Marshal(backupManifest{
		Kind:  "selective",
		Sites: []manifestSite{{Name: siteName, Port: 8091}},
		Notes: []string{"测试用"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	write := func(name, body string) {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	write("files/"+siteName+"/index.html", indexHTML)
	write("manifest.json", string(data))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

// restoreReqAsAdmin 造一个管理员点"恢复"的请求。
func restoreReqAsAdmin(t *testing.T, id string) *http.Request {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/backups/"+id+"/restore", nil)
	r = withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin, Token: "tk"})
	r.SetPathValue("id", id)
	return r
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// 站这台机上已经没有了：按清单新建一个，文件就位、登记进台账。
func TestRestoreSelectiveNewSite(t *testing.T) {
	store, root := inPlaceEnv(t)
	store.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "tk"}}
	store.Backups = []BackupItem{{ID: 6, Filename: "new.tar.gz", Kind: "selective"}}
	store.save()
	mkSelectivePkg(t, filepath.Join(root, "backups", "new.tar.gz"), "fresh", "<h1>FRESH</h1>")

	w := newRecorder()
	apiBackupRestore(w, restoreReqAsAdmin(t, "6"))
	if w.Code != 200 {
		t.Fatalf("新建式恢复该成功：%d %s", w.Code, w.Body.String())
	}
	if findSiteByName("fresh") == nil {
		t.Fatal("站没登记进台账")
	}
	body, err := os.ReadFile(filepath.Join(NginxWebRoot, "fresh", "index.html"))
	if err != nil || string(body) != "<h1>FRESH</h1>" {
		t.Fatalf("文件没落地：%q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(root, "nginx", "fresh.conf")); err != nil {
		t.Fatalf("配置没写出来：%v", err)
	}
}

// TestRestoreClearExtraMovesStrayFiles 站里多出来的东西：不勾就留着，勾了才挪进回收站。
// 这条是为"站被人塞了乱七八糟的文件、要回到备份那一刻"兜的底。
func TestRestoreClearExtraMovesStrayFiles(t *testing.T) {
	webRoot := testSite(t)
	site := Site{ID: 1, Name: "mysite", RootPath: filepath.Join(webRoot, "mysite"), Port: 80, Status: 1}
	dst := site.RootPath
	if err := os.MkdirAll(filepath.Join(dst, "wp-content"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "index.html"), []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 站里多出来的：根上一个野文件、一个 .well-known（证书验证要用的，永远别动）
	if err := os.WriteFile(filepath.Join(dst, "evil.php"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dst, ".well-known", "acme-challenge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, ".well-known", "acme-challenge", "t.txt"), []byte("t"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>GOOD</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".user.ini"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	ok, msg := restoreSiteInPlace(site, src, true)
	if !ok {
		t.Fatalf("就地恢复该成功：%s", msg)
	}
	got, err := os.ReadFile(filepath.Join(dst, "index.html"))
	if err != nil || string(got) != "<h1>GOOD</h1>" {
		t.Fatalf("index.html 没被盖回去：%q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "evil.php")); !os.IsNotExist(err) {
		t.Fatal("站里多出来的 evil.php 该被挪进回收站")
	}
	if _, err := os.Stat(filepath.Join(dst, ".well-known", "acme-challenge", "t.txt")); err != nil {
		t.Fatalf(".well-known 是证书验证目录，不该被动：%v", err)
	}
}
