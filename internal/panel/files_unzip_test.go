package panel

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 这一组测的是"把做好的网站传上去"这条路：
// 整个文件夹拖进来要能保住目录结构，压缩包要能当场解开，
// 会撞到已有文件的时候必须先问一句、不能闷头覆盖。

func testSite(t *testing.T) (root string) {
	t.Helper()
	oldRoot := NginxWebRoot
	root = t.TempDir()
	NginxWebRoot = root
	t.Cleanup(func() { NginxWebRoot = oldRoot })

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	t.Cleanup(func() { DBPath = oldDBPath })

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 文件接口现在自己算“能碰哪”，得有个管理员账号可查（测试直接调 handler，不走中间件）
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	t.Cleanup(func() { db = old })

	if err := os.MkdirAll(filepath.Join(root, "mysite"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func withAdmin(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
}

func TestValidRelPath(t *testing.T) {
	good := []string{"index.html", "assets/css/a.css", "a/b/c/d.png", "新建文件夹/图片.jpg"}
	bad := []string{"", "../x", "a/../b", "/etc/passwd", "a//b", "a/b/../../../x", strings.Repeat("a/", 20) + "x", "a/..b", `a\..\x`}
	for _, g := range good {
		if !validRelPath(g) {
			t.Errorf("应该放行的路径被挡了：%q", g)
		}
	}
	for _, b := range bad {
		if validRelPath(b) {
			t.Errorf("危险路径被放行了：%q", b)
		}
	}
}

// 文件夹上传：带子路径的文件要落到子目录里，不能全堆在根上。
func TestUploadKeepsSubDirs(t *testing.T) {
	root := testSite(t)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", "mysite")
	add := func(rel, content string) {
		_ = mw.WriteField("rels", rel)
		fw, err := mw.CreateFormFile("file", filepath.Base(rel))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(fw, content)
	}
	add("index.html", "<h1>首页</h1>")
	add("assets/css/site.css", "body{}")
	add("assets/img/logo.svg", "<svg/>")
	_ = mw.Close()

	r := httptest.NewRequest("POST", "/api/files/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	apiFilesUpload(w, withAdmin(r))

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("上传失败：%s", w.Body.String())
	}
	for rel, want := range map[string]string{
		"index.html":          "<h1>首页</h1>",
		"assets/css/site.css": "body{}",
		"assets/img/logo.svg": "<svg/>",
	} {
		got, err := os.ReadFile(filepath.Join(root, "mysite", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("%s 没落地：%v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("%s 内容不对：%q", rel, string(got))
		}
	}
}

// 带 ../ 的文件名必须被跳过，而且不能让别的文件跟着失败。
func TestUploadRejectsTraversalButKeepsOthers(t *testing.T) {
	root := testSite(t)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", "mysite")
	_ = mw.WriteField("rels", "../../../etc/cron.d/evil")
	fw, _ := mw.CreateFormFile("file", "evil")
	_, _ = io.WriteString(fw, "* * * * * root rm -rf /")
	_ = mw.WriteField("rels", "ok.txt")
	fw2, _ := mw.CreateFormFile("file", "ok.txt")
	_, _ = io.WriteString(fw2, "fine")
	_ = mw.Close()

	r := httptest.NewRequest("POST", "/api/files/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	apiFilesUpload(w, withAdmin(r))

	// 正常那个要传上去
	if _, err := os.Stat(filepath.Join(root, "mysite", "ok.txt")); err != nil {
		t.Fatalf("合法文件被连累了：%v", err)
	}
	// 越界的那个不能出现在站点里，也不能出现在站点外
	if _, err := os.Stat(filepath.Join(root, "etc", "cron.d", "evil")); err == nil {
		t.Fatal("越界文件真的写出来了")
	}
	if !strings.Contains(w.Body.String(), "没传成") {
		t.Fatalf("跳过了却没告诉用户：%s", w.Body.String())
	}
}

func TestArchiveKindAndStem(t *testing.T) {
	cases := map[string][2]string{
		"site.zip":            {"zip", "site"},
		"a/b/site.tar.gz":     {"targz", "site"},
		"www.TGZ":             {"targz", "www"},
		"pack.rar":            {"", "pack.rar"},
		"noext":               {"", "noext"},
		"备份 2.0.tar.gz":       {"targz", "备份 2.0"},
		"deep/dir/site-1.zip": {"zip", "site-1"},
	}
	for in, want := range cases {
		if got := archiveKind(in); got != want[0] {
			t.Errorf("archiveKind(%q)=%q，想的是 %q", in, got, want[0])
		}
		if got := archiveStem(in); got != want[1] {
			t.Errorf("archiveStem(%q)=%q，想的是 %q", in, got, want[1])
		}
	}
	if got := topNameOf("./wordpress/wp-admin/x.php"); got != "wordpress" {
		t.Errorf("topNameOf 去掉 ./ 失败：%q", got)
	}
}

func makeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, body)
	}
	_ = zw.Close()
	_ = f.Close()
	return p
}

func makeTarGz(t *testing.T, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(tw, body)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()
	return p
}

func TestArchiveTopNames(t *testing.T) {
	z := makeZip(t, map[string]string{
		"wordpress/index.php":            "<?php",
		"wordpress/wp-config-sample.php": "x",
		"readme.txt":                     "hi",
	})
	tops, err := archiveTopNames("zip", z)
	if err != nil {
		t.Fatal(err)
	}
	if len(tops) != 2 {
		t.Fatalf("顶层项数不对：%v", tops)
	}

	tg := makeTarGz(t, map[string]string{
		"site/a.html":   "a",
		"site/b/c.html": "c",
	})
	tops, err = archiveTopNames("targz", tg)
	if err != nil {
		t.Fatal(err)
	}
	if len(tops) != 1 || tops[0] != "site" {
		t.Fatalf("tar.gz 顶层名字不对：%v", tops)
	}
}

func TestMergeTreeOverwritesAndKeeps(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.WriteFile(filepath.Join(dst, "a.txt"), []byte("旧"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "keep.txt"), []byte("留着"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dst, ".tmp-merge")
	if err := os.MkdirAll(filepath.Join(src, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("新"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "assets", "x.css"), []byte("css"), 0o644)

	n, err := mergeTree(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("并进去的顶层项数不对：%d", n)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "a.txt")); string(b) != "新" {
		t.Fatalf("同名文件没覆盖：%q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "keep.txt")); string(b) != "留着" {
		t.Fatal("不相干的文件被删了")
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "assets", "x.css")); string(b) != "css" {
		t.Fatal("子目录没并进去")
	}
}

func unzipReq(t *testing.T, body map[string]any) *http.Request {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", "/api/files/unzip", bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	return withAdmin(r)
}

func readJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	return out
}

func TestUnzipIntoEmptyDir(t *testing.T) {
	root := testSite(t)
	// 包里套了一层 wordpress/，解到当前目录后应该原样保留这一层
	pkg := makeZip(t, map[string]string{
		"wordpress/index.php":     "<?php echo 1;",
		"wordpress/wp-config.php": "db",
	})
	data, _ := os.ReadFile(pkg)
	pkgPath := filepath.Join(root, "mysite", "wordpress.zip")
	_ = os.WriteFile(pkgPath, data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/wordpress.zip", "to": "mysite"}))
	out := readJSON(t, w)
	if out["code"].(float64) != 0 {
		t.Fatalf("解压失败：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "mysite", "wordpress", "index.php")); err != nil {
		t.Fatalf("文件没解出来：%v", err)
	}
	// 临时目录必须清干净，不能留一地 .sanyi-unzip-xxx
	ents, _ := os.ReadDir(filepath.Join(root, "mysite"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".sanyi-unzip-") {
			t.Fatalf("临时目录没清：%s", e.Name())
		}
	}
}

// 会撞到已有文件时：第一枪只回报、一个字节都不动；带 overwrite 才真覆盖。
func TestUnzipAsksBeforeOverwrite(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.WriteFile(filepath.Join(dst, "index.php"), []byte("线上正在用的首页"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg := makeZip(t, map[string]string{
		"index.php": "包里那一版",
		"new.txt":   "新的",
	})
	data, _ := os.ReadFile(pkg)
	_ = os.WriteFile(filepath.Join(dst, "site.zip"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/site.zip", "to": "mysite", "overwrite": false}))
	out := readJSON(t, w)
	if out["code"].(float64) != 0 {
		t.Fatalf("应该正常返回待确认：%s", w.Body.String())
	}
	d := out["data"].(map[string]any)
	if d["need_confirm"] != true {
		t.Fatalf("没让确认就往下走了：%v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "index.php")); string(b) != "线上正在用的首页" {
		t.Fatalf("还没确认就把线上文件改了：%q", string(b))
	}
	if _, err := os.Stat(filepath.Join(dst, "new.txt")); err == nil {
		t.Fatal("还没确认就解出来了一半")
	}

	// 确认之后才真覆盖
	w = httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/site.zip", "to": "mysite", "overwrite": true}))
	out = readJSON(t, w)
	if out["code"].(float64) != 0 {
		t.Fatalf("确认后解压失败：%s", w.Body.String())
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "index.php")); string(b) != "包里那一版" {
		t.Fatalf("确认了却没覆盖：%q", string(b))
	}
	if _, err := os.Stat(filepath.Join(dst, "new.txt")); err != nil {
		t.Fatal("新文件没解出来")
	}
}

// 坏包不能把目标目录搞成半新半旧
func TestUnzipBrokenPackageLeavesDirAlone(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	_ = os.WriteFile(filepath.Join(dst, "index.php"), []byte("原样"), 0o644)
	_ = os.WriteFile(filepath.Join(dst, "bad.zip"), []byte("这不是一个 zip"), 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/bad.zip", "to": "mysite"}))
	if !strings.Contains(w.Body.String(), `"code":1`) {
		t.Fatalf("坏包居然算成功：%s", w.Body.String())
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "index.php")); string(b) != "原样" {
		t.Fatal("坏包把已有文件动了")
	}
	ents, _ := os.ReadDir(dst)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".sanyi-unzip-") {
			t.Fatalf("坏包留下了临时目录：%s", e.Name())
		}
	}
}

// 包里套了一层文件夹、首页在里面的情况，要提醒一句
// 第一层的名字必须扫全：排在很后面的那个也不能漏，否则冲突检测白做。
func TestTopNamesScanWholePackage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for i := 0; i < 9000; i++ {
		body := []byte("x")
		if err := tw.WriteHeader(&tar.Header{Name: "A/f" + itoa(i) + ".txt", Mode: 0o644, Size: 1}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(body)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "B/index.html", Mode: 0o644, Size: 2}); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(tw, "hi")
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	tops, err := archiveTopNames("targz", p)
	if err != nil {
		t.Fatal(err)
	}
	var hasB bool
	for _, n := range tops {
		if n == "B" {
			hasB = true
		}
	}
	if !hasB {
		t.Fatalf("第 9001 条才出现的 B 被漏扫了，冲突名单会少一项：%v", tops)
	}
}

// 解压只该收拾"这次新解出来的东西"，不能顺手把站里原有文件的权限、属主抹平。
func TestUnzipKeepsExistingFilesUntouched(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	old := filepath.Join(dst, "old.php")
	if err := os.WriteFile(old, []byte("<?php"), 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(old, 0o777) // 用户特意放开的老文件

	pkg := makeZip(t, map[string]string{"new.txt": "new"})
	data, _ := os.ReadFile(pkg)
	_ = os.WriteFile(filepath.Join(dst, "site.zip"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/site.zip", "to": "mysite"}))
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("解压失败：%s", w.Body.String())
	}
	fi, err := os.Stat(old)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o777 {
		t.Fatalf("站里原有文件的权限被改了：%v（用户自己设的 0777 应该原样留着）", fi.Mode().Perm())
	}
}

// 包里写着"谁都能写"的文件，落下来要收掉这一位
func TestUnzipTightensLoosePermissions(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")

	p := filepath.Join(t.TempDir(), "loose.tar.gz")
	f, _ := os.Create(p)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := "<?php echo 1;"
	_ = tw.WriteHeader(&tar.Header{Name: "index.php", Mode: 0o777, Size: int64(len(body))})
	_, _ = io.WriteString(tw, body)
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()
	data, _ := os.ReadFile(p)
	_ = os.WriteFile(filepath.Join(dst, "loose.tar.gz"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/loose.tar.gz", "to": "mysite"}))
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("解压失败：%s", w.Body.String())
	}
	fi, err := os.Stat(filepath.Join(dst, "index.php"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o002 != 0 {
		t.Fatalf("776/777 这种「谁都能写」的权限没被收掉：%v", fi.Mode().Perm())
	}
}

// 空包要说清楚，别让用户以为解成功了
func TestUnzipEmptyPackageSaysSo(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	pkg := makeZip(t, map[string]string{})
	data, _ := os.ReadFile(pkg)
	_ = os.WriteFile(filepath.Join(dst, "empty.zip"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/empty.zip", "to": "mysite"}))
	if !strings.Contains(w.Body.String(), "空的") {
		t.Fatalf("空包没提示：%s", w.Body.String())
	}
}

func TestSiteHomeHint(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.MkdirAll(filepath.Join(dst, "site"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dst, "site", "index.html"), []byte("hi"), 0o644)
	hint := siteHomeHint(dst)
	if hint == "" || !strings.Contains(hint, "site") {
		t.Fatalf("该提醒的时候没提醒：%q", hint)
	}
	// 有首页就不唠叨
	_ = os.WriteFile(filepath.Join(dst, "index.php"), []byte("<?php"), 0o644)
	if h := siteHomeHint(dst); h != "" {
		t.Fatalf("有首页还唠叨：%q", h)
	}
}

// 压缩包自己躺在解压目标里（上传完当场解压，zip 就在旁边），
// 不能因为"目录里还有个文件"就把"首页藏在子目录"的提醒吞掉。
func TestSiteHomeHintIgnoresArchiveFile(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.MkdirAll(filepath.Join(dst, "官网"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dst, "官网", "index.html"), []byte("hi"), 0o644)
	_ = os.WriteFile(filepath.Join(dst, "官网.zip"), []byte("PK"), 0o644)
	if h := siteHomeHint(dst); h == "" {
		t.Fatal("压缩包在场时，首页藏在子目录里的提醒被吞了")
	}
	// 真有别的文件（不是压缩包）时仍然不唠叨，保持原来的严格
	_ = os.WriteFile(filepath.Join(dst, "readme.txt"), []byte("x"), 0o644)
	if h := siteHomeHint(dst); h != "" {
		t.Fatalf("目录里还有别的文件，不该提醒：%q", h)
	}
}

// 空包或只有空文件夹的包：新建出来的"同名文件夹"要收回去，不能留个空壳子。
func TestUnzipEmptyPackageCleansNewFolder(t *testing.T) {
	root := testSite(t)
	pkg := makeTarGz(t, map[string]string{"onlydir/": ""})
	data, _ := os.ReadFile(pkg)
	_ = os.WriteFile(filepath.Join(root, "mysite", "hollow.tar.gz"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/hollow.tar.gz", "mode": "folder"}))
	if !strings.Contains(w.Body.String(), "空的") {
		t.Fatalf("只有空文件夹的包没提示：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "mysite", "hollow")); err == nil {
		t.Fatal("空包解完留下了一个空文件夹")
	}
}

// 回报里要带上"多少个文件"，用户看这个数才知道整站是不是真上去了。
func TestUnzipReportsFileCount(t *testing.T) {
	root := testSite(t)
	pkg := makeZip(t, map[string]string{
		"www/index.html":   "<h1>hi</h1>",
		"www/a/b/c.css":    "x{}",
		"www/img/logo.png": "png",
	})
	data, _ := os.ReadFile(pkg)
	_ = os.WriteFile(filepath.Join(root, "mysite", "www.zip"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/www.zip", "to": "mysite"}))
	var resp struct {
		Data struct {
			Files int `json:"files"`
			Moved int `json:"moved"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", w.Body.String())
	}
	if resp.Data.Files != 3 {
		t.Fatalf("文件数报错了：想要 3，拿到 %d（%s）", resp.Data.Files, w.Body.String())
	}
}

func liftReq(t *testing.T, body map[string]any) *http.Request {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", "/api/files/lift", bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	return withAdmin(r)
}

// 客户发来的包多套了一层文件夹：点「帮我提上来」，东西上来了，空壳也撤了。
func TestFilesLiftMovesContentsUp(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.MkdirAll(filepath.Join(dst, "官网", "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dst, "官网", "index.html"), []byte("hi"), 0o644)
	_ = os.WriteFile(filepath.Join(dst, "官网", "css", "a.css"), []byte("x"), 0o644)

	w := httptest.NewRecorder()
	apiFilesLift(w, liftReq(t, map[string]any{"path": "mysite", "sub": "官网"}))
	if w.Code != 200 {
		t.Fatalf("上提失败：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dst, "index.html")); err != nil {
		t.Fatal("首页没提上来")
	}
	if _, err := os.Stat(filepath.Join(dst, "css", "a.css")); err != nil {
		t.Fatal("子目录没提上来")
	}
	if _, err := os.Stat(filepath.Join(dst, "官网")); !os.IsNotExist(err) {
		t.Fatal("搬空了该把壳撤掉")
	}
}

// 名字里带斜杠、点点、隐藏名的，一律不认——这是唯一能靠名字往上走的地方。
func TestFilesLiftRefusesBadNames(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.MkdirAll(filepath.Join(dst, "官网"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dst, "官网", "index.html"), []byte("hi"), 0o644)
	for _, bad := range []string{"..", "a/b", "a\\b", ".sanyi-unzip-x", ""} {
		w := httptest.NewRecorder()
		apiFilesLift(w, liftReq(t, map[string]any{"path": "mysite", "sub": bad}))
		if !strings.Contains(w.Body.String(), "不对") {
			t.Fatalf("名字 %q 该拒：%s", bad, w.Body.String())
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "官网", "index.html")); err != nil {
		t.Fatal("被拒的时候不该动文件")
	}
}

// 里面没有首页就别搬：搬上来照样打不开，先让人看清楚包里是什么。
func TestFilesLiftRefusesNoHome(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.MkdirAll(filepath.Join(dst, "资料"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dst, "资料", "a.txt"), []byte("x"), 0o644)
	w := httptest.NewRecorder()
	apiFilesLift(w, liftReq(t, map[string]any{"path": "mysite", "sub": "资料"}))
	if !strings.Contains(w.Body.String(), "没找到首页") {
		t.Fatalf("没有首页不该动：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dst, "资料", "a.txt")); err != nil {
		t.Fatal("拒绝的时候不该动文件")
	}
}

// 解压报提示的同时要告诉前端该提哪一层，不然按钮没法干活。
func TestUnzipReturnsLiftSub(t *testing.T) {
	root := testSite(t)
	dst := filepath.Join(root, "mysite")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := makeZip(t, map[string]string{"官网/index.html": "hi"})
	data, _ := os.ReadFile(pkg)
	_ = os.WriteFile(filepath.Join(dst, "B.zip"), data, 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/B.zip", "to": "mysite"}))
	out := readJSON(t, w)
	dataMap, _ := out["data"].(map[string]any)
	if dataMap["lift_sub"] != "官网" {
		t.Fatalf("没给出 lift_sub：%s", w.Body.String())
	}
	if _, ok := dataMap["hint"]; !ok {
		t.Fatalf("光有 lift_sub 没 hint：%s", w.Body.String())
	}
}
