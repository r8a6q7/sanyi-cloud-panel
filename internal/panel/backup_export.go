package panel

// 把几份备份打包成一个 zip 导给用户。
//
// 为什么要有：单份下载早就有，但真要"挪个地方存着"时，人是一挑好几份，
// 一份一份点下载、再自己找文件夹归拢，桌面很快就成一堆 backup-xxx.tar.gz。
// 这里一次选、一个 zip、浏览器自己问存哪儿。

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 一次最多打 50 份：再多浏览器那头等不住，机器上也白占 IO。
const backupExportMax = 50

type backupFileRef struct {
	path string
	name string
}

// pickBackupFiles 把勾的编号翻译成文件清单。调用方负责持锁。
// badID 非 0 表示这个编号根本没这条记录；missing 是记录在、文件不在的。
func pickBackupFiles(ids []int) (files []backupFileRef, missing []string, badID int) {
	seen := map[string]bool{}
	for _, id := range ids {
		found := false
		for _, b := range db.Backups {
			if b.ID != id {
				continue
			}
			found = true
			p, okName := backupArchivePath(b.Filename)
			if !okName {
				missing = append(missing, b.Filename)
				break
			}
			if _, err := os.Lstat(p); err != nil {
				missing = append(missing, b.Filename)
				break
			}
			// 同一个文件被两条记录指着（拉回后复用记录的情况）只打一次
			if !seen[b.Filename] {
				seen[b.Filename] = true
				files = append(files, backupFileRef{path: p, name: filepath.Base(b.Filename)})
			}
			break
		}
		if !found {
			return nil, nil, id
		}
	}
	return files, missing, 0
}

func apiBackupExport(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("ids"))
	if raw == "" {
		failJSON(w, "先勾几份再点导出", 1)
		return
	}
	var ids []int
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			failJSON(w, "备份编号看不懂："+s, 1)
			return
		}
		ids = append(ids, n)
	}
	if len(ids) == 0 {
		failJSON(w, "先勾几份再点导出", 1)
		return
	}
	if len(ids) > backupExportMax {
		failJSON(w, fmt.Sprintf("一次最多导出 %d 份，勾的有点多", backupExportMax), 1)
		return
	}

	// 这条路由自己管锁：打包几份几百兆要跑一阵，不能占着全局读写锁。
	// 翻台账那一瞬拿读锁，拿完就松，出去再慢慢打。
	storeMu.RLock()
	files, missing, badID := pickBackupFiles(ids)
	user := ""
	if s := sessionOf(r); s != nil {
		user = s.Username
	}
	storeMu.RUnlock()

	if badID != 0 {
		failJSON(w, fmt.Sprintf("没有编号 %d 这条备份，刷新一下页面", badID), 1)
		return
	}
	// 一个能打的都没有就当场报错，别先发个空 zip，用户点开才发现是空的
	if len(files) == 0 {
		failJSON(w, "勾的这几份文件都不在本机了（可能被清理过），去列表里看看哪份还在", 1)
		return
	}

	name := "备份导出-" + nowCompact() + ".zip"
	if len(files) == 1 {
		name = "备份导出-" + nowCompact() + "-" + files[0].name + ".zip"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	zw := zip.NewWriter(w)
	for _, f := range files {
		// 加密的包在导出时解开：给他的 zip 里躺着的应该是能直接解开的包，
		// 不然换个工具就抓瞎（面板以外没有这把钥匙）。
		src, err := openBackupPlain(f.path)
		if err != nil {
			// 打不开就别在包里留个 0 字节空壳，让"缺失"那张纸说话
			missing = append(missing, f.name)
			continue
		}
		zf, err := zw.Create(f.name)
		if err == nil {
			_, _ = io.Copy(zf, src)
		}
		src.Close()
	}
	if len(missing) > 0 {
		if zf, err := zw.Create("缺失的备份.txt"); err == nil {
			_, _ = zf.Write([]byte("下面这些文件在本机已经找不到了，没打进包里：\n" + strings.Join(missing, "\n") + "\n"))
		}
	}
	_ = zw.Close()

	storeMu.Lock()
	db.logOp(user, "导出备份", fmt.Sprintf("%d 份打包成 zip", len(files)))
	storeMu.Unlock()
}

// nowCompact 给文件名用的紧凑时间：20261221-091530。
func nowCompact() string {
	s := now() // 2006-01-02 15:04:05
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, " ", "-")
	return s
}
