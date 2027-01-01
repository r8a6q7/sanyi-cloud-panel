package panel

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

// 磁盘上有一份、台账里没有的回收站条目：页面上永远看不到，也不会被
// 30 天到期清理碰到（清理只认台账）。必须能被列出来、也能一键清掉。
func TestOrphanTrashDetectAndPurge(t *testing.T) {
	trashEnv(t, "known")
	// 多造两个"台账里没有"的条目，编号跟已有的错开
	for _, id := range []int{901, 902} {
		p := trashItemPath(id)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "x.bin"), []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ids, bytes := orphanTrashStats()
	if len(ids) != 2 || ids[0] != 901 || ids[1] != 902 {
		t.Fatalf("孤儿没认出来：%v", ids)
	}
	if bytes != 10 {
		t.Fatalf("孤儿占用算错了：%d", bytes)
	}
	removed, freed := purgeOrphanTrash()
	if removed != 2 || freed != 10 {
		t.Fatalf("清理结果不对：removed=%d freed=%d", removed, freed)
	}
	// 台账里那条不许被碰到
	if _, err := os.Stat(trashItemPath(1)); err != nil {
		t.Fatal("有台账的条目被误删了")
	}
	if len(orphanTrashItems()) != 0 {
		t.Fatal("清完还剩孤儿")
	}
}

// 彻底删除：先删磁盘，删成功了才摘记录。
// 反过来的话，几个 G 的目录删到一半失败，记录已经没了，剩下的半个目录就再也找不到。
func TestPurgeTrashKeepsRecordWhenRemoveFails(t *testing.T) {
	trashEnv(t, "big")
	orig := trashRemoveAll
	defer func() { trashRemoveAll = orig }()
	trashRemoveAll = func(p string) error { return errors.New("删到一半失败") }
	if err := purgeTrash(1); err == nil {
		t.Fatal("删不掉却回成功了")
	}
	if len(db.Trash) != 1 {
		t.Fatal("磁盘没删干净，台账却已经摘掉了——剩下的半个目录就永远找不到了")
	}
	if _, err := os.Stat(trashItemPath(1)); err != nil {
		t.Fatal("磁盘条目不该消失")
	}
}

// 正常情况：磁盘和台账一起清掉。
func TestPurgeTrashRemovesBoth(t *testing.T) {
	trashEnv(t, "a", "b")
	if err := purgeTrash(1); err != nil {
		t.Fatalf("正常删除报错了：%v", err)
	}
	if len(db.Trash) != 1 || db.Trash[0].ID != 2 {
		t.Fatalf("台账摘错了：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(1)); !os.IsNotExist(err) {
		t.Fatal("磁盘上还留着")
	}
	if _, err := os.Stat(trashItemPath(2)); err != nil {
		t.Fatal("不该动到别的条目")
	}
}
