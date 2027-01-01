package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// trashEnv 把回收站根挪到临时目录，并造出 n 条台账 + 磁盘条目。
func trashEnv(t *testing.T, names ...string) []TrashItem {
	t.Helper()
	dir := t.TempDir()
	oldData, oldPath, oldDB := DataDir, DBPath, db
	DataDir = dir
	DBPath = filepath.Join(dir, "store.json")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { DataDir, DBPath, db = oldData, oldPath, oldDB })
	if err := os.MkdirAll(trashRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	var items []TrashItem
	for i, n := range names {
		id := i + 1
		p := trashItemPath(id)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "f.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		it := TrashItem{ID: id, Name: n, OriginalPath: "/tmp/" + n, IsDir: true,
			DeletedAt: time.Now(), ExpireAt: time.Now().Add(24 * time.Hour)}
		items = append(items, it)
		db.Trash = append(db.Trash, it)
	}
	return items
}

// 有一条删不掉时，清空回收站不能把它的台账一起抹掉：
// 否则那份东西还在磁盘上占地方，页面上再也看不到、也没法再删。
func TestEmptyTrashKeepsUndeletable(t *testing.T) {
	trashEnv(t, "a", "b")
	orig := trashRemoveAll
	defer func() { trashRemoveAll = orig }()
	trashRemoveAll = func(p string) error {
		if filepath.Base(p) == "2" {
			return errors.New("文件正被占用")
		}
		return os.RemoveAll(p)
	}
	removed, kept := emptyTrash()
	if removed != 1 || len(kept) != 1 || kept[0] != "b" {
		t.Fatalf("清掉的/留下的不对：removed=%d kept=%v", removed, kept)
	}
	if len(db.Trash) != 1 || db.Trash[0].Name != "b" {
		t.Fatalf("删不掉的那条台账被抹掉了，磁盘上那份就成了隐形占用：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(2)); err != nil {
		t.Fatal("删不掉的条目磁盘上也不见了，测试现场不对")
	}
}

// 到期自动清理：删不掉就留着下一轮再试，不能只删台账。
func TestPurgeExpiredKeepsUndeletable(t *testing.T) {
	items := trashEnv(t, "old")
	orig := trashRemoveAll
	defer func() { trashRemoveAll = orig }()
	trashRemoveAll = func(p string) error { return errors.New("权限不对") }
	db.Trash[0].ExpireAt = time.Now().Add(-time.Hour)
	purgeExpiredTrash()
	if len(db.Trash) != 1 {
		t.Fatalf("到期但删不掉，台账不该消失：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(items[0].ID)); err != nil {
		t.Fatal("磁盘条目没了，测试现场不对")
	}
}

// 能删的照旧删干净。
func TestPurgeExpiredRemovesWhenOk(t *testing.T) {
	trashEnv(t, "old")
	db.Trash[0].ExpireAt = time.Now().Add(-time.Hour)
	purgeExpiredTrash()
	if len(db.Trash) != 0 {
		t.Fatalf("该清的没清：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(1)); !os.IsNotExist(err) {
		t.Fatal("台账清了，磁盘上还留着")
	}
}
