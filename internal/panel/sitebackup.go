package panel

// 站点自动备份：给网站兜底，到点自己备一份，只留最近几份。
//
// 为什么要有：面板早就有手动备份，数据库也有定时备份，唯独网站文件只能人去点。
// 给客户托管官网，最怕的就是"站被改坏了 / 文件被误删了，而最近一份备份是上个月的"。
// 客户不会自己去点备份，出事了只会打电话。
//
// 为什么默认关：一个整站包小则几十兆、大则几个 G，不声不响每天夜里往盘里堆，
// 小机器几天就被备份撑满，最后连面板日志都写不进去。装机的人得知道这件事才打开。
//
// 跟手动备份的关系：共用同一把"重活"闸（beginHeavy）。手动备份、恢复、导入
// 正在跑的时候，这一轮自动备份直接跳过、记一行日志，不去抢磁盘 IO。

import (
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 站点自动备份的默认值。周期写"每天凌晨 4:30"：这个点网站没人访问，
// 打包时读文件不会跟访客抢，万一把机器拖慢也没人感觉到。
const (
	siteAutoTimingDefault = "30 4 * * *"
	siteAutoKeepDefault   = 3
	siteAutoKeepMin       = 1
	siteAutoKeepMax       = 30
)

// siteAutoFilePrefix 自动备份包的文件名前缀。
// 清理只认这个前缀：手动备的份、用户自己拷进来的包，一律不碰。
func siteAutoFilePrefix(siteName string) string { return "auto-" + siteName + "-" }

// siteAutoTiming 这个站实际生效的周期（没填过就用默认）。
func siteAutoTiming(a SiteAdv) string {
	if strings.TrimSpace(a.AutoBackupTiming) == "" {
		return siteAutoTimingDefault
	}
	return strings.TrimSpace(a.AutoBackupTiming)
}

// siteAutoKeep 这个站实际生效的保留份数（没填过就用默认）。
func siteAutoKeep(a SiteAdv) int {
	if a.AutoBackupKeep <= 0 {
		return siteAutoKeepDefault
	}
	if a.AutoBackupKeep > siteAutoKeepMax {
		return siteAutoKeepMax
	}
	return a.AutoBackupKeep
}

// siteAutoCheck 保存前的校验，返回一句给人看的话，空串表示能存。
// 校验放在这里而不是保存之后：周期写错的计划存进去永远不会触发，
// 等到要恢复时才发现一份备份都没有，那时候已经晚了。
func siteAutoCheck(timing string, keep int) string {
	timing = strings.TrimSpace(timing)
	if timing == "" {
		return "自动备份的周期不能空"
	}
	if !cronTimingValid(timing) {
		return "周期写法不对。按「分 时 日 月 周」五段写，比如每天 4:30 就是 30 4 * * *"
	}
	if _, ok := cronExprParsed(timing); !ok {
		return "这个周期面板认不出来。只支持 * 、数字、a-b、*/n 这几种写法（不支持 mon、jan 这类英文）"
	}
	if keep < siteAutoKeepMin || keep > siteAutoKeepMax {
		return "保留份数得是 " + strconv.Itoa(siteAutoKeepMin) + " 到 " + strconv.Itoa(siteAutoKeepMax) + " 之间"
	}
	return ""
}

// siteAutoRunning 哪些站正在备。到点了但上一份还没打完，这一轮跳过。
var siteAutoRunning sync.Map

// runSiteAutoBackup 起一份某个站的自动备份。同步执行，调用方用 safeGo 包。
func runSiteAutoBackup(siteName string) {
	if _, busy := siteAutoRunning.LoadOrStore(siteName, true); busy {
		return
	}
	defer siteAutoRunning.Delete(siteName)

	// 拿不到重活闸说明手动备份/恢复/导入在跑，这一轮让路。
	// 记日志不记"失败"：这不是备份出问题，是排到了别的事后面。
	if msg := beginHeavy(); msg != "" {
		log.Printf("站点 %s 的自动备份这轮跳过：%s", siteName, msg) // #nosec G706 -- siteName 建站时已按站名规则校验过
		return
	}
	defer releaseHeavy()

	defer func() {
		if r := recover(); r != nil {
			log.Printf("站点 %s 的自动备份 panic: %v", siteName, r) // #nosec G706 -- siteName 建站时已按站名规则校验过
			markSiteAuto(siteName, "", 0, "自动备份出了内部错误，看面板日志排查")
		}
	}()

	storeMu.RLock()
	var found *Site
	for i := range db.Sites {
		if db.Sites[i].Name == siteName {
			cp := db.Sites[i]
			found = &cp
			break
		}
	}
	storeMu.RUnlock()
	if found == nil {
		return // 站没了，不用备
	}
	// 目录不在就别打包了：报错会是 tar 的一句话，用户看不懂，
	// 也不知道该去补目录还是删站。给一句人能照做的。
	if siteDirMissing(*found) {
		markSiteAuto(siteName, "", 0, "这个站的目录在服务器上已经不在了，先补一个空目录（或把这个站删掉）再备份")
		return
	}

	// 打包清单：只这一个站（它自己的库也一并带上，不然恢复出来是空壳站）
	plan, msg := parseBackupPlan(map[string]any{"sites": []any{siteName}})
	if plan == nil {
		markSiteAuto(siteName, "", 0, msg)
		return
	}
	ent, _, err := plan.entries()
	defer os.RemoveAll(filepath.Join(DataDir, "tmp-sql"))
	defer os.RemoveAll(filepath.Join(DataDir, "tmp-manifest"))
	if err != nil {
		markSiteAuto(siteName, "", 0, "打包准备失败："+err.Error())
		return
	}

	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		markSiteAuto(siteName, "", 0, "备份目录建不起来："+err.Error()+"（磁盘满了或者权限不对）")
		return
	}
	stamp := time.Now().Format("20060102-1504")
	fname := siteAutoFilePrefix(siteName) + stamp + ".tar.gz"
	fpath := filepath.Join(backupsDir(), fname)
	// 同一分钟里手动点过一次也不会撞名：加后缀，谁也别盖谁
	for n := 2; ; n++ {
		if _, err := os.Stat(fpath); os.IsNotExist(err) { // #nosec G703 -- fpath 是备份目录 + 面板生成的文件名
			break
		}
		fpath = filepath.Join(backupsDir(), siteAutoFilePrefix(siteName)+stamp+"-"+strconv.Itoa(n)+".tar.gz")
		if n > 20 {
			break
		}
	}
	fname = filepath.Base(fpath)

	if err := createTarGzOpt(fpath, ent, backupEncryptEnabled()); err != nil {
		// 失败不留半截包：半个包恢复时看着像成功，最坑人
		_ = os.Remove(fpath) // #nosec G703 -- fpath 是备份目录 + 面板生成的文件名
		markSiteAuto(siteName, "", 0, "备份失败："+err.Error())
		return
	}
	_ = os.Chmod(fpath, 0o600) // #nosec G703 -- fpath 是备份目录 + 面板生成的文件名
	var size int64
	if fi, err := os.Stat(fpath); err == nil { // #nosec G703 -- fpath 是备份目录 + 面板生成的文件名
		size = fi.Size()
	}

	// 落盘就验一遍。自动备份是"出事时唯一能靠的那份"，更不能存一个打不开的包还报成功。
	// 读包在锁外做，别占着台账锁。
	vstate, vmsg := verifyBackupPackage(fpath)
	verifiedAt := ""
	if vstate != backupVerifyNone {
		verifiedAt = now()
	}

	// 写台账 + 按份数清理 + 核总量上限，一次性在写锁里做完
	storeMu.Lock()
	db.Backups = append(db.Backups, BackupItem{
		ID: db.next("backups"), Filename: fname, Kind: "site-auto", Scope: siteName,
		Note: "自动备份", Size: size, CreatedAt: now(),
		VerifyState: vstate, VerifyMsg: vmsg, VerifiedAt: verifiedAt,
	})
	keep := siteAutoKeep(found.Adv)
	dropped := pruneSiteAutoBackupsLocked(siteName, keep)
	totalDrop, freed := pruneSiteBackupsTo(capLimitBytes(setCapSiteMB, capSiteDefaultMB))
	markSiteAutoLocked(siteName, fname, size, "")
	storeMu.Unlock()
	invalidateStorageCache()

	if dropped > 0 || totalDrop > 0 {
		log.Printf("站点 %s 的自动备份完成：%s（%d KB），按份数清掉 %d 个、超总量上限再清 %d 个（%s）", // #nosec G706 -- siteName 建站时已按站名规则校验过
			siteName, fname, size/1024, dropped, totalDrop, humanSize(freed))
	} else {
		log.Printf("站点 %s 的自动备份完成：%s（%d KB）", siteName, fname, size/1024) // #nosec G706 -- siteName 建站时已按站名规则校验过
	}
}

