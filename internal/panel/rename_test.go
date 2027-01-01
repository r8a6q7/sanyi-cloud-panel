// 改名这条路上最容易出的"点一下就没了一个文件"——底层 os.Rename 会静默覆盖。
package panel

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func renameSetup(t *testing.T) string {
	t.Helper()
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	t.Cleanup(func() { NginxWebRoot = oldRoot })

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	t.Cleanup(func() { DBPath = oldDBPath })

	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	t.Cleanup(func() { db = oldDB })

	dir := filepath.Join(NginxWebRoot, "mysite")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func renameCall(t *testing.T, path, name string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"path": path, "name": name})
	r := httptest.NewRequest("POST", "/api/files/rename", strings.NewReader(string(body)))
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w := httptest.NewRecorder()
	apiFilesRename(w, r)
	return w.Body.String()
}

func TestRenameRefusesToOverwrite(t *testing.T) {
	dir := renameSetup(t)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("甲"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("乙"), 0o644)

	out := renameCall(t, "mysite/a.txt", "b.txt")
	if !strings.Contains(out, `"code":1`) || !strings.Contains(out, "已经有了") {
		t.Fatalf("重名该拒绝并说清楚，实际：%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "b.txt")); string(b) != "乙" {
		t.Fatalf("同名的文件被顶掉了：%q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "甲" {
		t.Fatalf("原文件不该动：%q", string(b))
	}
}

func TestRenameSameNameIsRefused(t *testing.T) {
	dir := renameSetup(t)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("甲"), 0o644)
	out := renameCall(t, "mysite/a.txt", "a.txt")
	if !strings.Contains(out, "名字没变") {
		t.Fatalf("改成同名应该说「没变」，实际：%s", out)
	}
}

func TestRenameWorks(t *testing.T) {
	dir := renameSetup(t)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("甲"), 0o644)

	out := renameCall(t, "mysite/a.txt", "新的名字.txt")
	if !strings.Contains(out, `"code":0`) {
		t.Fatalf("正常改名该成功，实际：%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "新的名字.txt")); err != nil {
		t.Fatalf("新名字的文件没出现：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); err == nil {
		t.Fatal("旧名字的文件还在，等于复制了一份")
	}
}

func TestRenameRejectsPathTraversal(t *testing.T) {
	dir := renameSetup(t)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("甲"), 0o644)
	out := renameCall(t, "mysite/a.txt", "../../逃出去.txt")
	if !strings.Contains(out, `"code":1`) {
		t.Fatalf("带 .. 的名字必须拒绝，实际：%s", out)
	}
}
