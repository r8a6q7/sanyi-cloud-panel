package panel

// 数据库定时备份：面板自己按分钟盯着，到点 dump 一份，按保留份数删老的。
//
// 为什么不用系统 cron 生一条任务：数据库备份要能看清楚"上次成没成、为什么失败、
// 现在有几份、占多大"，这些系统 cron 一概不知道，失败了也只会往系统日志里扔一行。
// 面板自己调度，这些都能落在台账里给人在页面上看。
//
// 代价是要有一个常驻的小循环。它只做两件事：每分钟比一下时间、真到点了才起
// 后台 goroutine 去 dump。比时间这段是纯内存操作，不碰锁、不碰磁盘。

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DBBackupPlan 一条自动备份计划：哪个库、多久备一次、留几份。
// 一个库只允许一条——同一库配两条等于一晚 dump 两遍，白占 IO 和磁盘。
type DBBackupPlan struct {
	ID     int    `json:"id"`
	DBName string `json:"db_name"`
	// Timing 是 5 段 cron 表达式（分 时 日 月 周），跟计划任务一个写法。
	Timing string `json:"timing"`
	// Keep 保留份数，备份成功后按份数删最老的。
	Keep      int    `json:"keep"`
	Enabled   int    `json:"enabled"` // 1 开 / 0 停
	LastRun   string `json:"last_run"`
	LastOK    string `json:"last_ok"`
	LastErr   string `json:"last_err"`
	LastFile  string `json:"last_file"`
	LastSize  int64  `json:"last_size"`
	Runs      int    `json:"runs"`
	Fails     int    `json:"fails"`
	CreatedAt string `json:"created_at"`
}

// 保留份数的上下限。上限 60：一份库备份再小也是几十兆，
// 留太多最后把磁盘撑满，反而让整台机器起不来。
const (
	dbBackupKeepMin = 1
	dbBackupKeepMax = 60
)

// dbBackupRunning 记录哪些计划正在跑。
// 到点触发时如果上一份还没 dump 完，这一轮直接跳过——
// 库大的时候 dump 可能超过一分钟，硬叠加只会同时好几条 mysqldump 抢 IO。
var dbBackupRunning sync.Map

func dbBackupBaseDir() string { return filepath.Join(DataDir, "dbbackups") }

// dbBackupDir 每个库一个子目录，名字直接用库名（库名在建库时已限过字符集）。
func dbBackupDir(dbName string) string {
	return filepath.Join(dbBackupBaseDir(), dbName)
}

// ---------- cron 表达式：校验 + 匹配 ----------

// cronRange 是表达式里的一段，比如 "1-5/2" 就是 lo=1 hi=5 step=2。
type cronRange struct {
	lo, hi, step int
}

// parseCronField 解析单个字段。只认 *, 数字, a-b, 以及后缀 /n，逗号可并列。
// 刻意不认 mon/jan 这类英文缩写：认了一半最坑人——用户以为填对了，
// 面板也存下了，结果永远不触发，等到要恢复数据才发现一份备份都没有。
func parseCronField(field string, min, max int) ([]cronRange, bool) {
	var out []cronRange
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false
		}
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return nil, false
			}
			step = n
			part = part[:i]
		}
		lo, hi := min, max
		if part != "*" {
			if strings.Contains(part, "-") {
				ab := strings.SplitN(part, "-", 2)
				a, e1 := strconv.Atoi(ab[0])
				b, e2 := strconv.Atoi(ab[1])
				if e1 != nil || e2 != nil || a > b || a < min || b > max {
					return nil, false
				}
				lo, hi = a, b
			} else {
				n, err := strconv.Atoi(part)
				if err != nil || n < min || n > max {
					return nil, false
				}
				lo, hi = n, n
			}
		}
		out = append(out, cronRange{lo: lo, hi: hi, step: step})
	}
	return out, true
}

