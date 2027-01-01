package panel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 上传写到一半失败，原来那个文件必须原封不动。
// 直接往目标写的话，磁盘一满就把人家首页毁成半截 —— 而提示只说"写入失败"，
// 用户以为没改动，回头一看网站白了。

func uploadReq(t *testing.T, siteName, fileName, content string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", siteName)
	fw, err := mw.CreateFormFile("file", fileName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/api/files/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestUploadFailureKeepsOldFile(t *testing.T) {
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = oldRoot }()

	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldDBPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	defer func() { db = old }()

	siteDir := filepath.Join(NginxWebRoot, "mysite")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(siteDir, "index.html")
	if err := os.WriteFile(index, []byte("<h1>原来的首页</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 模拟写到一半磁盘满了
	oldCopy := fileCopy
	fileCopy = func(dst io.Writer, src io.Reader) (int64, error) {
		_, _ = src.Read(make([]byte, 4)) // 假装写了几个字节
		return 0, errors.New("no space left on device")
	}
	defer func() { fileCopy = oldCopy }()

	// 目标同名，带上"确认覆盖"，让流程真的走到写入那一步
	r := uploadReq(t, "mysite", "index.html", "<h1>新首页</h1>")
	r.Header.Set("X-Sanyi-Overwrite", "1")
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w := httptest.NewRecorder()
	apiFilesUpload(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("接口应正常返回业务错误，实际 HTTP %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"code":1`) {
		t.Fatalf("写入失败却没报错：%s", w.Body.String())
	}

	// 关键：原文件一个字节都不能变
	got, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("原文件没了：%v", err)
	}
	if string(got) != "<h1>原来的首页</h1>" {
		t.Fatalf("上传失败却把原文件改掉了：%q", string(got))
	}

	// 临时文件也不能留在站点目录里
	entries, _ := os.ReadDir(siteDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".sanyi-upload-") {
			t.Fatalf("失败后临时文件没清理：%s，站目录里会越堆越多", e.Name())
		}
	}
}

// 同名文件不能再默默顶掉：先问一句；确认覆盖后旧文件进回收站，能捞回来。
func TestUploadSameNameAsksFirst(t *testing.T) {
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = oldRoot }()

	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldDBPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	defer func() { db = old }()

	siteDir := filepath.Join(NginxWebRoot, "mysite")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(siteDir, "index.html")
	if err := os.WriteFile(index, []byte("旧"), 0o640); err != nil {
		t.Fatal(err)
	}

	// 第一次：撞同名，只问一句，一个字节都不能动
	r := uploadReq(t, "mysite", "index.html", "新内容")
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w := httptest.NewRecorder()
	apiFilesUpload(w, r)
	if !strings.Contains(w.Body.String(), `"code":2`) {
		t.Fatalf("同名时应该先问一句，实际：%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "同名文件") {
		t.Fatalf("提示得说清是同名文件：%s", w.Body.String())
	}
	if got, _ := os.ReadFile(index); string(got) != "旧" {
		t.Fatalf("没确认就把原文件顶掉了：%q", string(got))
	}

	// 第二次：确认覆盖，才真替换；旧文件进回收站
	r2 := uploadReq(t, "mysite", "index.html", "新内容")
	r2.Header.Set("X-Sanyi-Overwrite", "1")
	r2 = r2.WithContext(context.WithValue(r2.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w2 := httptest.NewRecorder()
	apiFilesUpload(w2, r2)
	if !strings.Contains(w2.Body.String(), `"code":0`) {
		t.Fatalf("确认覆盖后仍然失败：%s", w2.Body.String())
	}
	got, _ := os.ReadFile(index)
	if string(got) != "新内容" {
		t.Fatalf("内容没换成新的：%q", string(got))
	}
	// 权限要沿用原来的，不能变成 0600 —— 那样 nginx 就读不到了
	fi, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("覆盖后权限被改成了 %v，nginx 可能读不到", fi.Mode().Perm())
	}
	if len(db.Trash) != 1 {
		t.Fatalf("旧文件应该进回收站，实际回收站有 %d 条", len(db.Trash))
	}
	bak, rerr := os.ReadFile(trashItemPath(db.Trash[0].ID))
	if rerr != nil {
		t.Fatalf("回收站里的文件读不到：%v", rerr)
	}
	if string(bak) != "旧" {
		t.Fatalf("回收站里不是旧内容：%q", string(bak))
	}
}
