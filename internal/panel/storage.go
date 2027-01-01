package panel

// 存储占用总览 + 总量上限。
//
// 为什么要有：面板自己往盘上存东西的地方不止一处——整站备份包、数据库定时导出、
// 删库回收站、删文件回收站。每一处都有自己的清理规则，但从来没人把它们放在一起
// 给人看总数。用户的感觉就是"备份越攒越多，盘莫名其妙满了"。
//
// 这里做三件事：
//  1. 把四处加起来的占用、盘还剩多少，一次算清楚给页面
//  2. 给整站备份和数据库导出各加一个"总共最多占多少 MB"，超了从最老的删
//  3. 提供手动"按上限清一次"，不用等下一次备份才生效
//
// 两条铁律：
//   - 永远至少留最新一份。上限再小也不删到一份不剩——那时候限已经害人了。
//   - 只删台账里认得、文件名严格对得上的自家文件。用户手工塞进来的东西一概不碰。

import (
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// 两个上限存在设置表里，值是 MB。空 = 没设过，用默认；填 0 = 明确不限。
	setCapSiteMB = "storage_cap_site_mb"
	setCapDBMB   = "storage_cap_db_mb"

	// 默认值的来历：2 GB 整站备份 = 一块 40G 盘留 5%，够攒十来份小站；
	// 512 MB 数据库导出 = 小库一天一份也能留几个月。都只在上限被撑破时才动手。
	capSiteDefaultMB = 2048
	capDBDefaultMB   = 512

	// 上限填大于 1 TB 的一律按 1 TB 算，纯粹防手滑多打几个零。
	capMaxMB = 1024 * 1024
)

// storageArea 一类存放的去处。
type storageArea struct {
	Key     string `json:"key"`   // site / db / dbsite / trash
	Name    string `json:"name"`  // 人话
	Path    string `json:"path"`  // 绝对路径，管理员看
	Files   int    `json:"files"` // 普通文件个数
	Bytes   int64  `json:"bytes"`
	SizeStr string `json:"size_str"`
	CapMB   int    `json:"cap_mb"`  // 0 = 不限（回收站这类本来就不设上限）
	CapStr  string `json:"cap_str"` // 给页面直接显示
	Over    bool   `json:"over"`    // 已经超了上限
	Auto    string `json:"auto"`    // 它自己怎么清
	Note    string `json:"note"`
}

// dirUsage 数一个目录下有多少普通文件、一共多少字节。
// 不跟软链接（WalkDir 默认就不跟），免得指向 / 的时候把整台机器数一遍。
// 读不了的子目录直接跳过：统计少算一点，也好过整个接口报错。
func dirUsage(root string) (files int, bytes int64) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		files++
		bytes += info.Size()
		return nil
	})
	return files, bytes
}

// diskUsageOf 一个目录所在分区总共多大、用了多少、还剩多少（字节）。
// 查不出来就返回 0，页面据此少显示一块，不编数字。
func diskUsageOf(dir string) (total, used, free int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, 0
	}
	total = int64(st.Blocks) * int64(st.Bsize)
	free = int64(st.Bavail) * int64(st.Bsize)
	if total > free {
		used = total - free
	}
	return total, used, free
}

