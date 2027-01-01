// 恢复前自动留一份快照。
//
// 为什么要这个：点「恢复」是往回倒，倒错了就没有第二次机会。
// 恢复本身会先把网站文件整体挪进回收站、把台账挪进回收站，但那些是"文件级"的退路，
// 面板页面上一时半会儿理不清"回到几分钟前那套站点和账号"。
// 所以恢复动手之前，先把**台账 + 面板自己管的站点配置**打成一个包留下来：
// 倒错了，拿这份包再恢复一次就回到恢复前，站点的域名、证书、端口、到期日全都还在。
//
// 为什么不带上整站文件：
// 1) 恢复前网站文件已经整棵挪进回收站，本身就能退；
// 2) 每次恢复都复制一遍几百兆的站点，盘就是那时候最紧的时候，反而把恢复卡死。
// 真要连文件一起留，用户自己点「新建备份」就行，那是显式动作。
package panel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	preRestoreKind = "pre-restore"
	// 只留最近几份：这东西是"倒错了救命"用的，不是长期归档，
	// 留太多会把盘占满，反而害了下一次恢复。
	preRestoreKeep = 3
)

func preRestorePrefix() string { return "pre-restore-" }

// makePreRestoreSnapshot 留一份恢复前快照，登记进备份列表（跟普通备份一样能下载、能恢复）。
// 出错就返回错误，调用方必须拦下恢复——留不了退路就不该往前冲。
func makePreRestoreSnapshot(user string) (*BackupItem, error) {
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		return nil, fmt.Errorf("备份目录建不起来：%s", err.Error())
	}
	if _, err := os.Lstat(DBPath); err != nil {
		return nil, fmt.Errorf("面板台账读不到（%s）", err.Error())
	}
	base := preRestorePrefix() + time.Now().Format("20060102-150405")
	fname := base + ".tar.gz"
	fpath := filepath.Join(backupsDir(), fname)
	// 同一秒里连着恢复两次（或者页面重发）会撞名：撞了就把名字往后编，
	// 绝不能共用同一个文件——清理旧快照时会把还在用的那份一起删掉。
	for i := 2; ; i++ {
		if _, err := os.Lstat(fpath); os.IsNotExist(err) {
			break
		}
		fname = base + "-" + itoa(i) + ".tar.gz"
		fpath = filepath.Join(backupsDir(), fname)
	}

	entries := []archiveEntry{{src: DBPath, name: "store/store.json"}}
	// 面板自己写的站点配置跟着走：倒回去之后 nginx 里的域名、端口、证书路径要一致
	if st, err := os.Stat(filepath.Join(DataDir, "nginx")); err == nil && st.IsDir() {
		entries = append(entries, archiveEntry{src: filepath.Join(DataDir, "nginx"), name: "nginx"})
	}
	if err := createTarGzOpt(fpath, entries, backupEncryptEnabled()); err != nil {
		_ = os.Remove(fpath)
		_ = os.Remove(fpath + ".part")
		return nil, fmt.Errorf("快照没打成：%s", err.Error())
	}
	st, err := os.Stat(fpath)
	if err != nil {
		_ = os.Remove(fpath)
		return nil, fmt.Errorf("快照打完了却看不见文件：%s", err.Error())
	}
	item := BackupItem{
		ID:        db.next("backups"),
		Filename:  fname,
		Kind:      preRestoreKind,
		Scope:     "恢复前自动留的快照：台账 + 面板站点配置（网站文件在回收站里）",
		Note:      "恢复前自动留的，倒错了拿它再恢复一次就回到恢复前",
		Size:      st.Size(),
		CreatedAt: now(),
	}
	// 快照是"倒错了"唯一的退路。它自己就是坏的，就不该让恢复继续往前冲——
	// 早点拦住，用户还能查清原因；等真倒错了才发现退路是空的，就没救了。
	vs, vmsg := verifyPreRestoreSnapshot(fpath)
	if vs != backupVerifyOK {
		_ = os.Remove(fpath)
		return nil, fmt.Errorf("恢复前快照没验过，这次恢复先不做：%s", vmsg)
	}
	item.VerifyState, item.VerifyMsg, item.VerifiedAt = vs, vmsg, now()
	db.Backups = append(db.Backups, item)
	db.save()
	db.logOp(user, "恢复前留快照", fname+" "+humanSize(item.Size))
	prunePreRestoreSnapshots(preRestoreKeep)
	return &item, nil
}

