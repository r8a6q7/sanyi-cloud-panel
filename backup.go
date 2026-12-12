// 文件备份与恢复：打包成 tar.gz，恢复先进临时区再归位。
package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// findDatabaseByName 按库名找纳管记录，找不到返回 nil。
func findDatabaseByName(name string) *Database {
	for i := range db.Dbs {
		if db.Dbs[i].Name == name {
			return &db.Dbs[i]
		}
	}
	return nil
}

// BackupItem 备份台账
type BackupItem struct {
	ID        int    `json:"id"`
	Filename  string `json:"filename"`
	Kind      string `json:"kind"` // full 全部 / path 指定
	Note      string `json:"note"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"created_at"`
}

func backupsDir() string { return filepath.Join(DataDir, "backups") }

// apiBackupCreate 建备份：带 path 备份指定文件，不带就备份全部网站文件+台账
func apiBackupCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	rel := strVal(m, "path")
	ts := time.Now().Format("20060102-150405")
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		failJSON(w, "备份目录建不起来，看磁盘是不是满了", 1)
		return
	}

	entries := []archiveEntry{}
	kind, note := "full", "全部网站文件和面板台账"
	if rel != "" {
		p, err := safePath(rel)
		if err != nil {
			failJSON(w, "无权访问这个路径", 1)
			return
		}
		if _, err := os.Lstat(p); err != nil {
			failJSON(w, "文件不存在", 1)
			return
		}
		entries = append(entries, archiveEntry{p, "files/" + filepath.ToSlash(rel)})
		kind, note = "path", rel
	} else {
		// 备份站点根目录下每个条目
		children, err := os.ReadDir(NginxWebRoot)
		if err == nil {
			for _, c := range children {
				entries = append(entries, archiveEntry{
					filepath.Join(NginxWebRoot, c.Name()),
					"files/" + c.Name(),
				})
			}
		}
		// 面板台账单独一份
		if _, err := os.Lstat(DBPath); err == nil {
			entries = append(entries, archiveEntry{DBPath, "store/store.json"})
		}
		// 每个纳管的数据库导出成 SQL，连数据一起备份
		sqlDir := filepath.Join(DataDir, "tmp-sql")
		_ = os.RemoveAll(sqlDir)
		if len(db.Dbs) > 0 {
			if err := os.MkdirAll(sqlDir, 0o700); err != nil {
				failJSON(w, "临时目录建不起来，备份停止", 1)
				return
			}
			for _, rec := range db.Dbs {
				sqlFile := filepath.Join(sqlDir, rec.Name+".sql")
				if err := dumpDatabase(rec, sqlFile); err != nil {
					_ = os.RemoveAll(sqlDir)
					failJSON(w, err.Error(), 1)
					return
				}
				entries = append(entries, archiveEntry{sqlFile, "sql/" + rec.Name + ".sql"})
			}
		}
	}
	// 打包后清理临时 SQL 目录
	defer os.RemoveAll(filepath.Join(DataDir, "tmp-sql"))

	fname := "backup-" + ts + ".tar.gz"
	fpath := filepath.Join(backupsDir(), fname)
	if err := createTarGz(fpath, entries); err != nil {
		failJSON(w, "备份失败："+err.Error(), 1)
		return
	}
	info, _ := os.Stat(fpath)
	item := BackupItem{
		ID: db.next("backups"), Filename: fname, Kind: kind, Note: note,
		Size: info.Size(), CreatedAt: now(),
	}
	db.Backups = append(db.Backups, item)
	db.save()
	db.logOp(sessionOf(r).Username, "创建备份", fname)
	okJSON(w, map[string]any{"id": item.ID, "size_str": humanSize(item.Size)},
		"备份完成，存在面板自己的备份目录里")
}

func apiBackupList(w http.ResponseWriter, r *http.Request) {
	items := []map[string]any{}
	for _, b := range db.Backups {
		exists := true
		if _, err := os.Lstat(filepath.Join(backupsDir(), b.Filename)); err != nil {
			exists = false
		}
		items = append(items, map[string]any{
			"id": b.ID, "filename": b.Filename, "kind": b.Kind, "note": b.Note,
			"size_str": humanSize(b.Size), "created_at": b.CreatedAt, "exists": exists,
		})
	}
	okJSON(w, map[string]any{"items": items}, "")
}

