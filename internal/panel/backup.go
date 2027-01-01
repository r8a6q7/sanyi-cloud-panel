// 文件备份与恢复：打包成 tar.gz，恢复先进临时区再归位。
package panel

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// findDatabaseByName 按库名找纳管记录，找不到返回 nil。
func findDatabaseByName(name string) *Database {
	for i := range db.Dbs {
		// 外部库的东西不往本机导：备份包里就算有同名 .sql，那也是人家那台机器上的数据
		if db.Dbs[i].External {
			continue
		}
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
	Kind      string `json:"kind"`  // full 全部 / selective 自选 / path 指定
	Scope     string `json:"scope"` // 人话描述：带了几个站几个库
	Note      string `json:"note"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"created_at"`
	// 落盘校验：备份做完就地顺着读一遍，确认这份包真能解开。
	// VerifyState：0 没验（老包）、1 能解开、2 打不开。
	// 不验的话，盘上躺着一个文件、列表显示"备份成功"，真出事那天才发现打不开——
	// 那时候已经没有第二份可以退了。
	VerifyState int    `json:"verify_state"`
	VerifyMsg   string `json:"verify_msg,omitempty"`
	VerifiedAt  string `json:"verified_at,omitempty"`
}

func backupsDir() string { return filepath.Join(DataDir, "backups") }

// apiBackupCreate 建备份。
// 带 path 是单文件备份（老用法）；不带就走范围选择：全量，或按网站/库/任务挑。
// apiBackupCreate 只做毫秒级的校验和下单，真正的打包交给后台跑，
// 免得备份期间整站跟着一起转圈。
func apiBackupCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	rel := strVal(m, "path")
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		failCode(w, codeInternal, "备份目录建不起来，看磁盘是不是满了")
		return
	}
	// 单站点级令牌：只能备份它绑定的那个站，不能全量、不能按任意路径备份
	if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
		if rel != "" {
			failCode(w, codeForbidden, "这串令牌只能备份绑定的那个站，不能按路径备份")
			return
		}
		var siteName string
		for _, s := range db.Sites {
			if s.ID == tok.SiteID {
				siteName = s.Name
			}
		}
		if siteName == "" {
			failCode(w, codeSiteNotFound, "绑定的站点已经不在了，这串令牌没法用")
			return
		}
		m = map[string]any{"sites": []any{siteName}}
	}
	// 能马上查出来的错先查掉，别扔到后台再报
	if rel != "" {
		p, err := safePath(rel)
		if err != nil {
			failCode(w, codePathDenied, "无权访问这个路径")
			return
		}
		if _, err := os.Lstat(p); err != nil {
			failCode(w, codeNotFound, "文件不存在")
			return
		}
	} else {
		// 外层 storeGuard 已经给这条路径加了读锁，这里不能再拿（会自锁）
		plan, msg := parseBackupPlan(m)
		if plan == nil {
			failCode(w, codeBadParam, msg)
			return
		}
	}
	if atomic.LoadInt32(&heavyGate) == 1 {
		failCode(w, codeStateConflict, "现在有别的活正在跑（备份、恢复或导入），等它干完再来")
		return
	}
	if !backupJob.begin() {
		failCode(w, codeStateConflict, "上一个备份还在跑（"+backupJob.snapshot()["stage"].(string)+"），等它完事再来")
		return
	}
	user := sessionOf(r).Username
	go runBackupJob(m, rel, user)
	okJSON(w, map[string]any{"job": true}, "备份已经在后台跑了，页面会显示进度，不用一直等着")
}

func apiBackupList(w http.ResponseWriter, r *http.Request) {
	items := []map[string]any{}
	for _, b := range db.Backups {
		exists := true
		if p, ok := backupArchivePath(b.Filename); !ok {
			exists = false
		} else if _, err := os.Lstat(p); err != nil {
			exists = false
		}
		items = append(items, map[string]any{
			"id": b.ID, "filename": b.Filename, "kind": b.Kind, "scope": b.Scope, "note": b.Note,
			"size_str": humanSize(b.Size), "created_at": b.CreatedAt, "exists": exists,
			// 这份包到底能不能解开：0 没验（老包）、1 能解开、2 打不开
			"verify_state": b.VerifyState,
			"verify_text":  backupVerifyText(b.VerifyState),
			"verify_msg":   b.VerifyMsg,
			"verified_at":  b.VerifiedAt,
		})
	}
	// 备份列表本来就带 orphans，分页时只对 items 切片，orphans 原样保留
	pg := parsePagination(r)
	if !pg.Enabled {
		okJSON(w, map[string]any{"items": items, "orphans": orphanBackups()}, "")
		return
	}
	total := len(items)
	start := (pg.Page - 1) * pg.PageSize
	if start > total {
		start = total
	}
	end := start + pg.PageSize
	if end > total {
		end = total
	}
	okJSON(w, map[string]any{
		"items": items[start:end], "orphans": orphanBackups(),
		"total": total, "page": pg.Page, "page_size": pg.PageSize, "has_more": end < total,
	}, "")
}