// capLimitMB 读一个上限设置。没设过用默认；填 0 是不限；乱填回落默认。
func capLimitMB(key string, def int) int {
	raw := strings.TrimSpace(settingGet(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return def
	}
	if n > capMaxMB {
		n = capMaxMB
	}
	return n
}

func capLimitBytes(key string, def int) int64 {
	mb := capLimitMB(key, def)
	if mb == 0 {
		return 0
	}
	return int64(mb) * 1024 * 1024
}

func capStrOf(mb int) string {
	if mb == 0 {
		return "不限"
	}
	return itoa(mb) + " MB"
}

// ---------- 一次算齐（带 10 秒缓存） ----------

type storageSnapshot struct {
	at    time.Time
	areas []storageArea
	total int64 // 四类合计
}

var (
	storageCacheMu sync.Mutex
	storageCache   *storageSnapshot
)

const storageCacheTTL = 10 * time.Second

// invalidateStorageCache 清缓存：刚清完、刚改完上限要立刻看到新数字。
func invalidateStorageCache() {
	storageCacheMu.Lock()
	storageCache = nil
	storageCacheMu.Unlock()
}

// storageSnapshotNow 缓存无效或过期就重扫。
// 为什么要缓存：扫描要遍历四个目录，回收站里几千个小文件时能到上百毫秒；
// 这个接口挂在页面上会被反复刷，不缓存等于每次刷页面都拿读锁去磨盘。
func storageSnapshotNow() *storageSnapshot {
	storageCacheMu.Lock()
	defer storageCacheMu.Unlock()
	if storageCache != nil && time.Since(storageCache.at) < storageCacheTTL {
		return storageCache
	}

	siteCapMB := capLimitMB(setCapSiteMB, capSiteDefaultMB)
	dbCapMB := capLimitMB(setCapDBMB, capDBDefaultMB)

	mk := func(key, name, path string, capMB int, auto, note string) storageArea {
		n, b := dirUsage(path)
		a := storageArea{
			Key: key, Name: name, Path: path,
			Files: n, Bytes: b, SizeStr: humanSize(b),
			CapMB: capMB, CapStr: capStrOf(capMB),
			Auto: auto, Note: note,
		}
		if capMB > 0 && b > int64(capMB)*1024*1024 {
			a.Over = true
		}
		return a
	}

	areas := []storageArea{
		mk("site", "整站备份包", backupsDir(), siteCapMB,
			"超上限自动删最老的，至少留最新一份", "网站文件 + 数据库的打包，换机器时靠它"),
		mk("db", "数据库定时导出", dbBackupBaseDir(), dbCapMB,
			"超上限自动删最老的，每个库至少留一份", "只有库里的数据，文件小，日常最常用"),
		// 这两处本来就有自己的寿命管理，不设总量上限，只让人看见它们占多少
		mk("dbsite", "删掉的库（回收站）", dbTrashRoot(), 0,
			"30 天自动过期，也能手动彻底删", "删库时自动留的备份，过期就清"),
		mk("trash", "删掉的文件（回收站）", trashRoot(), 0,
			"按时间自动清，也能进回收站手动清", "删文件、删站时的退路"),
		// 日志也算占用，而且是最容易悄悄长胖的那种：一个爬虫、一个死循环的插件，
		// 几周就能把日志写到几个 G。不在这里列出来，磁盘满了用户根本想不到是它。
		// 不设总量上限——轮转已经管了，这里只让人看见。
		mk("logs", "网站日志", siteLogDirPath(), 0,
			"按大小和每天自动轮转，留 7 份", "谁来过、哪出错了；突然变大通常是有爬虫或被人刷"),
		mk("phplogs", "PHP 报错日志", sisoLogRoot, 0,
			"按大小和每天自动轮转，留 7 份", "只有勾了「独立运行身份」的站才有，各站分开记"),
	}
	var total int64
	for _, a := range areas {
		total += a.Bytes
	}
	storageCache = &storageSnapshot{at: time.Now(), areas: areas, total: total}
	return storageCache
}

// ---------- 接口 ----------

// apiStorageGet 页面用：各类占用（备份、库、回收站、日志）+ 盘还剩多少 + 两个上限。
func apiStorageGet(w http.ResponseWriter, r *http.Request) {
	snap := storageSnapshotNow()
	total, used, free := diskUsageOf(DataDir)
	// 数据目录查不到就退一步看站点根目录，两边同一个分区的情况最常见
	if total == 0 {
		total, used, free = diskUsageOf(NginxWebRoot)
	}
	resp := map[string]any{
		"areas":       snap.areas,
		"total":       snap.total,
		"total_str":   humanSize(snap.total),
		"data_dir":    DataDir,
		"cap_site_mb": capLimitMB(setCapSiteMB, capSiteDefaultMB),
		"cap_db_mb":   capLimitMB(setCapDBMB, capDBDefaultMB),
	}
	if total > 0 {
		pct := float64(used) / float64(total) * 100
		resp["disk"] = map[string]any{
			"total": total, "total_str": humanSize(total),
			"used": used, "used_str": humanSize(used),
			"free": free, "free_str": humanSize(free),
			"percent": round1(pct),
		}
		// 全站的备份占用跟整块盘比一句：让人知道"备份到底吃不吃盘"
		if total > 0 {
			resp["backup_pct"] = round2(float64(snap.total) / float64(total) * 100)
		}
	}
	okJSON(w, resp, "")
}

// 取一个"MB 数"字段的四种情形。分开是因为它们的意思完全不同：
// 没传 = 别动，传了空串 = 回默认，传了数字 = 就用这个，传了乱七八糟 = 报错。
// 全糊成空字符串的话，"没传"会被当成"回默认"——客户端少传一个字段，
// 上限就被悄悄改回默认，接口还回"上限存下了"，这叫骗人。
const (
	fieldAbsent = iota
	fieldEmpty
	fieldOK
	fieldBad
)

// jsonIntField 数字和字符串都认。
// 只认 string 会漏掉数字：curl -d '{"site_mb":5}'、各种 SDK、AI 直接调用，
// 数字全都被读成空，静默按默认值走。测试里用字符串传所以没抓到。
func jsonIntField(m map[string]any, key string) (int, int) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, fieldAbsent
	}
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, fieldEmpty
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, fieldBad
		}
		return n, fieldOK
	case float64:
		if t < 0 || t != math.Trunc(t) {
			return 0, fieldBad
		}
		if t > float64(capMaxMB) {
			return 0, fieldBad
		}
		return int(t), fieldOK
	case bool:
		return 0, fieldBad
	}
	return 0, fieldBad
}