func cronRangesMatch(rs []cronRange, v int) bool {
	for _, r := range rs {
		if v >= r.lo && v <= r.hi && (v-r.lo)%r.step == 0 {
			return true
		}
	}
	return false
}

// cronExprParsed 把 5 段表达式全解析一遍，解析不了就说明用户填的东西面板不认。
func cronExprParsed(expr string) ([]string, bool) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, false
	}
	// 分、时、日、月、周：周写 0-7，7 和 0 都算周日
	bounds := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range fields {
		if _, ok := parseCronField(f, bounds[i][0], bounds[i][1]); !ok {
			return nil, false
		}
	}
	return fields, true
}

// cronMinuteMatches 这一刻该不该跑。
func cronMinuteMatches(expr string, t time.Time) bool {
	fields, ok := cronExprParsed(expr)
	if !ok {
		return false
	}
	bounds := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	vals := []int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), int(t.Weekday())}
	for i := range fields {
		rs, _ := parseCronField(fields[i], bounds[i][0], bounds[i][1])
		if cronRangesMatch(rs, vals[i]) {
			continue
		}
		// 周字段的特殊账：cron 里 7 也代表周日，而 Go 的 Sunday 是 0
		if i == 4 && vals[i] == 0 {
			if rs7, ok := parseCronField(fields[i], bounds[i][0], bounds[i][1]); ok && cronRangesMatch(rs7, 7) {
				continue
			}
		}
		return false
	}
	return true
}

// ---------- 保存前的校验 ----------

// dbBackupPlanCheck 返回一句给用户看的话，空串表示能存。
// 调用方需要已持锁（要读台账里的库）。
func dbBackupPlanCheck(dbName, timing string, keep int) string {
	if strings.TrimSpace(dbName) == "" {
		return "得先选一个库"
	}
	var found *Database
	for i := range db.Dbs {
		if db.Dbs[i].Name == dbName {
			found = &db.Dbs[i]
			break
		}
	}
	if found == nil {
		return "台账里没有这个库：" + dbName
	}
	if found.External {
		return "这个库在别的机器上，面板不碰别人的库。要备份请到那台机器上做"
	}
	if strings.TrimSpace(timing) == "" {
		return "周期不能空"
	}
	if !cronTimingValid(timing) {
		return "周期写法不对。按「分 时 日 月 周」五段写，比如每天 3 点就是 0 3 * * *"
	}
	if _, ok := cronExprParsed(timing); !ok {
		return "这个周期面板认不出来。只支持 * 、数字、a-b、*/n 这几种写法（不支持 mon、jan 这类英文）"
	}
	if keep < dbBackupKeepMin || keep > dbBackupKeepMax {
		return "保留份数得是 " + strconv.Itoa(dbBackupKeepMin) + " 到 " + strconv.Itoa(dbBackupKeepMax) + " 之间"
	}
	return ""
}

// ---------- 执行一次 ----------

