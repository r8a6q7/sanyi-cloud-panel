package panel

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 临时文件挪到数据目录这件事，最怕两种翻车：
//   1) 目录没建出来或权限太松 —— 上传的站包、还原用的 SQL 里有客户数据和库密码；
//   2) TMPDIR 指错地方 —— 所有 os.CreateTemp 和标准库的 multipart 一起跑偏。
// 所以建目录、改权限、设环境变量、清隔夜垃圾，四样都得钉住。

func tmpStore(t *testing.T) string {
	t.Helper()
	oldData := DataDir
	oldT := os.Getenv("TMPDIR")
	dir := t.TempDir()
	DataDir = dir
	t.Cleanup(func() {
		DataDir = oldData
		if oldT == "" {
			os.Unsetenv("TMPDIR")
		} else {
			os.Setenv("TMPDIR", oldT)
		}
	})
	return dir
}

func TestPanelTmpDirIsUnderDataDir(t *testing.T) {
	base := tmpStore(t)
	if got, want := panelTmpDir(), filepath.Join(base, "tmp"); got != want {
		t.Fatalf("临时目录应在数据目录下：想 %s 实际 %s", want, got)
	}
}

func TestSetupPanelTmpCreatesPrivateDirAndPointsTMPDIR(t *testing.T) {
	base := tmpStore(t)
	os.Unsetenv("TMPDIR")

	setupPanelTmp()

	dir := filepath.Join(base, "tmp")
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("目录没建出来：%v", err)
	}
	if !info.IsDir() {
		t.Fatal("建出来的不是目录")
	}
	// 权限必须是 0700：这底下会短暂出现客户的上传包和数据库还原 SQL
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("权限该是 700，实际 %o", perm)
	}
	if got := os.Getenv("TMPDIR"); got != dir {
		t.Fatalf("TMPDIR 没指过去：想 %s 实际 %s", dir, got)
	}
	// 标准库走的就是 os.TempDir()，要跟着变
	if got := os.TempDir(); got != dir {
		t.Fatalf("os.TempDir() 还指着 %s", got)
	}
	// 顺手验一下 os.CreateTemp 真的落在这儿
	f, err := os.CreateTemp("", "probe-*")
	if err != nil {
		t.Fatalf("建临时文件失败：%v", err)
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)
	if filepath.Dir(name) != dir {
		t.Fatalf("临时文件跑到 %s 去了", filepath.Dir(name))
	}
}

func TestSetupPanelTmpKeepsWorkingWhenDirFails(t *testing.T) {
	base := tmpStore(t)
	// 数据目录的位置被一个普通文件占着：建 tmp/ 必然失败
	block := filepath.Join(base, "blocked")
	if err := os.WriteFile(block, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	DataDir = block
	oldT := os.Getenv("TMPDIR")
	setupPanelTmp()
	if got := os.Getenv("TMPDIR"); got != oldT && got != "" {
		t.Fatalf("建目录失败时不该改 TMPDIR，实际变成 %s", got)
	}
}

func TestCleanPanelTmpOnlyDropsOldFiles(t *testing.T) {
	base := tmpStore(t)
	dir := filepath.Join(base, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldF := filepath.Join(dir, "old-half-bundle.tgz")
	freshF := filepath.Join(dir, "fresh-upload.tgz")
	oldDir := filepath.Join(dir, "old-unzip")
	for _, p := range []string{oldF, freshF} {
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 把"旧的"往前拨两天
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(oldF, old, old)
	os.Chtimes(oldDir, old, old)

	cleanPanelTmp(dir)

	if _, err := os.Stat(oldF); !os.IsNotExist(err) {
		t.Fatal("隔夜的大包没清掉")
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("隔夜的解压目录没清掉")
	}
	if _, err := os.Stat(freshF); err != nil {
		t.Fatal("刚传上来的文件被误删了")
	}
}

// 标准库解析超大 multipart 时会在临时目录留一份副本，而且不会自己删。
// 以前没人管，每传一个大备份包就在盘上白留一整份——现在临时目录搬进了
// 数据目录，这条更得钉死：收完必须一个字节不剩。
func TestMultipartTempIsCleanedAfterUpload(t *testing.T) {
	base := tmpStore(t)
	setupPanelTmp()
	dir := filepath.Join(base, "tmp")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "big-backup.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	// 34MB：越过 32MB 的内存阈值，逼标准库真的往盘上写
	chunk := bytes.Repeat([]byte("sanyi"), 1024*1024/5)
	for i := 0; i < 34; i++ {
		if _, err := fw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	mw.Close()

	req := httptest.NewRequest("POST", "/api/backups/import/upload", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(&http.Cookie{Name: "sanyi_session", Value: "x"})
	rec := httptest.NewRecorder()

	// 包是假的，接口会报错，这不影响本测试——只看临时文件有没有留下
	apiBackupImportUpload(rec, req)

	left, _ := os.ReadDir(dir)
	for _, e := range left {
		if strings.HasPrefix(e.Name(), "multipart-") {
			t.Fatalf("收完还留着临时副本：%s", e.Name())
		}
	}
}
