package panel

import (
	"os"
	"testing"
	"time"
)

// 页面写着"30 天到期自动清"。如果只在启动时清一次，长期不重启就是个空承诺，
// 回收站会一直吃磁盘，用户根本不知道空间去哪了。
func TestPurgeExpiredTrashRemovesOnlyExpired(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			old := TrashItem{ID: 1, Name: "old.txt", IsDir: false}
			old.ExpireAt = time.Now().Add(-48 * time.Hour)
			fresh := TrashItem{ID: 2, Name: "fresh.txt", IsDir: false}
			fresh.ExpireAt = time.Now().Add(48 * time.Hour)
			db.Trash = []TrashItem{old, fresh}

			// 两条都在盘上造出来
			for _, id := range []int{1, 2} {
				_ = os.MkdirAll(trashItemPath(id), 0o700)
				_ = os.WriteFile(trashItemPath(id)+"/f.txt", []byte("x"), 0o600)
			}

			purgeExpiredTrash()

			if len(db.Trash) != 1 || db.Trash[0].ID != 2 {
				t.Fatalf("清理后应该只剩第 2 条，实际 %+v", db.Trash)
			}
			if _, err := os.Lstat(trashItemPath(1)); !os.IsNotExist(err) {
				t.Fatal("过期那条的文件还在盘上，等于没清")
			}
			if _, err := os.Lstat(trashItemPath(2)); err != nil {
				t.Fatal("没过期的那条被误删了")
			}
		})
	})
}