// orphanBackups 找盘上有、台账里没有的备份包。
// 恢复全量包会把台账整份换回备份那一刻，之后新建的备份记录就跟着没了，
// 文件却还在：列表上看不见，清空也清不掉，白占地方。
func orphanBackups() []map[string]any {
	known := map[string]bool{}
	for _, b := range db.Backups {
		known[b.Filename] = true
	}
	out := []map[string]any{}
	ents, err := os.ReadDir(backupsDir())
	if err != nil {
		return out
	}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".tar.gz") || known[name] {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		out = append(out, map[string]any{
			"filename": name, "size": info.Size(), "size_str": humanSize(info.Size()),
		})
	}
	return out
}

// apiBackupCleanup 把没人认领的备份包删掉。
func apiBackupCleanup(w http.ResponseWriter, r *http.Request) {
	orph := orphanBackups()
	if len(orph) == 0 {
		okJSON(w, nil, "没有多余的备份包，盘上的和列表里的一条条都对得上")
		return
	}
	freed := int64(0)
	removed := 0
	var failed []string
	for _, o := range orph {
		name, _ := o["filename"].(string)
		size, _ := o["size"].(int64)
		p, ok := backupArchivePath(name)
		if !ok {
			failed = append(failed, name)
			continue
		}
		if err := os.Remove(p); err != nil {
			failed = append(failed, name)
			continue
		}
		freed += size
		removed++
	}
	db.logOp(sessionOf(r).Username, "清理多余备份包", itoa(removed))
	db.save()
	if len(failed) > 0 {
		failJSON(w, "清掉了 "+itoa(removed)+" 个，还有 "+itoa(len(failed))+" 个删不掉（"+strings.Join(failed, "、")+"），多半是权限问题", 1)
		return
	}
	okJSON(w, map[string]any{"removed": removed, "freed": freed, "freed_str": humanSize(freed)},
		"清掉 "+itoa(removed)+" 个没人认领的备份包，腾出 "+humanSize(freed))
}