func apiBackupRestore(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var found *BackupItem
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			found = &db.Backups[i]
			break
		}
	}
	if found == nil {
		failJSON(w, "没有这条备份", 1)
		return
	}
	archive := filepath.Join(backupsDir(), found.Filename)
	if _, err := os.Lstat(archive); err != nil {
		failJSON(w, "备份文件已经不在了", 1)
		return
	}

	// 先解到临时区，确认没坏再归位
	staging := filepath.Join(DataDir, "restore-staging")
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		failJSON(w, "临时目录建不起来", 1)
		return
	}
	if err := extractTarGz(archive, staging); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	// 恢复文件：临时区 files/ 整体并回站点根目录
	srcFiles := filepath.Join(staging, "files")
	if _, err := os.Lstat(srcFiles); err == nil {
		children, _ := os.ReadDir(srcFiles)
		for _, c := range children {
			from := filepath.Join(srcFiles, c.Name())
			to := filepath.Join(NginxWebRoot, c.Name())
			// 覆盖前把当前文件挪进回收站，恢复错了能退
			if _, err := os.Lstat(to); err == nil {
				if _, terr := moveToTrash(to); terr != nil {
					failJSON(w, "当前文件没挪进回收站，为防覆盖已停止", 1)
					return
				}
			}
			if rerr := os.Rename(from, to); rerr != nil {
				if cerr := copyTree(from, to); cerr != nil {
					failJSON(w, "文件归位失败，原文件在回收站里", 1)
					return
				}
			}
		}
	}

	// 恢复台账：先备份当前台账再替换
	srcStore := filepath.Join(staging, "store", "store.json")
	if _, err := os.Lstat(srcStore); err == nil {
		if _, err := moveToTrash(DBPath); err != nil {
			failJSON(w, "当前台账没挪进回收站，为防覆盖已停止", 1)
			return
		}
		if rerr := os.Rename(srcStore, DBPath); rerr != nil {
			failJSON(w, "台账归位失败，旧台账在回收站里", 1)
			return
		}
	}

	// 恢复数据库：staging/sql 里每个 .sql 按文件名匹配纳管库导回
	sqlStage := filepath.Join(staging, "sql")
	if sqlFiles, err := os.ReadDir(sqlStage); err == nil {
		for _, f := range sqlFiles {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".sql") {
				continue
			}
			dbName := strings.TrimSuffix(f.Name(), ".sql")
			rec := findDatabaseByName(dbName)
			if rec == nil {
				// 台账里没有这个库就跳过，不往陌生库导数据
				continue
			}
			if err := importDatabase(*rec, filepath.Join(sqlStage, f.Name())); err != nil {
				failJSON(w, err.Error(), 1)
				return
			}
		}
	}

	_ = os.RemoveAll(staging)
	db.logOp(sessionOf(r).Username, "恢复备份", found.Filename)
	okJSON(w, nil, "恢复完成，建议刷新页面确认")
}

func apiBackupDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			_ = os.Remove(filepath.Join(backupsDir(), db.Backups[i].Filename))
			db.Backups = append(db.Backups[:i], db.Backups[i+1:]...)
			db.save()
			db.logOp(sessionOf(r).Username, "删除备份", itoa(id))
			okJSON(w, nil, "备份已删")
			return
		}
	}
	failJSON(w, "没有这条备份", 1)
}

func apiBackupDownload(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for _, b := range db.Backups {
		if b.ID == id {
			p := filepath.Join(backupsDir(), b.Filename)
			if _, err := os.Lstat(p); err != nil {
				failJSON(w, "备份文件已经不在了", 1)
				return
			}
			fname := filepath.Base(p)
			w.Header().Set("Content-Disposition",
				"attachment; filename=\""+fname+"\"")
			http.ServeFile(w, r, p)
			return
		}
	}
	failJSON(w, "没有这条备份", 1)
}