// pruneSiteAutoBackupsLocked 只删这个站自己生成的自动备份包，留最新的 keep 份。
// 手动备的份、别的站的包一律不碰——那是用户自己点的，什么时候删由他定。
// 调用方必须持有写锁。
func pruneSiteAutoBackupsLocked(siteName string, keep int) int {
	if keep < 1 {
		keep = 1
	}
	prefix := siteAutoFilePrefix(siteName)
	type cand struct {
		idx int
	}
	var mine []cand
	for i := range db.Backups {
		b := db.Backups[i]
		if b.Kind != "site-auto" {
			continue
		}
		if b.Scope != siteName && !strings.HasPrefix(b.Filename, prefix) {
			continue
		}
		mine = append(mine, cand{idx: i})
	}
	if len(mine) <= keep {
		return 0
	}
	// 新的留、老的删：台账里创建时间字符串可直接比大小
	sort.SliceStable(mine, func(i, j int) bool {
		return db.Backups[mine[i].idx].CreatedAt < db.Backups[mine[j].idx].CreatedAt
	})
	drop := map[int]bool{}
	for _, c := range mine {
		if len(mine)-len(drop) <= keep {
			break
		}
		fn := db.Backups[c.idx].Filename
		p, okName := backupArchivePath(fn)
		if !okName {
			continue // 名字不对的这条不动它，交给"清理多余包"和台账清理
		}
		if err := os.Remove(p); err != nil {
			continue // 删不掉就留着，别在台账里记成删了
		}
		drop[c.idx] = true
	}
	if len(drop) == 0 {
		return 0
	}
	kept := make([]BackupItem, 0, len(db.Backups)-len(drop))
	for i, b := range db.Backups {
		if !drop[i] {
			kept = append(kept, b)
		}
	}
	db.Backups = kept
	return len(drop)
}