func apiBackupRestore(w http.ResponseWriter, r *http.Request) {
	// 恢复会大动网站文件，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failCode(w, codeStateConflict, msg)
		return
	}
	defer releaseHeavy()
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
	archive, okName := backupArchivePath(found.Filename)
	if !okName {
		failJSON(w, "这条备份的记录里文件名不对劲（可能是旧包恢复带进来的），为防动到备份目录以外的东西，这次不恢复。清理掉这条记录再试", 1)
		return
	}
	if _, err := os.Lstat(archive); err != nil {
		failJSON(w, "备份文件已经不在了", 1)
		return
	}

	// 恢复是往回倒，倒错了没有第二次机会：动手之前先留一份"恢复前"快照。
	// 留不成就不许恢复——没有退路的恢复，出了事只能看着。
	snap, snapErr := makePreRestoreSnapshot(sessionOf(r).Username)
	if snapErr != nil {
		failJSON(w, "没能留下一份「恢复前快照」（"+snapErr.Error()+"）。为防恢复完没法回头，这次先不动，腾点空间再来", 1)
		return
	}
	snapName := snap.Filename

	// 先解到临时区，确认没坏再归位
	staging := filepath.Join(DataDir, "restore-staging")
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		failJSON(w, "临时目录建不起来", 1)
		return
	}
	if _, err := extractTarGz(archive, staging, false); err != nil {
		// 失败当场清掉，别让半截解压物留在盘上占着地方——
		// 磁盘本来就不够的时候，这份垃圾会让下一次恢复更难成功。
		_ = os.RemoveAll(staging)
		failJSON(w, err.Error(), 1)
		return
	}

	// 自选备份包里没有面板台账（只备份了网站和库，没法整份覆盖台账）。
	// 这种包点"恢复"，台账里还有同名站点就**就地盖回**（旧文件进回收站、配置按台账重生成），
	// 站已经不在了才照清单把它建出来、登记进台账。不是把文件往目录里一倒就说成功——
	// 那样文件在、面板不认，站还是打不开。
	// 全量包有台账，走下面的整份恢复。
	if _, err := os.Lstat(filepath.Join(staging, "store", "store.json")); err != nil {
		if man, merr := readManifest(staging); merr == nil {
			for _, it := range precheckRestore(man, staging) {
				if it.Level == "block" {
					_ = os.RemoveAll(staging)
					failJSON(w, it.Text, 1)
					return
				}
			}
			// 包外多出来的文件要不要一起挪走：只有这一个分支用得着，
			// 全量包换台账的时候清不清无所谓（台账都换回去了）。
			clearExtra := intFromAny(jsonBody(r)["clear_extra"], 0) == 1
			steps := runRestoreSteps(r, staging, man, clearExtra)
			_ = os.RemoveAll(staging)
			good, bad := 0, 0
			for _, st := range steps {
				if st.OK {
					good++
				} else {
					bad++
				}
			}
			db.logOp(sessionOf(r).Username, "恢复备份", fmt.Sprintf("%s 自选包：成功 %d 项，失败 %d 项", found.Filename, good, bad))
			msg := fmt.Sprintf("恢复完成：成功 %d 项", good)
			if bad > 0 {
				msg = fmt.Sprintf("恢复完成：成功 %d 项，失败 %d 项，看下面每一条的原因", good, bad)
			}
			okJSON(w, map[string]any{"steps": steps, "snapshot": snapName}, msg)
			return
		}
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
			// 解包出来的东西全是 root 的。不交还给 nginx/php 的用户，
			// 站点照样能打开（读得了），但后台传图、装插件、写缓存全会失败，
			// 而且报错是"无法创建目录"，看不出是权限的事。
			if cerr := chownSiteTree(c.Name(), to); cerr != nil {
				db.logOp(sessionOf(r).Username, "恢复后改属主失败", c.Name()+"："+cerr.Error())
			}
		}
	}

	// 恢复台账前，先把"正在点恢复的这个人"记下来。
	// 台账一换，账号密码就回到备份那一刻：备份之后改过密码的，恢复完就登不进去了；
	// 恢复别人给的包更糟——包里的 admin 是别人的密码，谁也不知道是什么。两种都会把人锁在门外。
	var keep *User
	if cu := currentUser(r); cu != nil {
		cp := *cu
		keep = &cp
	}

	// 恢复台账：先备份当前台账再替换
	storeRestored := false
	var trashedStore *TrashItem
	srcStore := filepath.Join(staging, "store", "store.json")
	if _, err := os.Lstat(srcStore); err == nil {
		it, terr := moveToTrash(DBPath)
		if terr != nil {
			failJSON(w, "当前台账没挪进回收站（"+terr.Error()+"），为防覆盖已停止", 1)
			return
		}
		trashedStore = it
		if rerr := os.Rename(srcStore, DBPath); rerr != nil {
			failJSON(w, "台账归位失败，旧台账在回收站里", 1)
			return
		}
		// 内存里的台账必须跟着换成盘上那一份。
		// 不换的话，下一条操作日志一写（logOp 里会取新 ID 并落盘），
		// 就把刚恢复的台账整份覆盖回恢复前的样子——文件回了、账没回，等于白恢复。
		if ndb := loadStore(); ndb != nil {
			db = ndb
		}
		storeRestored = true
		// 刚挪进回收站的那份旧台账，记录还捏在手里，得补回新台账里。
		// 不补的话，回收站里就躺着一个没人看得见、清不掉的孤儿文件。
		if trashedStore != nil {
			db.Trash = append(db.Trash, *trashedStore)
		}
		// 包里的序号是备份那一刻的，比磁盘上已有的编号小。
		// 不校正，恢复完新建东西就会拿到用过的编号：
		// 回收站里撞到同名目录直接失败，撞到同名文件就把里面的东西悄悄顶掉。
		db.resyncSeq()
		// 台账是包里带进来的：备份文件名、库名都可能带 "../"。
		// 这些字段之后会被拼进路径，换回台账的当场筛一遍，别等出事。
		if b1, b2, b3 := sanitizeRestoredLedger(); b1+b2+b3 > 0 {
			db.logOp(sessionOf(r).Username, "恢复后清理台账",
				fmt.Sprintf("丢掉 %d 条名字不对的备份记录，%d 个库名不对的库不纳管，%d 条备份计划停用", b1, b2, b3))
		}
		// 把当前操作人原样写回去：密码、令牌、管理员身份都不变。
		// 这样恢复完这个窗口还能接着用，不会刚恢复完就把自己关在外面。
		if keep != nil {
			reinstated := false
			for i := range db.Users {
				if db.Users[i].Username == keep.Username {
					db.Users[i].Password = keep.Password
					db.Users[i].SessToken = keep.SessToken
					db.Users[i].Role = RoleAdmin
					db.Users[i].Status = 1
					reinstated = true
					break
				}
			}
			if !reinstated {
				keep.Role = RoleAdmin
				keep.Status = 1
				db.Users = append(db.Users, *keep)
			}
		}
		// 台账被换成备份里那一份了：刚刚那句「给你留了一份」的快照记录、
		// 以及恢复前后做的其它备份，记录全跟着没了，可包还在盘上。
		// 少了记录就是"占着盘、列表里看不见"的孤儿——用户删不掉、也恢复不了。
		// 所以扫一遍备份目录补回来（只认得出是面板自己产的那几种）。
		if n := adoptPreRestoreFiles(); n > 0 {
			db.logOp(sessionOf(r).Username, "恢复后补回备份记录", fmt.Sprintf("补回 %d 份", n))
		}
		// 兜底：万一包里连一个管理员都没有，别的账号也登不进来了
		db.save()
		// 台账换回来了，站点的 nginx 配置不一定跟着回来。
		// 缺的当场补上，用户恢复完刷新页面就能打开站，不用等下次重启。
		if made, mfail := ensureSiteConfsHeld(); made > 0 || mfail > 0 {
			db.logOp(sessionOf(r).Username, "恢复后补配置",
				fmt.Sprintf("补上 %d 份，失败 %d 份", made, mfail))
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
	msg := "恢复完成，建议刷新页面确认。动手前已经自动留了一份「恢复前快照」，倒错了拿它再恢复一次就回到恢复前的样子"
	if storeRestored {
		// 不说清楚，用户会以为所有账号都恢复成备份里的样子，
		// 下次登录试旧密码试不上，还以为是面板坏了。
		msg = "恢复完成。你现在用的这个账号和密码原样保留，能接着用；其它账号和密码是备份那一刻的状态"
	}
	okJSON(w, map[string]any{"snapshot": snapName}, msg)
}

func apiBackupDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			fp, okName := backupArchivePath(db.Backups[i].Filename)
			if !okName {
				failJSON(w, "这条备份的记录里文件名不对劲（可能是旧包恢复带进来的），为防动到备份目录以外的东西，先不删。清理掉这条记录即可", 1)
				return
			}
			// 文件删不掉就别把记录抹了，不然列表上没了、盘上还占着，
			// 用户永远不知道那几 G 跑哪儿去了。
			if err := os.Remove(fp); err != nil && !os.IsNotExist(err) {
				failJSON(w, "备份文件没删掉（"+err.Error()+"），记录先留着，再点一次试试", 1)
				return
			}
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
			p, okName := backupArchivePath(b.Filename)
			if !okName {
				failJSON(w, "这条备份的记录里文件名不对劲（可能是旧包恢复带进来的），先不下载", 1)
				return
			}
			if _, err := os.Lstat(p); err != nil {
				failJSON(w, "备份文件已经不在了", 1)
				return
			}
			fname := filepath.Base(p)
			w.Header().Set("Content-Disposition",
				"attachment; filename=\""+fname+"\"")
			// 加密的包在下载时解开：用户拿到的永远是能直接用 tar 解开的 tar.gz，
			// 不然"下载回来发现是密文、自己解不开"就成了新坑。
			if backupFileEncrypted(p) {
				rc, oerr := openBackupPlain(p)
				if oerr != nil {
					w.Header().Del("Content-Disposition")
					failJSON(w, oerr.Error(), 1)
					return
				}
				defer rc.Close()
				w.Header().Set("Content-Type", "application/gzip")
				w.Header().Set("Cache-Control", "no-store")
				_, _ = io.Copy(w, rc)
				return
			}
			http.ServeFile(w, r, p)
			return
		}
	}
	failJSON(w, "没有这条备份", 1)
}