// apiStorageCapSave 存两个上限。0 = 不限，不传 = 保持原样，空串 = 回默认。
func apiStorageCapSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	// 入参叫 site_mb / db_mb，落到设置里叫 storage_cap_site_mb / storage_cap_db_mb。
	// 这两套名字混用过的坑：值存进了 json 那套键，读的时候读设置那套键永远是空，
	// 结果页面上限看着改好了，一点儿都没生效。
	put := func(jsonKey, setKey, label string, def int) (int, string) {
		n, kind := jsonIntField(m, jsonKey)
		switch kind {
		case fieldAbsent:
			return capLimitMB(setKey, def), "" // 没传就一个字不动
		case fieldEmpty:
			settingUpdate(func(m map[string]string) { delete(m, setKey) }) // 清空 = 回默认
			return capLimitMB(setKey, def), ""
		case fieldBad:
			return -1, label + "要填 0 或正整数（单位 MB），最大 " + itoa(capMaxMB)
		}
		if n > capMaxMB {
			return -1, label + "最大能填 " + itoa(capMaxMB) + " MB"
		}
		settingSet(setKey, strconv.Itoa(n))
		return n, ""
	}
	siteMB, errMsg := put("site_mb", setCapSiteMB, "整站备份上限", capSiteDefaultMB)
	if errMsg != "" {
		failCode(w, codeBadParam, errMsg)
		return
	}
	dbMB, errMsg := put("db_mb", setCapDBMB, "数据库导出上限", capDBDefaultMB)
	if errMsg != "" {
		failCode(w, codeBadParam, errMsg)
		return
	}
	db.logOp(sessionOf(r).Username, "改备份占用上限", "整站 "+capStrOf(siteMB)+" / 数据库 "+capStrOf(dbMB))
	db.save()
	invalidateStorageCache()

	// 改小了要立刻见效，不用等下一次备份：当场按新上限清一遍。
	rmSite, freedSite := pruneSiteBackupsTo(capLimitBytes(setCapSiteMB, capSiteDefaultMB))
	rmDB, freedDB := pruneDBBackupsTo(capLimitBytes(setCapDBMB, capDBDefaultMB))
	msg := "上限存下了"
	if rmSite+rmDB > 0 {
		msg += "，按新上限清掉 " + itoa(rmSite+rmDB) + " 个旧备份，腾出 " + humanSize(freedSite+freedDB)
		// 清台账是写操作，save 一次
		db.save()
	}
	okJSON(w, map[string]any{"site_mb": siteMB, "db_mb": dbMB,
		"removed": rmSite + rmDB, "freed": freedSite + freedDB}, msg)
}