// markSiteAuto 记一次自动备份的结果（自己拿锁的版本）。
func markSiteAuto(siteName, file string, size int64, errMsg string) {
	storeMu.Lock()
	markSiteAutoLocked(siteName, file, size, errMsg)
	storeMu.Unlock()
}

// markSiteAutoLocked 同上，调用方必须持有写锁。
// 成功就写"上次成功时间和文件"，失败就把原因留下——页面上要能看见它，
// 不然备份悄悄失败三个月也不会有人发现。
func markSiteAutoLocked(siteName, file string, size int64, errMsg string) {
	for i := range db.Sites {
		if db.Sites[i].Name != siteName {
			continue
		}
		a := &db.Sites[i].Adv
		a.AutoBackupLastRun = now()
		a.AutoBackupRuns++
		if errMsg != "" {
			a.AutoBackupFails++
			a.AutoBackupLastErr = errMsg
		} else {
			a.AutoBackupLastOK = a.AutoBackupLastRun
			a.AutoBackupLastErr = ""
			a.AutoBackupLastFile = file
			a.AutoBackupLastSize = size
		}
		return
	}
}

// dueSiteAutoBackups 这一刻该备哪几个站。
// 已经在这个分钟里跑过的跳过——调度循环 30 秒一次，一分钟会进来两回。
func dueSiteAutoBackups(t time.Time) []string {
	storeMu.RLock()
	sites := make([]Site, len(db.Sites))
	copy(sites, db.Sites)
	storeMu.RUnlock()

	minute := t.Format("2006-01-02 15:04")
	var out []string
	for _, s := range sites {
		if s.Adv.AutoBackup != 1 {
			continue
		}
		if s.Status != 1 {
			continue // 停用的站不用备：文件还在，但用户已经说它不对外了
		}
		if strings.HasPrefix(s.Adv.AutoBackupLastRun, minute) {
			continue
		}
		if !cronMinuteMatches(siteAutoTiming(s.Adv), t) {
			continue
		}
		// 目录都不在了，每晚对着一个不存在的目录打包只会天天记一条
		// 看不懂的失败。站点页那条红标已经把事说清楚了，这里不再掺一脚。
		if siteDirMissing(s) {
			continue
		}
		out = append(out, s.Name)
	}
	return out
}

// startSiteAutoBackupLoop 起常驻调度，跟数据库定时备份一个节奏：30 秒扫一次。
func startSiteAutoBackupLoop() {
	safeGo("站点自动备份", func() {
		time.Sleep(40 * time.Second)
		lastMinute := ""
		tick := func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("站点自动备份调度 panic，已跳过本轮：%v", r)
				}
			}()
			t := time.Now()
			minute := t.Format("2006-01-02 15:04")
			if minute == lastMinute {
				return
			}
			lastMinute = minute
			for _, name := range dueSiteAutoBackups(t) {
				name := name
				// 一个接一个跑：整站打包是重活，几个站同时打会把磁盘 IO 打满
				safeGo("站点自动备份一次", func() { runSiteAutoBackup(name) })
			}
		}
		tick()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			tick()
		}
	})
}
