package panel

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// 恢复全量备份会把整份台账盖回去，连账号密码一起换。
// 备份之后改过密码的人，一恢复就得用旧密码；恢复别人给的包更糟——
// 包里的 admin 是别人的密码，谁也不知道是什么。两种都会把人锁在门外。
// 所以恢复完，正在操作的这个账号必须原样还在。

func writeBackupPkg(t *testing.T, path string, storeJSON []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: "store/store.json", Mode: 0o600, Size: int64(len(storeJSON))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(storeJSON); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreKeepsCurrentAdmin(t *testing.T) {
	root := t.TempDir()

	oldDataDir, oldDBPath, oldWeb, oldFree := DataDir, DBPath, NginxWebRoot, freeBytesAt
	DataDir = root
	DBPath = filepath.Join(root, "store.json")
	NginxWebRoot = filepath.Join(root, "wwwroot")
	freeBytesAt = func(string) int64 { return 1 << 30 }
	defer func() { DataDir, DBPath, NginxWebRoot, freeBytesAt = oldDataDir, oldDBPath, oldWeb, oldFree }()

	if err := os.MkdirAll(filepath.Join(root, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 备份那一刻的台账：admin 用的是"旧密码"
	oldHash := hashPassword("Old-Pass-From-Backup")
	pkgStore := Store{
		Settings: map[string]string{"panel_name": "备份里的名字"},
		Seq:      map[string]int{},
		Users: []User{{
			ID: 1, Username: "admin", Password: oldHash, Role: RoleAdmin, Status: 1,
			SessToken: "token-from-backup",
		}},
	}
	pkgBytes, err := json.MarshalIndent(&pkgStore, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	pkgName := "backup-test.tar.gz"
	writeBackupPkg(t, filepath.Join(root, "backups", pkgName), pkgBytes)

	// 现在的台账：同一个人已经改过密码，手上这个会话令牌是新的
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()
	curHash := hashPassword("New-Pass-Current")
	admin := User{ID: 1, Username: "admin", Password: curHash, Role: RoleAdmin, Status: 1,
		SessToken: "current-token"}
	db.Users = []User{admin}
	db.Backups = []BackupItem{{ID: 1, Filename: pkgName, Kind: "full"}}
	db.save()

	r := httptest.NewRequest("POST", "/api/backup/1/restore", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{
		UID: 1, Username: "admin", Role: RoleAdmin, Token: "current-token",
	}))
	r.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiBackupRestore(w, r)

	if w.Code != 200 {
		t.Fatalf("恢复接口出错：%s", w.Body.String())
	}

	// 1) 台账确实换成了备份里的（证明恢复本身生效了）
	if db.getSetting("panel_name") != "备份里的名字" {
		t.Fatalf("台账没换成备份里那份，恢复没生效：%q", db.getSetting("panel_name"))
	}

	// 2) 当前这个账号的密码和令牌必须原样还在 —— 不然恢复完就被锁在外面
	var got *User
	for i := range db.Users {
		if db.Users[i].Username == "admin" {
			got = &db.Users[i]
		}
	}
	if got == nil {
		t.Fatal("恢复完 admin 账号没了，谁也进不来了")
	}
	if !checkPassword(got.Password, "New-Pass-Current") {
		t.Fatal("恢复把密码换回备份时的了，用户拿现在的密码登不进去")
	}
	if checkPassword(got.Password, "Old-Pass-From-Backup") {
		t.Fatal("恢复后用的是备份里的旧密码，等于把门交给了做过备份的人")
	}
	if got.SessToken != "current-token" {
		t.Fatal("会话令牌被换掉了，恢复完这个窗口立刻掉线")
	}
	if got.Role != RoleAdmin {
		t.Fatal("恢复完这个账号不是管理员了，管不动面板")
	}
}

func TestRestoreAddsAdminWhenMissingInPackage(t *testing.T) {
	root := t.TempDir()

	oldDataDir, oldDBPath, oldWeb, oldFree := DataDir, DBPath, NginxWebRoot, freeBytesAt
	DataDir = root
	DBPath = filepath.Join(root, "store.json")
	NginxWebRoot = filepath.Join(root, "wwwroot")
	freeBytesAt = func(string) int64 { return 1 << 30 }
	defer func() { DataDir, DBPath, NginxWebRoot, freeBytesAt = oldDataDir, oldDBPath, oldWeb, oldFree }()

	if err := os.MkdirAll(filepath.Join(root, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 包里一个账号都没有（比如从别的地方拼出来的包）
	pkgStore := Store{Settings: map[string]string{"panel_name": "空账号的包"}, Seq: map[string]int{}}
	pkgBytes, _ := json.MarshalIndent(&pkgStore, "", "  ")
	pkgName := "backup-empty.tar.gz"
	writeBackupPkg(t, filepath.Join(root, "backups", pkgName), pkgBytes)

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()
	admin := User{ID: 1, Username: "admin", Password: hashPassword("Still-Works-123"),
		Role: RoleAdmin, Status: 1, SessToken: "cur2"}
	db.Users = []User{admin}
	db.Backups = []BackupItem{{ID: 1, Filename: pkgName, Kind: "full"}}
	db.save()

	r := httptest.NewRequest("POST", "/api/backup/1/restore", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{
		UID: 1, Username: "admin", Role: RoleAdmin, Token: "cur2",
	}))
	r.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiBackupRestore(w, r)

	if w.Code != 200 {
		t.Fatalf("恢复接口出错：%s", w.Body.String())
	}
	// 包里没账号，也得把当前账号补回去，否则面板连个能登的人都没有
	if db.findUser("admin") == nil {
		t.Fatal("包里没有账号，恢复后又没把当前账号补回去，这个面板彻底没人能登了")
	}
}