// apiStorageClean 按当前上限清一次（页面上的"现在清一次"）。
func apiStorageClean(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	key := strVal(m, "key")
	switch key {
	case "site", "db", "all":
	default:
		failCode(w, codeBadParam, "要清哪一类没说清楚")
		return
	}
	rmSite, freedSite := 0, int64(0)
	rmDB, freedDB := 0, int64(0)
	if key == "site" || key == "all" {
		rmSite, freedSite = pruneSiteBackupsTo(capLimitBytes(setCapSiteMB, capSiteDefaultMB))
	}
	if key == "db" || key == "all" {
		rmDB, freedDB = pruneDBBackupsTo(capLimitBytes(setCapDBMB, capDBDefaultMB))
	}
	if rmSite+rmDB > 0 {
		db.logOp(sessionOf(r).Username, "按上限清备份", "清掉 "+itoa(rmSite+rmDB)+" 个")
		db.save()
	}
	invalidateStorageCache()
	total, freed := rmSite+rmDB, freedSite+freedDB
	if total == 0 {
		okJSON(w, map[string]any{"removed": 0, "freed": 0},
			"没有超上限的，一个都没删。要腾地方可以清回收站，或者在列表里手动删旧备份")
		return
	}
	okJSON(w, map[string]any{"removed": total, "freed": freed, "freed_str": humanSize(freed)},
		"清掉 "+itoa(total)+" 个最老的，腾出 "+humanSize(freed))
}

// ---------- 按总量上限清理 ----------
//
// 两个函数都要求调用方已经持着 storeMu 的写锁（handler 里 storeGuard 已经拿过，
// 后台 goroutine 要自己拿）——它们会改 db.Backups 台账。

// pruneSiteBackupsTo 把 backups/ 压到 maxBytes 以内。maxBytes<=0 表示不限。
// 只动台账里认得、文件真的在的那些；最新一份无论如何不删。
func pruneSiteBackupsTo(maxBytes int64) (removed int, freed int64) {
	if maxBytes <= 0 {
		return 0, 0
	}
	// 正在跑的这次备份不在台账里（成功后才写），所以不会被误删
	type cand struct {
		idx  int
		size int64
	}
	var all []cand
	var total int64
	for i := range db.Backups {
		p, okName := backupArchivePath(db.Backups[i].Filename)
		if !okName {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue // 文件已经没了，交给"清理多余包"那套去收拾
		}
		all = append(all, cand{idx: i, size: fi.Size()})
		total += fi.Size()
	}
	if total <= maxBytes || len(all) <= 1 {
		return 0, 0
	}
	// 老的先删：台账里带创建时间，字符串格式可直接比
	sort.SliceStable(all, func(i, j int) bool {
		return db.Backups[all[i].idx].CreatedAt < db.Backups[all[j].idx].CreatedAt
	})
	drop := map[int]bool{}
	for _, c := range all {
		if total <= maxBytes || len(all)-len(drop) <= 1 {
			break
		}
		fn := db.Backups[c.idx].Filename
		p, okName := backupArchivePath(fn)
		if !okName {
			continue
		}
		if err := os.Remove(p); err != nil {
			continue // 删不掉就留一份，别在台账里记成删了
		}
		drop[c.idx] = true
		removed++
		freed += c.size
		total -= c.size
	}
	if len(drop) == 0 {
		return 0, 0
	}
	kept := make([]BackupItem, 0, len(db.Backups)-len(drop))
	for i, b := range db.Backups {
		if !drop[i] {
			kept = append(kept, b)
		}
	}
	db.Backups = kept
	return removed, freed
}

// pruneDBBackupsTo 把 dbbackups/ 整个目录压到 maxBytes 以内。
// 规则比整站那边多一条：每个库至少留一份——不然多库的机器上，
// 一个特别大的库会把别的库的备份全挤掉，那些库等于没备份。
func pruneDBBackupsTo(maxBytes int64) (removed int, freed int64) {
	if maxBytes <= 0 {
		return 0, 0
	}
	root := dbBackupBaseDir()
	dirs, err := os.ReadDir(root)
	if err != nil {
		return 0, 0
	}
	type f struct {
		path string
		db   string
		mod  time.Time
		size int64
	}
	var files []f
	perDB := map[string]int{}
	var total int64
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dbName := d.Name()
		sub := filepath.Join(root, dbName)
		ents, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !dbBackupFileNameOK(dbName, e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			files = append(files, f{path: filepath.Join(sub, e.Name()), db: dbName, mod: info.ModTime(), size: info.Size()})
			perDB[dbName]++
			total += info.Size()
		}
	}
	if total <= maxBytes || len(files) == 0 {
		return 0, 0
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, x := range files {
		if total <= maxBytes {
			break
		}
		if perDB[x.db] <= 1 {
			continue // 这个库只剩这一份了，跳过
		}
		if err := os.Remove(x.path); err != nil {
			continue
		}
		perDB[x.db]--
		removed++
		freed += x.size
		total -= x.size
	}
	return removed, freed
}
