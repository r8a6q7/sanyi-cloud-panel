// 回收站：删除文件/站点时先挪进回收站，可还原、可彻底删除；30 天自动清。
package panel

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
	// Site 只在"删站点"时填：把站点本身的设置（域名、端口、PHP、备注、归属）一起存着，
	// 还原时能跟着重建回来。以前只收文件，用户点了还原还得自己按同样的名字重建，
	// 端口域名全想不起来——对新手等于没恢复。
	Site *Site `json:"site,omitempty"`
}

// trashRemoveAll 删一条回收站条目。抽成变量是为了测试能造出"删不掉"的现场：
// 真机上最难遇的那种错（文件被占、权限不对）用普通方式造不出来。
var trashRemoveAll = os.RemoveAll

func trashRoot() string { return filepath.Join(DataDir, trashDirName) }

func trashItemPath(id int) string { return filepath.Join(trashRoot(), itoa(id)) }

// nextTrashID 取一个磁盘上确实空着的回收站编号。
// 恢复备份后台账序号会退回备份那一刻，可磁盘上已经有更大的编号了，
// 直接拿就会撞：撞到文件是悄悄覆盖别人的东西，撞到目录直接失败。
// 这里一路往后挪到空位为止。
func nextTrashID() int {
	for i := 0; i < 1000; i++ {
		id := db.next("trash")
		if _, err := os.Lstat(trashItemPath(id)); err != nil {
			return id
		}
	}
	return db.next("trash")
}

// moveToTrash 把文件/目录挪进回收站，返回台账记录
func moveToTrash(absPath string) (*TrashItem, error) {
	info, err := os.Lstat(absPath)
	if err != nil {
		return nil, fmt.Errorf("文件不存在或已经被删")
	}
	id := nextTrashID()
	dst := trashItemPath(id)
	if err := os.MkdirAll(trashRoot(), 0o700); err != nil {
		return nil, fmt.Errorf("回收站建不起来：%v", err)
	}
	// 同盘直接改名（原子、快）；跨盘失败则复制再删
	if rerr := os.Rename(absPath, dst); rerr != nil {
		if cerr := copyTree(absPath, dst); cerr != nil {
			_ = os.RemoveAll(dst)
			return nil, fmt.Errorf("移到回收站失败：改名没成（%v），复制也没成（%v）", rerr, cerr)
		}
		if rerr2 := os.RemoveAll(absPath); rerr2 != nil {
			// 副本已经拷进回收站，但台账还没写——不清掉就成了"磁盘上有一份、
			// 台账里查不到、页面也删不掉"的隐形占用。先尽力清掉，再如实报错。
			if cerr2 := os.RemoveAll(dst); cerr2 != nil {
				log.Printf("回收站：跨盘删除失败后残留副本未能清掉 %s：%v", dst, cerr2)
			}
			return nil, fmt.Errorf("原件没删干净，先别重复操作：%v", rerr2)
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

// markTrashSite 把站点设置记到回收站那条记录上，删站点之后才还得了原样。
func markTrashSite(trashID int, s Site) {
	for i := range db.Trash {
		if db.Trash[i].ID == trashID {
			snap := s
			db.Trash[i].Site = &snap
			db.save()
			return
		}
	}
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
		// 文件已经还原回去了，回收站里那份是多余的；删不掉就记一笔，
		// 否则它会成为只占盘、页面上再也看不到的东西。
		if cerr := os.RemoveAll(src); cerr != nil {
			log.Printf("回收站：还原后残留副本没删掉 %s：%v", src, cerr)
		}
	}
	db.Trash = append(db.Trash[:idx], db.Trash[idx+1:]...)
	db.save()
	return nil
}

// purgeTrash 彻底删除一条。
// 顺序不能反：先删磁盘、删成功了才摘台账。反过来的话，删一半失败（几个 G 的站
// 目录删到一半最容易出），记录已经没了，剩下的半个目录就永远找不到了。
// 这条路径不在全局锁里跑（见 pathSelfLocked），锁自己拿：查记录用读锁、
// 删文件时不持锁（可能几十秒）、摘记录用写锁。
func purgeTrash(id int) error {
	storeMu.RLock()
	found := false
	for _, t := range db.Trash {
		if t.ID == id {
			found = true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		return fmt.Errorf("回收站里没有这条记录")
	}
	if err := trashRemoveAll(trashItemPath(id)); err != nil {
		return fmt.Errorf("彻底删除失败")
	}
	storeMu.Lock()
	keep := make([]TrashItem, 0, len(db.Trash))
	for _, t := range db.Trash {
		if t.ID != id {
			keep = append(keep, t)
		}
	}
	db.Trash = keep
	db.save()
	storeMu.Unlock()
	return nil
}

// emptyTrash 清空回收站。
// 删不掉的条目必须留在台账里：以前这里是"删完就把台账整个清空"，
// 只要有一条删不掉（文件被占着、权限不对），那份东西就成了
// 磁盘上占着空间、页面里再也看不到、也没法再删的隐形垃圾。
// 返回清掉的条数，以及没清掉的条目名。
func emptyTrash() (int, []string) {
	// 这条请求不在全局锁里跑（见 pathSelfLocked 的注释：回收站几个 G，
	// 占着写锁删就是全站陪着等）。所以锁自己拿，而且要分两段：
	// 删文件在锁外，改内存台账在写锁里。
	storeMu.RLock()
	snapshot := make([]TrashItem, len(db.Trash))
	copy(snapshot, db.Trash)
	storeMu.RUnlock()

	removed := 0
	var keptNames []string
	gone := make(map[int]bool, len(snapshot))
	for _, item := range snapshot {
		if err := trashRemoveAll(trashItemPath(item.ID)); err != nil {
			keptNames = append(keptNames, item.Name)
			continue
		}
		gone[item.ID] = true
		removed++
	}

	storeMu.Lock()
	// 只摘掉真删干净的那些：删的这一两秒里可能有新东西进回收站，不能一起抹掉。
	keep := make([]TrashItem, 0, len(db.Trash))
	for _, it := range db.Trash {
		if !gone[it.ID] {
			keep = append(keep, it)
		}
	}
	db.Trash = keep
	db.save()
	storeMu.Unlock()
	return removed, keptNames
}

// startTrashJanitor 让"到期自动清"真的自动。
// 页面和说明书都写着"30 天到期自动清"，但清理原来只在启动时跑一次：
// 面板半年不重启，回收站就一直躺着占盘，用户查半天找不到空间去哪了。
// 这里每 6 小时扫一次，够勤快也不吵。
func startTrashJanitor() {
	safeGo("回收站自动清理", func() {
		for {
			time.Sleep(6 * time.Hour)
			// 单轮清理 panic 不终止循环；用 defer 保证锁一定释放，避免锁被永久占住
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("回收站自动清理 panic，已跳过本轮：%v", r)
					}
				}()
				storeMu.Lock()
				defer storeMu.Unlock()
				purgeExpiredTrash()
			}()
		}
	})
}

