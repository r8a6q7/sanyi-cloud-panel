package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// 删备份记录时文件删不掉，不能把记录抹掉还说「备份已删」——
// 那样列表上看不见了，盘上还占着，用户永远不知道空间去哪了。

func withBackupsDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	oldData, oldDB := DataDir, db
	DataDir = root
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "t"}}
	t.Cleanup(func() { DataDir, db = oldData, oldDB })
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func adminReq(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	return r.WithContext(context.WithValue(r.Context(), sessKey, &Session{UID: 1, Username: "admin", Role: RoleAdmin, Token: "t"}))
}

func TestDeleteBackupKeepsRecordWhenFileStuck(t *testing.T) {
	withBackupsDir(t)

	// 拿一个删不掉的当目标：Filename 指到一个非空目录，os.Remove 会报 ENOTEMPTY
	sub := filepath.Join(backupsDir(), "stuck")
	if err := os.MkdirAll(filepath.Join(sub, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	db.Backups = []BackupItem{{ID: 1, Filename: "stuck", Kind: "full"}}

	r := adminReq("DELETE", "/api/backups/1")
	r.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiBackupDelete(w, r)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)

	if resp.Code == 0 {
		t.Fatalf("文件没删掉却报了成功：%s", w.Body.String())
	}
	if len(db.Backups) != 1 {
		t.Fatal("文件还在盘上，记录却被抹了，用户再也看不到它占着空间")
	}
	if _, err := os.Stat(sub); err != nil {
		t.Fatal("文件被删掉了，可记录还留着，前后不一致")
	}
}

func TestOrphanBackupsFound(t *testing.T) {
	withBackupsDir(t)

	if err := os.WriteFile(filepath.Join(backupsDir(), "known.tar.gz"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupsDir(), "orphan.tar.gz"), []byte("bb"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 其它文件不算孤儿
	if err := os.WriteFile(filepath.Join(backupsDir(), "store-backup.json"), []byte("c"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.Backups = []BackupItem{{ID: 1, Filename: "known.tar.gz"}}

	got := orphanBackups()
	if len(got) != 1 {
		t.Fatalf("孤儿包数不对，应是 1 个，实际 %d 个：%v", len(got), got)
	}
	if got[0]["filename"] != "orphan.tar.gz" {
		t.Fatalf("认错了孤儿：%v", got[0])
	}
}

func TestBackupCleanupRemovesOnlyOrphans(t *testing.T) {
	withBackupsDir(t)

	keep := filepath.Join(backupsDir(), "known.tar.gz")
	orph := filepath.Join(backupsDir(), "orphan.tar.gz")
	for _, p := range []string{keep, orph} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db.Backups = []BackupItem{{ID: 1, Filename: "known.tar.gz"}}

	w := httptest.NewRecorder()
	apiBackupCleanup(w, adminReq("POST", "/api/backups/cleanup"))

	var resp struct {
		Code int `json:"code"`
		Data struct {
			Removed int `json:"removed"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Code != 0 {
		t.Fatalf("清理失败：%s", w.Body.String())
	}
	if resp.Data.Removed != 1 {
		t.Fatalf("应清掉 1 个，实际 %d：%s", resp.Data.Removed, w.Body.String())
	}
	if _, err := os.Stat(orph); !os.IsNotExist(err) {
		t.Fatal("孤儿包还在")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("把有记录的备份包也删了，这是数据丢失")
	}
}
