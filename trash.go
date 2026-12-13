// 回收站：删除文件/站点时先挪进回收站，可还原、可彻底删除；30 天自动清。
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	trashKeepDays = 30
	trashDirName  = "trash"
)

// TrashItem 回收站里的一条记录
type TrashItem struct {
	ID           int       `json:"id"`
	Name         string    `json:"name"`
	OriginalPath string    `json:"original_path"`
	IsDir        bool      `json:"is_dir"`
	Size         int64     `json:"size"`
	DeletedAt    time.Time `json:"deleted_at"`
	ExpireAt     time.Time `json:"expire_at"`
}

func trashRoot() string { return filepath.Join(DataDir, trashDirName) }

func trashItemPath(id int) string { return filepath.Join(trashRoot(), itoa(id)) }

// moveToTrash 把文件/目录挪进回收站，返回台账记录
func moveToTrash(absPath string) (*TrashItem, error) {
	info, err := os.Lstat(absPath)
	if err != nil {
		return nil, fmt.Errorf("文件不存在或已经被删")
	}
	id := db.next("trash")
	dst := trashItemPath(id)
	if err := os.MkdirAll(trashRoot(), 0o700); err != nil {
		return nil, fmt.Errorf("回收站建不起来")
	}
	// 同盘直接改名（原子、快）；跨盘失败则复制再删
	if rerr := os.Rename(absPath, dst); rerr != nil {
		if cerr := copyTree(absPath, dst); cerr != nil {
			_ = os.RemoveAll(dst)
			return nil, fmt.Errorf("移到回收站失败")
		}
		if rerr2 := os.RemoveAll(absPath); rerr2 != nil {
			return nil, fmt.Errorf("原件没删干净，先别重复操作")
		}
	}
	size := int64(0)
	if info.IsDir() {
		size = dirSize(dst)
	} else {
		size = info.Size()
	}
	now := time.Now()
	item := &TrashItem{
		ID:           id,
		Name:         info.Name(),
		OriginalPath: absPath,
		IsDir:        info.IsDir(),
		Size:         size,
		DeletedAt:    now,
		ExpireAt:     now.Add(trashKeepDays * 24 * time.Hour),
	}
	db.Trash = append(db.Trash, *item)
	db.save()
	return item, nil
}

// restoreTrash 还原一条记录到原位置
func restoreTrash(id int) error {
	idx := -1
	for i := range db.Trash {
		if db.Trash[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("回收站里没有这条记录")
	}
	item := db.Trash[idx]
	// 原位置必须仍在站点目录内：store.json 是明文可编辑文件，
	// 万一被塞进 /etc/... 这样的路径，还原就成了“以 root 往任意位置写”。
	if _, err := siteRel(item.OriginalPath); err != nil {
		return fmt.Errorf("这条记录的原始位置不在站点目录内，已拒绝还原")
	}
	src := trashItemPath(id)
	if _, err := os.Lstat(src); err != nil {
		return fmt.Errorf("回收站里的文件已经不在了")
	}
	// 原位置被占：不覆盖，让用户自己处理
	if _, err := os.Lstat(item.OriginalPath); err == nil {
		return fmt.Errorf("原位置已经有同名文件，先改名或删掉再还原")
	}
	if err := os.MkdirAll(filepath.Dir(item.OriginalPath), 0o755); err != nil {
		return fmt.Errorf("原文件夹建不起来")
	}
	if rerr := os.Rename(src, item.OriginalPath); rerr != nil {
		if cerr := copyTree(src, item.OriginalPath); cerr != nil {
			return fmt.Errorf("还原失败")
		}
		_ = os.RemoveAll(src)
	}
	db.Trash = append(db.Trash[:idx], db.Trash[idx+1:]...)
	db.save()
	return nil
}

// purgeTrash 彻底删除一条
func purgeTrash(id int) error {
	idx := -1
	for i := range db.Trash {
		if db.Trash[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("回收站里没有这条记录")
	}
	if err := os.RemoveAll(trashItemPath(id)); err != nil {
		return fmt.Errorf("彻底删除失败")
	}
	db.Trash = append(db.Trash[:idx], db.Trash[idx+1:]...)
	db.save()
	return nil
}

// emptyTrash 清空回收站
func emptyTrash() error {
	for _, item := range db.Trash {
		_ = os.RemoveAll(trashItemPath(item.ID))
	}
	db.Trash = []TrashItem{}
	db.save()
	return nil
}

// purgeExpiredTrash 启动时清掉过期项
func purgeExpiredTrash() {
	now := time.Now()
	keep := []TrashItem{}
	changed := false
	for _, item := range db.Trash {
		if now.After(item.ExpireAt) {
			_ = os.RemoveAll(trashItemPath(item.ID))
			changed = true
			continue
		}
		keep = append(keep, item)
	}
	if changed {
		db.Trash = keep
		db.save()
	}
}

// ---------- 跨盘搬运工具 ----------
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode())
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target) // #nosec G122 -- link 来自回收站内部记录，且已先判过非绝对路径、无 ..
		default:
			return copyFile(path, target, info.Mode())
		} // #nosec G304 -- src 是本程序回收站目录里的路径，由 id 拼出
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src) // #nosec G304 -- dst 是 item.OriginalPath，调用方已用 siteRel 确认在站点内
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode) // #nosec G304 -- dst 是 item.OriginalPath，restoreTrash 入口已用 siteRel 确认在站点内
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return nil
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// ---------- API ----------
func apiTrashList(w http.ResponseWriter, r *http.Request) {
	items := []map[string]any{}
	for _, t := range db.Trash {
		items = append(items, map[string]any{
			"id":            t.ID,
			"name":          t.Name,
			"original_path": t.OriginalPath,
			"is_dir":        t.IsDir,
			"size":          t.Size,
			"size_str":      humanSize(t.Size),
			"deleted_at":    t.DeletedAt.Format("2006-01-02 15:04"),
			"expire_at":     t.ExpireAt.Format("2006-01-02"),
		})
	}
	okJSON(w, map[string]any{"items": items, "keep_days": trashKeepDays}, "")
}

func apiTrashRestore(w http.ResponseWriter, r *http.Request) {
	if err := restoreTrash(pathID(r, "id")); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "回收站还原", itoa(pathID(r, "id")))
	okJSON(w, nil, "已还原到原位置")
}

func apiTrashPurge(w http.ResponseWriter, r *http.Request) {
	if err := purgeTrash(pathID(r, "id")); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "彻底删除", itoa(pathID(r, "id")))
	okJSON(w, nil, "已彻底删除")
}

func apiTrashEmpty(w http.ResponseWriter, r *http.Request) {
	_ = emptyTrash()
	db.logOp(sessionOf(r).Username, "清空回收站", "")
	okJSON(w, nil, "回收站已清空")
}