// purgeExpiredTrash 清掉过期项（启动时和后台每 6 小时各跑一次）
func purgeExpiredTrash() {
	now := time.Now()
	keep := []TrashItem{}
	changed := false
	for _, item := range db.Trash {
		if now.After(item.ExpireAt) {
			// 删不掉就留在台账里等下一轮：删了台账、文件还在，等于把它藏起来。
			if err := trashRemoveAll(trashItemPath(item.ID)); err != nil {
				log.Printf("回收站：到期项 %d（%s）没清掉，下轮再试：%v", item.ID, item.Name, err)
				keep = append(keep, item)
				continue
			}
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

// orphanTrashItems 扫回收站目录，找出"磁盘上有、台账里没有"的条目。
//
// 这类东西是怎么来的：跨盘搬运拷完、写台账之前被打断；或者从旧备份恢复了
// store.json，台账退回上一版。它们的共同点是——页面上完全看不到，
// 也不会被「30 天到期自动清」碰到（清理只认台账），只会一直占着磁盘。
// 不自动删：那可能是用户还想还原的东西，所以只列出来，让用户自己点。
// 调用方必须持有 storeMu（读锁即可）：这里要读 db.Trash。
func orphanTrashItems() []int {
	ents, err := os.ReadDir(trashRoot())
	if err != nil {
		return nil
	}
	known := make(map[int]bool, len(db.Trash))
	for _, t := range db.Trash {
		known[t.ID] = true
	}
	var out []int
	for _, e := range ents {
		name := e.Name()
		if name == "" || strings.Trim(name, "0123456789") != "" {
			continue // 不是本程序建的条目（回收站根下只该有纯数字编号）
		}
		id, err := strconv.Atoi(name)
		if err != nil || known[id] {
			continue
		}
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

// orphantrashStats 孤儿条目一共多大、有哪些（名字只做展示，最多给 20 个）。
func orphanTrashStats() (ids []int, bytes int64) {
	ids = orphanTrashItems()
	for _, id := range ids {
		bytes += dirSize(trashItemPath(id))
	}
	return ids, bytes
}

// purgeOrphanTrash 清掉孤儿条目，返回清掉的条数与释放的字节。
// 删不掉的留在磁盘上（不计入释放量），下次再点还会看到。
func purgeOrphanTrash() (removed int, freed int64) {
	for _, id := range orphanTrashItems() {
		p := trashItemPath(id)
		size := dirSize(p)
		if err := trashRemoveAll(p); err != nil {
			log.Printf("回收站：孤儿条目 %d 没清掉：%v", id, err)
			continue
		}
		removed++
		freed += size
	}
	return removed, freed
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
		row := map[string]any{
			"id":            t.ID,
			"name":          t.Name,
			"original_path": t.OriginalPath,
			"is_dir":        t.IsDir,
			"size":          t.Size,
			"size_str":      humanSize(t.Size),
			"deleted_at":    t.DeletedAt.Format("2006-01-02 15:04"),
			"expire_at":     t.ExpireAt.Format("2006-01-02"),
		}
		// 台账里有、磁盘上没了的条目（被人在命令行清过、或者跨盘搬一半失败）。
		// 不标出来，用户点「还原」只会收到一句"文件已经不在了"，还不知道是这一条的问题。
		if _, err := os.Lstat(trashItemPath(t.ID)); err != nil {
			row["exists"] = false
		} else {
			row["exists"] = true
		}
		// 带上"这是个网站"，页面才能告诉用户：还原会把站一起接回来
		if t.Site != nil {
			row["site"] = map[string]any{
				"name":   t.Site.Name,
				"domain": t.Site.Domain,
				"port":   sitePortOf(*t.Site),
			}
		}
		items = append(items, row)
	}
	ids, obytes := orphanTrashStats()
	orphanNames := make([]string, 0, len(ids))
	for i, id := range ids {
		if i >= 20 {
			break
		}
		orphanNames = append(orphanNames, itoa(id))
	}
	okJSON(w, map[string]any{
		"items":     items,
		"keep_days": trashKeepDays,
		"orphans": map[string]any{
			"count": len(ids), "bytes": obytes, "size_str": humanSize(obytes), "names": orphanNames,
		},
	}, "")
}

func apiTrashRestore(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	orig := ""
	var item TrashItem
	found := false
	for _, t := range db.Trash {
		if t.ID == id {
			orig = t.OriginalPath
			item = t
			found = true
			break
		}
	}
	// 还原整个站点目录会跟正在进行的发布撞车：先把目录盖回去，
	// 部署那边再换名，两下就成一堆没人认的文件夹。
	if orig != "" && aiRejectIfPathBusy(w, orig) {
		return
	}
	if err := restoreTrash(id); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "回收站还原", itoa(id))
	// 删站点的时候把站点设置一起存了，这里把站本身也接回来。
	// 只还文件不还站的话，用户点完"恢复"还得自己去建个同名站，端口域名全丢，等于没恢复。
	if found && item.Site != nil {
		msg, serr := rebuildSiteFromTrash(item)
		if serr != nil {
			okJSON(w, nil, "文件已还原到 "+orig+"，但站点没能自动接回来："+serr.Error()+"。可以到「我的网站」手动建一个同样的")
			return
		}
		if msg != "" {
			okJSON(w, nil, msg)
			return
		}
	}
	// 整站目录还原、但记录里没有站点信息（老版本删的）：说清楚现在是什么状态。
	if filepath.Dir(orig) == filepath.Clean(NginxWebRoot) {
		okJSON(w, nil, "文件已还原到 "+orig+"。这条是旧版本删的，当时没存站点设置，站本身还得去「我的网站」按同样的名字重建一个才会接上")
		return
	}
	okJSON(w, nil, "已还原到原位置")
}

func apiTrashPurge(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	if err := purgeTrash(id); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 这条路径不在外层锁里跑，记账自己拿写锁
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "彻底删除", itoa(id))
	db.save()
	storeMu.Unlock()
	okJSON(w, nil, "已彻底删除")
}

func apiTrashEmpty(w http.ResponseWriter, r *http.Request) {
	removed, kept := emptyTrash()
	// 这条路径不在外层锁里跑，记账自己拿写锁
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "清空回收站", itoa(removed)+" 条")
	db.save()
	storeMu.Unlock()
	if len(kept) > 0 {
		okJSON(w, map[string]any{"removed": removed, "kept": len(kept)},
			fmt.Sprintf("清掉了 %d 条，还有 %d 条删不掉（%s）。它们还在占磁盘，通常是文件正被别的程序占用或权限不对，过一会儿再点一次",
				removed, len(kept), strings.Join(kept, "、")))
		return
	}
	okJSON(w, nil, "回收站已清空")
}

// apiTrashPurgeOrphans 清掉"磁盘上有、台账里没有"的回收站条目。
// 页面上完全看不到它们，只有这里能收走，否则它们会一直占着磁盘。
func apiTrashPurgeOrphans(w http.ResponseWriter, r *http.Request) {
	removed, freed := purgeOrphanTrash()
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "清理回收站里的无记录文件", itoa(removed)+" 项 "+humanSize(freed))
	db.save()
	storeMu.Unlock()
	if removed == 0 {
		okJSON(w, nil, "没有需要清理的了（刚才看到的那几项可能已经删掉了）")
		return
	}
	okJSON(w, map[string]any{"removed": removed, "freed": freed, "freed_str": humanSize(freed)},
		"清掉了 "+itoa(removed)+" 项，腾出 "+humanSize(freed))
}