// runDBBackup 跑一次某计划的备份。同步执行，调用方用 safeGo 包起来。
func runDBBackup(planID int) {
	// 同一计划不许叠着跑
	if _, busy := dbBackupRunning.LoadOrStore(planID, true); busy {
		return
	}
	defer dbBackupRunning.Delete(planID)

	// 快照：只拿这一小会儿读锁，后面的 dump 全程在锁外
	storeMu.RLock()
	var plan DBBackupPlan
	found := false
	for _, p := range db.DBBackupPlans {
		if p.ID == planID {
			plan = p
			found = true
			break
		}
	}
	var rec Database
	hasDB := false
	for _, d := range db.Dbs {
		if d.Name == plan.DBName && !d.External {
			rec, hasDB = d, true
			break
		}
	}
	// 上限和异地配置都在锁内取好，后面 dump 全程在锁外，不再碰全局设置（那会数据竞争）
	capBytes := capLimitBytes(setCapDBMB, capDBDefaultMB)
	mcfg := loadMirror()
	storeMu.RUnlock()

	if !found {
		return
	}
	startedAt := now()

	// 库没了 / 变成外部库了：把计划停掉并记清楚，别每分钟白跑一次刷日志
	if !hasDB {
		finishDBBackupPlan(planID, startedAt, "", 0, "台账里找不到这个库了（可能被删了，或者改成外部库了），这条计划已自动停用", false, true)
		log.Printf("数据库备份计划 #%d（%s）自动停用：库不在了", planID, plan.DBName)
		return
	}

	// 库名是台账字段，整站备份恢复会把它整份换掉，包里可以写 "../.."。
	// 拼进路径之前按库名规范验一遍：账面库名本来就只允许 [a-z][a-z0-9_]，不合法的一定不是面板自己建的。
	if !validDbIdent(plan.DBName) {
		finishDBBackupPlan(planID, startedAt, "", 0, "库名里有不该有的字符（多半是整站备份恢复带进来的），为防把文件写到别的目录，这条计划已自动停用", false, true)
		log.Printf("数据库备份计划 #%d 自动停用：库名不合法", planID)
		return
	}

	dir := dbBackupDir(plan.DBName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		finishDBBackupPlan(planID, startedAt, "", 0, "备份目录建不起来："+err.Error()+"（磁盘满了或者权限不对）", false, false)
		return
	}

	// 文件名带分钟，同一分钟不覆盖：万一手动点了一次、定时又跑了一次，
	// 后者加 -2、-3 后缀，谁也别把谁盖掉
	stamp := time.Now().Format("20060102-1504")
	dest := filepath.Join(dir, plan.DBName+"-"+stamp+".sql")
	for n := 2; ; n++ {
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			break
		}
		dest = filepath.Join(dir, plan.DBName+"-"+stamp+"-"+strconv.Itoa(n)+".sql")
		if n > 20 {
			break
		}
	}

	if err := dumpDatabase(rec, dest); err != nil {
		// 失败不留半截文件：半个 SQL 比没有更坑，恢复时看着像成功
		_ = os.Remove(dest)
		finishDBBackupPlan(planID, startedAt, "", 0, err.Error(), false, false)
		log.Printf("数据库 %s 的定时备份失败：%v", plan.DBName, err)
		return
	}

	var size int64
	if fi, err := os.Stat(dest); err == nil {
		size = fi.Size()
	}

	// 导出来不等于导对了：磁盘满、进程被杀，mariadb-dump 都可能留下一个
	// 有内容但没写完的文件。这次备份就当没成，也别往异地送一份坏的。
	if vs, vmsg := verifySQLDump(dest); vs != backupVerifyOK {
		finishDBBackupPlan(planID, startedAt, filepath.Base(dest), size, "导出的 SQL 验不过："+vmsg, false, false)
		log.Printf("数据库 %s 的备份验不过：%s", plan.DBName, vmsg)
		return
	}

	// 保留份数：只删这个库自己生成的 .sql，别碰用户手工放进去的东西
	removed, perr := pruneDBBackups(dir, plan.DBName, plan.Keep)
	if perr != nil {
		log.Printf("数据库 %s 的旧备份清理没做完：%v", plan.DBName, perr)
	}
	// 再核一次"所有库加起来最多占多少"：单个库 60 份够用，五个库就吃穿一块盘了。
	// 每库至少留一份这条规则由 pruneDBBackupsTo 自己守。
	rmTotal, freedTotal := pruneDBBackupsTo(capBytes)
	invalidateStorageCache()

	finishDBBackupPlan(planID, startedAt, filepath.Base(dest), size, "", true, false)
	log.Printf("数据库 %s 定时备份完成：%s（%d KB），清掉旧份 %d 个、超总量上限再清 %d 个（%s）",
		plan.DBName, filepath.Base(dest), size/1024, removed, rmTotal, humanSize(freedTotal))

	// 本地这份已经成立，再往异地送一份。送失败只是少一层保险，不改这次备份的结果。
	// 异地留几份用「备份存到别处」那个设置（mcfg.Keep），它管所有送去的东西；
	// 没填过就退回本计划的份数，别让异地无限攒。
	if mcfg.Mode != mirrorModeOff {
		mkeep := mcfg.Keep
		if mkeep <= 0 {
			mkeep = plan.Keep
		}
		if err := dbBackupMirrorPush(mcfg, dest, plan.DBName, mkeep); err != nil {
			log.Printf("数据库 %s 的备份没送到异地（本地这份是好的）：%v", plan.DBName, err)
			noteDBMirror(filepath.Base(dest), err)
		} else {
			log.Printf("数据库 %s 的备份已送到异地：%s", plan.DBName, mirrorDescribe(mcfg))
			noteDBMirror(filepath.Base(dest), nil)
		}
	}
}