// prunePreRestoreSnapshots 只留最近 keep 份快照，更老的连文件带记录一起删。
// 普通备份一份都不动。
func prunePreRestoreSnapshots(keep int) {
	var idx []int
	for i := range db.Backups {
		if db.Backups[i].Kind == preRestoreKind {
			idx = append(idx, i)
		}
	}
	if len(idx) <= keep {
		return
	}
	// 按创建时间从旧到新排；时间一样就按编号，别让顺序随机
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0; j-- {
			a, b := db.Backups[idx[j-1]], db.Backups[idx[j]]
			older := b.CreatedAt < a.CreatedAt || (b.CreatedAt == a.CreatedAt && b.ID < a.ID)
			if !older {
				break
			}
			idx[j-1], idx[j] = idx[j], idx[j-1]
		}
	}
	drop := map[int]bool{}
	for _, k := range idx[:len(idx)-keep] {
		drop[db.Backups[k].ID] = true
		if p, ok := backupArchivePath(db.Backups[k].Filename); ok {
			_ = os.Remove(p)
		}
	}
	if len(drop) == 0 {
		return
	}
	kept := db.Backups[:0]
	for _, b := range db.Backups {
		if drop[b.ID] {
			continue
		}
		kept = append(kept, b)
	}
	db.Backups = kept
	db.save()
}

// adoptOrphanBackupFiles 恢复完把盘上留着的包按文件补回台账，返回补了几条。
//
// 为什么不止管快照：一次恢复是把包里那份台账整份换掉，恢复之前之后的那些备份
// 记录全跟着没了，可它们的包还好端端躺在盘上。以前只补 pre-restore- 前缀，
// 于是手动备份的 backup-*.tar.gz、导出的 .sql 全变成"占着盘、列表里看不见"的孤儿：
// 用户想删也没处删，想恢复也找不着，只看见空间一天天少。
//
// 所以扫一遍备份目录，凡是没记录的、而且看得出是面板自己产的东西就补回来：
//   - pre-restore-*.tar.gz 还是老规矩，按最近 3 份只留这些；
//   - 别的 .tar.gz 按整站包认（恢复时本来就照包里的清单说话）；
//   - .sql 按手动导出认——这类不给"恢复"按钮，免得点了只得到一句"解不开这个包"。
//
// 认不出来的文件一律不碰：备份目录虽然归面板管，也不该凭猜收编东西。
func adoptPreRestoreFiles() int {
	ents, err := os.ReadDir(backupsDir())
	if err != nil {
		return 0
	}
	have := map[string]bool{}
	for _, b := range db.Backups {
		have[b.Filename] = true
	}
	added := 0
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if have[name] || strings.HasSuffix(name, ".part") {
			continue
		}
		kind, scope, note := "full", "恢复之后按盘上文件补回来的包：面板台账里已经没有它的记录了", "面板查不到它的来历，恢复时以包里的清单为准"
		switch {
		case strings.HasPrefix(name, preRestorePrefix()) && strings.HasSuffix(name, ".tar.gz"):
			kind = preRestoreKind
			scope = "恢复前自动留的快照：台账 + 面板站点配置（网站文件在回收站里）"
			note = "恢复前自动留的，倒错了拿它再恢复一次就回到恢复前"
		case strings.HasSuffix(name, ".tar.gz"):
			// 手动备份、从异地拉回来的、单文件备份都长得这样，只能按整站包认
		case strings.HasSuffix(name, ".sql"):
			kind = "dbexport"
			scope = "手动导出的 SQL（恢复之后按盘上文件补回来的）"
			note = "SQL 文件不是整站包，恢复请用 phpMyAdmin 或命令行 source"
		default:
			continue
		}
		st, ierr := e.Info()
		if ierr != nil {
			continue
		}
		db.Backups = append(db.Backups, BackupItem{
			ID:        db.next("backups"),
			Filename:  name,
			Kind:      kind,
			Scope:     scope,
			Note:      note,
			Size:      st.Size(),
			CreatedAt: st.ModTime().Format("2006-01-02 15:04:05"),
		})
		have[name] = true
		added++
	}
	if added > 0 {
		db.save()
		prunePreRestoreSnapshots(preRestoreKeep)
	}
	return added
}