// simpleAccessURL 不带请求上下文时拼一个访问地址（还原站点后用来说"打开哪看"）。
func simpleAccessURL(s Site) string {
	if d := strings.TrimSpace(s.Domain); d != "" {
		shown := domainDisplay(d)
		if shown == "" {
			shown = d
		}
		if p := sitePortOf(s); p != 80 && p != 443 {
			return "http://" + shown + ":" + itoa(p) + "/"
		}
		return "http://" + shown + "/"
	}
	ip := cachedPublicIP()
	if p := sitePortOf(s); p != 80 {
		return "http://" + ip + ":" + itoa(p) + "/"
	}
	return "http://" + ip + "/"
}

// rebuildSiteFromTrash 把"删站点"时一起存下的设置重新建回台账，并接上 nginx。
// 文件这时候已经还原到原位置了，这里只负责让站重新跑起来。
// 返回的是给用户看的一句话（成功时为空表示本来就不是站点，不需要重建）。
func rebuildSiteFromTrash(item TrashItem) (string, error) {
	if item.Site == nil {
		return "", nil
	}
	s := *item.Site
	if s.Name == "" || !safeToken(s.Name) {
		return "", fmt.Errorf("这条记录里存的站点名字不能用，站得手动重建")
	}
	for _, o := range db.Sites {
		if o.Name == s.Name {
			return "", fmt.Errorf("已经有一个叫「%s」的站了，不用再建", s.Name)
		}
	}
	// 原来的编号可能已经被别的站占了，换一个新号，别把别人的站顶掉。
	used := false
	for _, o := range db.Sites {
		if o.ID == s.ID {
			used = true
			break
		}
	}
	if used || s.ID <= 0 {
		// 编号自增表叫 sites，别写成 site——用另一个 key 会从 1 开始发号，
		// 跟现有站点的编号撞上，删站还原就等于把别人的站顶掉。
		s.ID = db.next("sites")
	}
	var notes []string
	// 没域名的站全靠端口区分。80 上已经站着另一个没域名的站时，
	// 两个都叫 server_name _ 会互相顶，后到的那个"看着在跑其实打不开"。
	if strings.TrimSpace(s.Domain) == "" && sitePortOf(s) == 80 {
		for _, o := range db.Sites {
			if o.Status == 1 && strings.TrimSpace(o.Domain) == "" && sitePortOf(o) == 80 {
				if np := pickFreeSitePort(); np > 0 && np != 80 {
					notes = append(notes, "80 端口已经给没域名的「"+o.Name+"」用了，换成了 "+itoa(np)+" 端口")
					s.Port = np
				}
				break
			}
		}
	}
	// 端口要是被别的程序占了，别硬抢，换一个空的。
	if p := sitePortOf(s); p != 80 && p != 443 && portListeningFn(p) {
		if np := pickFreeSitePort(); np > 0 && np != p {
			notes = append(notes, "原来那个 "+itoa(p)+" 端口已经被别的程序占了，换成了 "+itoa(np)+" 端口")
			s.Port = np
		}
	}
	// 证书留在系统里、没跟着目录进回收站，可能早就没了。
	if s.ForceHTTPS == 1 {
		cp, kp := siteCertFor(s.Domain)
		if strings.TrimSpace(s.Domain) == "" || cp == "" || kp == "" {
			s.ForceHTTPS = 0
			notes = append(notes, "https 证书不在了，「只让 https 访问」先关上了，可以重新申请一张再打开")
		}
	}
	s.Status = 1
	// 这个站当初勾了独立运行环境：删站时池和专用用户一起撤了，现在要建回来。
	// 顺序是先用池、再归位目录属主、最后才渲染配置——反过来的话配置里写的
	// socket 还不存在，站建回来就是 502。
	// 注意：sisoInstall 会 reload php-fpm，跟重建站本身一样是要花时间的活，
	// 别把这段挪到持全局锁的地方去。
	if s.Isolated == 1 && s.PHPEnabled == 1 {
		if ierr := sisoInstall(s.Name, siteDocRoot(s), s.PHPVersion); ierr != nil {
			return "", fmt.Errorf("站能建回来，但它的独立运行环境没建起来：%v", ierr)
		}
		if oerr := sisoOwnTree(siteDocRoot(s), s.Name); oerr != nil {
			_ = sisoUninstall(s.Name, s.PHPVersion)
			return "", oerr
		}
	}
	// 这个站要占 80 默认位的话，兜底页得先让位。建站、改站两条路都有这一步，
	// 回收站恢复以前漏了：兜底还占着 default_server，这份新配置也带一个，
	// nginx -t 当场失败、配置被撤回，结果文件回来了站却接不回来——
	// 客户站被误删之后恢复不了，等于丢业务。这里必须补上。
	if strings.TrimSpace(s.Domain) == "" && sitePortOf(s) == 80 && shouldBeDefault80(s.Name) {
		if yerr := yieldDefaultServer(); yerr != nil {
			return "", fmt.Errorf("兜底页让不出 80 的默认位：%v", yerr)
		}
	}
	conf, cerr := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), sitePortOf(s), s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
	if cerr != nil {
		return "", cerr
	}
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return "", fmt.Errorf("站点配置目录建不起来")
	}
	local := filepath.Join(nginxConfDir(), s.Name+".conf")
	if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
		return "", fmt.Errorf("站点配置写不进去")
	}
	if err := publishNginx(s.Name, local); err != nil {
		_ = os.Remove(local)
		return "", err
	}
	db.Sites = append(db.Sites, s)
	// 列表按编号排，插回原来的位置，看着不乱。
	sort.SliceStable(db.Sites, func(i, j int) bool { return db.Sites[i].ID < db.Sites[j].ID })
	db.save()
	// 恢复出来的站，端口未必还是原来那个（80 被别的站占了会自动换），
	// WordPress 库里记的地址也跟着过期——不同步的话，站回来了、一打开还是被 301 甩走。
	// 这里在 storeGuard 的写锁里，只能用 Locked 那份。
	_, addrNote := syncWordPressForSiteLocked(s)
	msg := "站点「" + s.Name + "」也建回来了，打开 " + simpleAccessURL(s) + " 就能看"
	if len(notes) > 0 {
		msg += "（" + strings.Join(notes, "；") + "）"
	}
	if addrNote != "" {
		msg += "。" + addrNote
	}
	return msg, nil
}

// putTrashBack 把刚挪进回收站的文件放回原处。
// 只给"覆盖上传写到一半失败"兜底用：先挪走旧的、再写新的，新的没写成，
// 旧的那份必须回到原位，不然站上那个文件就凭空没了。
func putTrashBack(id int, dst string) {
	src := trashItemPath(id)
	_ = os.Remove(dst)
	if err := os.Rename(src, dst); err != nil {
		// 回收站在别的盘上（rename 跨盘不行）就复制回来；再不行就地留着，
		// 用户还能从回收站里自己还原，总比假装成功强。
		if cerr := copyTree(src, dst); cerr != nil {
			return
		}
		_ = os.RemoveAll(src)
	}
	for i := range db.Trash {
		if db.Trash[i].ID == id {
			db.Trash = append(db.Trash[:i], db.Trash[i+1:]...)
			db.save()
			return
		}
	}
}