// finishDBBackupPlan 把这次的结果写回台账。ok=false 表示失败（errMsg 是原因）。
// disable=true 时顺手把计划停掉。
func finishDBBackupPlan(planID int, startedAt, fileName string, size int64, errMsg string, ok, disable bool) {
	storeMu.Lock()
	defer storeMu.Unlock()
	for i := range db.DBBackupPlans {
		p := &db.DBBackupPlans[i]
		if p.ID != planID {
			continue
		}
		p.LastRun = startedAt
		p.Runs++
		if ok {
			p.LastOK = now()
			p.LastErr = ""
			p.LastFile = fileName
			p.LastSize = size
		} else {
			p.Fails++
			p.LastErr = errMsg
		}
		if disable {
			p.Enabled = 0
		}
		break
	}
	db.save()
}

// dbBackupFileNameOK 判断一个文件是不是本面板为这个库生成的那一类。
// 光看"以库名开头、以 .sql 结尾"不够：用户手工往这个目录里扔一个
// shop-手动导出的版本.sql，按前缀判断就会被当成自家的旧文件删掉。
// 所以必须精确到 <库名>-YYYYMMDD-HHMM(-N).sql 这个格式。
func dbBackupFileNameOK(dbName, name string) bool {
	rest, ok := strings.CutPrefix(name, dbName+"-")
	if !ok {
		return false
	}
	rest, ok = strings.CutSuffix(rest, ".sql")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 2 && len(parts) != 3 {
		return false
	}
	if len(parts[0]) != 8 || len(parts[1]) != 4 {
		return false
	}
	for _, p := range parts {
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// pruneDBBackups 只保留最近 keep 份，返回删了几个。
// 只认 "<库名>-*.sql" 这种文件名——目录里用户自己塞的 .sql 版本或者别的东西一概不碰。
func pruneDBBackups(dir, dbName string, keep int) (int, error) {
	if keep < dbBackupKeepMin {
		keep = dbBackupKeepMin
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	type item struct {
		name string
		mod  time.Time
	}
	var files []item
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !dbBackupFileNameOK(dbName, n) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, item{name: n, mod: fi.ModTime()})
	}
	// 新的在前
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	removed := 0
	var firstErr error
	for i := keep; i < len(files); i++ {
		if err := os.Remove(filepath.Join(dir, files[i].name)); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

// ---------- 调度循环 ----------

// dueDBBackupPlans 挑出这一分钟该跑的计划（快照，读锁毫秒级）。
func dueDBBackupPlans(t time.Time) []int {
	storeMu.RLock()
	plans := make([]DBBackupPlan, len(db.DBBackupPlans))
	copy(plans, db.DBBackupPlans)
	storeMu.RUnlock()

	var ids []int
	for _, p := range plans {
		if p.Enabled != 1 {
			continue
		}
		if cronMinuteMatches(p.Timing, t) {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// startDBBackupLoop 起常驻调度。
// 30 秒扫一次：分钟级的周期，30 秒一定能在这一分钟内命中一次；
// 再快没必要，只是白烧 CPU 去算 cron。
func startDBBackupLoop() {
	safeGo("数据库定时备份", func() {
		time.Sleep(30 * time.Second)
		lastMinute := ""
		tick := func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("数据库定时备份调度 panic，已跳过本轮：%v", r)
				}
			}()
			t := time.Now()
			minute := t.Format("2006-01-02 15:04")
			if minute == lastMinute {
				return // 这一分钟已经看过
			}
			lastMinute = minute
			for _, id := range dueDBBackupPlans(t) {
				id := id
				safeGo("数据库备份计划", func() { runDBBackup(id) })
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

// ---------- 接口 ----------

// dbBackupPlanView 给页面用的一条：计划本身 + 磁盘上的现状。
type dbBackupPlanView struct {
	DBBackupPlan
	DBExists bool  `json:"db_exists"`
	FileCnt  int   `json:"file_cnt"`
	DirBytes int64 `json:"dir_bytes"`
}

// countDBBackupFiles 数一下这个库目录里有多少份、占多大地。
func countDBBackupFiles(dir, dbName string) (int, int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	cnt := 0
	var size int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !dbBackupFileNameOK(dbName, n) {
			continue
		}
		if fi, err := e.Info(); err == nil {
			cnt++
			size += fi.Size()
		}
	}
	return cnt, size
}

// 注意：这几个 handler 全都跑在 storeGuard 里，进门时全局锁已经被中间件拿住了
// （GET 拿读锁，POST/DELETE 拿写锁）。handler 里绝不能再拿一次 storeMu——
// 同一把不可重入的锁再拿一次就是当场自锁，整个面板卡到重启。踩过。
func apiDBBackupsList(w http.ResponseWriter, r *http.Request) {
	plans := make([]DBBackupPlan, len(db.DBBackupPlans))
	copy(plans, db.DBBackupPlans)
	dbs := make([]Database, len(db.Dbs))
	copy(dbs, db.Dbs)

	exist := map[string]bool{}
	for _, d := range dbs {
		if !d.External {
			exist[d.Name] = true
		}
	}
	out := make([]dbBackupPlanView, 0, len(plans))
	for _, p := range plans {
		v := dbBackupPlanView{DBBackupPlan: p, DBExists: exist[p.DBName]}
		v.FileCnt, v.DirBytes = countDBBackupFiles(dbBackupDir(p.DBName), p.DBName)
		out = append(out, v)
	}
	// 顺带把"有哪些库可以配"给前端，省得再拉一次数据库列表
	var candidates []map[string]any
	for _, d := range dbs {
		if d.External {
			continue
		}
		candidates = append(candidates, map[string]any{
			"name": d.Name, "size": d.Size, "site_name": d.SiteName,
		})
	}
	okJSON(w, map[string]any{"plans": out, "candidates": candidates, "dir": dbBackupBaseDir()}, "")
}

func apiDBBackupsSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	dbName := strings.TrimSpace(strVal(m, "db_name"))
	timing := strings.TrimSpace(strVal(m, "timing"))
	keep := 7 // 默认留 7 份，一周的量
	if _, ok := m["keep"]; ok {
		keep = intValOf(m["keep"])
	}
	enabled := 1
	if v, ok := m["enabled"]; ok {
		enabled = 0
		if b, isBool := v.(bool); isBool && b {
			enabled = 1
		}
	}

	if msg := dbBackupPlanCheck(dbName, timing, keep); msg != "" {
		failCode(w, codeBadParam, msg)
		return
	}
	// 一个库只配一条：同一个库配两条，等于一晚上 dump 两遍，纯浪费 IO
	var hit *DBBackupPlan
	for i := range db.DBBackupPlans {
		if db.DBBackupPlans[i].DBName == dbName {
			hit = &db.DBBackupPlans[i]
			break
		}
	}
	// 路径里带 id 就是改现有的
	if idStr := r.PathValue("id"); idStr != "" {
		id, _ := strconv.Atoi(idStr)
		hit = nil
		for i := range db.DBBackupPlans {
			if db.DBBackupPlans[i].ID == id {
				hit = &db.DBBackupPlans[i]
				break
			}
		}
		if hit == nil {
			failCode(w, codeNotFound, "这条备份计划不存在，可能已经被删了")
			return
		}
		if hit.DBName != dbName {
			failCode(w, codeBadParam, "计划绑定的库不能改。要换库请删了重建")
			return
		}
	}
	if hit == nil {
		db.DBBackupPlans = append(db.DBBackupPlans, DBBackupPlan{
			ID: db.next("db_backup_plans"), DBName: dbName,
			Timing: timing, Keep: keep, Enabled: enabled, CreatedAt: now(),
		})
		hit = &db.DBBackupPlans[len(db.DBBackupPlans)-1]
	} else {
		hit.Timing = timing
		hit.Keep = keep
		hit.Enabled = enabled
	}
	res := *hit
	db.save()

	db.logOp(sessionOf(r).Username, "数据库自动备份", dbName+" / "+timing+" / 留 "+strconv.Itoa(keep)+" 份")
	okJSON(w, res, "存好了")
}

func apiDBBackupsDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	idx := -1
	var name string
	for i := range db.DBBackupPlans {
		if db.DBBackupPlans[i].ID == id {
			idx = i
			name = db.DBBackupPlans[i].DBName
			break
		}
	}
	if idx < 0 {
		failCode(w, codeNotFound, "这条备份计划不存在，可能已经被删了")
		return
	}
	db.DBBackupPlans = append(db.DBBackupPlans[:idx], db.DBBackupPlans[idx+1:]...)
	db.save()
	db.logOp(sessionOf(r).Username, "删除数据库自动备份", name)
	// 已经备份出来的文件不删：计划是计划，文件是文件。
	// 删计划顺手把人家的备份也清了，那是灾难。
	okJSON(w, nil, "计划删了。已经备份出来的文件还在，没动")
}

func apiDBBackupsRun(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	found := false
	for _, p := range db.DBBackupPlans {
		if p.ID == id {
			found = true
			break
		}
	}
	if !found {
		failCode(w, codeNotFound, "这条备份计划不存在")
		return
	}
	// 只探一眼坑有没有被占：真正的占坑在 runDBBackup 里做，
	// 这里要是先占再放，中间那一瞬间两个请求都能挤进去。
	if _, busy := dbBackupRunning.Load(id); busy {
		failCode(w, codeStateConflict, "这条计划正在备份，等它跑完")
		return
	}
	safeGo("手动触发数据库备份", func() { runDBBackup(id) })
	okJSON(w, nil, "开始了，跑完在列表里能看到结果")
}

// apiDBBackupsFiles 列某个库已经备份出来的文件，最新的在前。
func apiDBBackupsFiles(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	found := false
	var name string
	for _, p := range db.DBBackupPlans {
		if p.ID == id {
			found = true
			name = p.DBName
			break
		}
	}
	if !found {
		failCode(w, codeNotFound, "这条备份计划不存在")
		return
	}
	dir := dbBackupDir(name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		okJSON(w, map[string]any{"items": []any{}, "dir": dir}, "")
		return
	}
	type item struct {
		Name    string `json:"name"`
		Size    int64  `json:"size"`
		ModTime string `json:"mod_time"`
		Path    string `json:"path"`
	}
	var items []item
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !dbBackupFileNameOK(name, n) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{
			Name: n, Size: fi.Size(),
			ModTime: fi.ModTime().Format("2006-01-02 15:04:05"),
			Path:    filepath.Join(dir, n),
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ModTime > items[j].ModTime })
	if items == nil {
		items = []item{}
	}
	okJSON(w, map[string]any{"items": items, "dir": dir}, "")
}
