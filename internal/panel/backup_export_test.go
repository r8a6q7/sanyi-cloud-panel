package panel

// 导出备份成 zip：勾几份打一包下载。
//
// 这条路由自己管锁（打包几百兆要跑一阵），所以这里也要盯着两件事：
// 没文件时不能发个空 zip；台账里"记录在、文件没了"的要说清楚，不能悄悄少一份。

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupExportZip(t *testing.T) {
	withTestDB(t, func() {
		old := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = old }()
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		// 两份能打的 + 一份"记录在、文件没了"
		write := func(name, body string) {
			if err := os.WriteFile(filepath.Join(backupsDir(), name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write("backup-20260101-010101.tar.gz", "第一份")
		write("backup-20260102-020202.tar.gz", "第二份")
		db.Backups = []BackupItem{
			{ID: 1, Filename: "backup-20260101-010101.tar.gz", Kind: "full"},
			{ID: 2, Filename: "backup-20260102-020202.tar.gz", Kind: "full"},
			{ID: 3, Filename: "backup-20260103-030303.tar.gz", Kind: "full"}, // 文件不在
		}
		db.Seq["backups"] = 3

		w := httptest.NewRecorder()
		apiBackupExport(w, testReq("GET", "/api/backups/export?ids=1,2,3", ""))
		if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
			t.Fatalf("Content-Type 不对：%q，内容：%s", ct, w.Body.String())
		}
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatalf("回的不是能打开的 zip：%v", err)
		}
		got := map[string]string{}
		for _, f := range zr.File {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			got[f.Name] = string(b)
		}
		if got["backup-20260101-010101.tar.gz"] != "第一份" || got["backup-20260102-020202.tar.gz"] != "第二份" {
			t.Fatalf("两份内容不对：%v", got)
		}
		// 文件不在的那份不能出现在 zip 里当空文件，得在一张纸上说明
		if _, ok := got["backup-20260103-030303.tar.gz"]; ok {
			t.Fatal("文件已经不在了，包里还留个空壳")
		}
		if !strings.Contains(got["缺失的备份.txt"], "backup-20260103-030303.tar.gz") {
			t.Fatalf("缺失说明没写对：%q", got["缺失的备份.txt"])
		}
	})
}

func TestBackupExportRejects(t *testing.T) {
	withTestDB(t, func() {
		old := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = old }()
		_ = os.MkdirAll(backupsDir(), 0o700)
		db.Backups = []BackupItem{{ID: 1, Filename: "backup-20260101-010101.tar.gz"}}

		cases := []struct{ name, url, want string }{
			{"没勾", "/api/backups/export", "先勾几份"},
			{"编号不是数", "/api/backups/export?ids=abc", "看不懂"},
			{"编号不存在", "/api/backups/export?ids=99", "没有编号 99"},
			{"记录在文件没了", "/api/backups/export?ids=1", "都不在本机了"},
		}
		for _, c := range cases {
			w := httptest.NewRecorder()
			apiBackupExport(w, testReq("GET", c.url, ""))
			if ct := w.Header().Get("Content-Type"); strings.Contains(ct, "zip") {
				t.Errorf("%s：不该回 zip", c.name)
				continue
			}
			if !strings.Contains(w.Body.String(), c.want) {
				t.Errorf("%s：提示不对，得到 %s", c.name, w.Body.String())
			}
		}
	})
}

// 同一个文件被两条记录指着（拉回后复用记录那种）只打一次，别在 zip 里出现两份同名。
func TestBackupExportSameFileOnce(t *testing.T) {
	withTestDB(t, func() {
		old := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = old }()
		_ = os.MkdirAll(backupsDir(), 0o700)
		_ = os.WriteFile(filepath.Join(backupsDir(), "backup-20260101-010101.tar.gz"), []byte("x"), 0o600)
		db.Backups = []BackupItem{
			{ID: 1, Filename: "backup-20260101-010101.tar.gz"},
			{ID: 2, Filename: "backup-20260101-010101.tar.gz"},
		}
		w := httptest.NewRecorder()
		apiBackupExport(w, testReq("GET", "/api/backups/export?ids=1,2", ""))
		zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if err != nil {
			t.Fatalf("不是 zip：%v", err)
		}
		n := 0
		for _, f := range zr.File {
			if f.Name == "backup-20260101-010101.tar.gz" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("同一个文件在包里出现了 %d 次", n)
		}
	})
}
