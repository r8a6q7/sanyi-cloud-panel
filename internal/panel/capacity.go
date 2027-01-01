package panel

import (
	"fmt"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ===== 原 capacity_apply.go 的文件头注释 =====
// 数据库容量下发：把内存账里"数据库该拿多少"真正写进配置文件。
//
// 为什么要有这个：PHP 页的内存账早就写着「数据库 730M，其中 410M 给 buffer pool」，
// 可数据库那边还是发行版默认的 128M——页面上说得头头是道，机器上一点没变。账算得
// 再准，不落到配置文件里就是空话，用户还会以为已经配好了。
//
// 安全口径（三条，缺一条都不许上）：
//  1. 只改已经在用的那一份 cnf 里的 [mysqld] 段。不新建"被 include 的片段"——MariaDB
//     的 !includedir 各发行版不一样（/etc/my.cnf.d、/etc/mysql/mariadb.conf.d），
//     猜错就是写了个没人读的文件，比不改更糟：看着改过，实际没生效。
//  2. 写完先用 mariadbd --help 预演一遍。这条命令会真读配置，未知变量会让它报错退出，
//     等于"数据库下回还起得来吗"的免费彩排。不通过立刻把备份放回去。
//  3. **不自动重启**（D-006）。buffer pool 改大改小都得重启才生效，重启会断掉这台机器
//     上所有站点的连接，必须用户自己点。点了之后必须自检：起不来就还原备份再起一次，
//     不能让用户拿着一台连不上的数据库。

// ===== 原 capacity_apply.go =====
const (
	dbCapPoolKey   = "innodb_buffer_pool_size"
	dbCapConnKey   = "max_connections"
	dbCapOpTimeout = 25 * time.Second
	// 面板写进去的两行前面挂这个标记。目的是让人翻配置时一眼看出"这行是面板改的、
	// 按什么算的"，而不是对着一个来路不明的数字猜。
	dbCapMark = "# 这两项由面板按本机内存算出"
)

// dbCapTarget 找这台机器上真正会被读到的数据库配置文件。
// 顺序跟 hardenMariaDBBind 用同一份候选表：那边已经在用第一个存在的，这边跟着走，
// 免得"改绑定"和"改容量"落在两个文件上，彼此打架。
func dbCapTarget() (string, error) {
	for _, cnf := range mariadbBindConfCandidates {
		if st, err := os.Stat(cnf); err == nil && !st.IsDir() {
			return cnf, nil
		}
	}
	return "", fmt.Errorf("没找到数据库的配置文件，先确认这台机器装的是 MariaDB 还是 MySQL")
}

// dbCapInstalled 数据库装没装。没装就不给这个入口，省得点了一直报错。
func dbCapInstalled() bool {
	return hasBin("mariadbd") || hasBin("mysqld") || hasBin("mariadb") || hasBin("mysql")
}

// dbCapLive 读数据库现在真正生效的值（MB / 连接数）。
// ok 为假表示连不上——连不上就别拿配置文件里的字当"生效值"，
// 那只是"下次重启会变成什么"，两回事。
func dbCapLive() (poolMB, conns int64, ok bool) {
	out := runCmdTimeout(`mariadb -N -B -e "select round(@@innodb_buffer_pool_size/1048576), @@max_connections"`, dbCapOpTimeout)
	if out == "" {
		out = runCmdTimeout(`mysql -N -B -e "select round(@@innodb_buffer_pool_size/1048576), @@max_connections"`, dbCapOpTimeout)
	}
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return 0, 0, false
	}
	p, e1 := strconv.ParseInt(fields[0], 10, 64)
	c, e2 := strconv.ParseInt(fields[1], 10, 64)
	if e1 != nil || e2 != nil {
		return 0, 0, false
	}
	return p, c, true
}

// dbCapKeyOf 把一行配置拆成"小写的键"，不是键值行就返回空串。
// INI 里键名大小写不敏感，值里可能有 = （比如密码），所以只切第一个等号。
func dbCapKeyOf(line string) string {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") || strings.HasPrefix(t, "[") {
		return ""
	}
	i := strings.Index(t, "=")
	if i <= 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(t[:i]))
}

// dbCapRender 生成改好的配置正文：把数据库配置里的两个键改成给定值。
//
// 规则：
//   - 只认 [mysqld] 和 [mariadb] 两段（MariaDB 两个都读，[mariadb] 后读、会覆盖
//     [mysqld]，所以两段都得当作"自己的地盘"）。跟 hardenMariaDBBindAt 认的段一致。
//   - 段里有就地改（保持原位置，别人的注释和排版不动）。
//   - 同一个键在整份文件里**只留一行**：两个段各写一个不同数字，读配置的人会
//     以为改了没生效；INI 是后者覆盖前者，留多行只会添乱。
//   - 段里都没有就加到主段最后一个有效配置行后面。这条是实测改出来的：一开始
//     加在"下一个段头之前"，结果落到了段尾那堆 "# Galera-related settings"
//     注释底下，看着像 galera 的配置，读的人会犯迷糊。
func dbCapRender(raw string, poolMB, conns int64) string {
	want := []struct{ key, val string }{
		{dbCapPoolKey, strconv.FormatInt(poolMB, 10) + "M"},
		{dbCapConnKey, strconv.FormatInt(conns, 10)},
	}
	valOf := map[string]string{}
	for _, w := range want {
		valOf[w.key] = w.key + " = " + w.val
	}
	markLine := dbCapMark + "（总内存与连接数），换机器或改配置后可在面板上重算。"
	lines := strings.Split(raw, "\n")

	isSection := func(t string) bool {
		return strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]")
	}
	isEff := func(t string) bool {
		return t != "" && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, ";")
	}

	// 主段：有 [mysqld] 就写 [mysqld]，只有 [mariadb] 就写 [mariadb]。
	// 有些发行版把 MariaDB 专属设置全放 [mariadb]，那边另造一个 [mysqld]
	// 段虽然也能用，但等于在人家文件里多开一块，不如写进已有的段。
	mainName := ""
	for _, ln := range lines {
		low := strings.ToLower(strings.TrimSpace(ln))
		if low == "[mysqld]" {
			mainName = low
			break
		}
		if low == "[mariadb]" && mainName == "" {
			mainName = low
		}
	}

	out := make([]string, 0, len(lines)+4)
	done := map[string]bool{}
	marked := false
	inTarget := false
	inMain := false
	mainStarted := false
	mainLastEff := -1

	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		low := strings.ToLower(t)
		if isSection(low) {
			inTarget = low == "[mysqld]" || low == "[mariadb]"
			inMain = inTarget && !mainStarted && low == mainName
			if inMain {
				mainStarted = true
			}
			out = append(out, ln)
			continue
		}
		if !inTarget {
			out = append(out, ln)
			continue
		}
		if strings.HasPrefix(t, dbCapMark) {
			// 原样留在原位：丢掉再重放会让它每次跑到不同地方，点两下就不幂等了
			out = append(out, ln)
			marked = true
			continue
		}
		if key := dbCapKeyOf(ln); key != "" {
			if v, hit := valOf[key]; hit {
				if done[key] {
					continue // 整份文件只留一行
				}
				done[key] = true
				out = append(out, v)
				if inMain {
					mainLastEff = len(out) - 1
				}
				continue
			}
			// 别人的键（datadir、socket、bind-address……）原样留下。
			// 这里曾经写成"不管命中没命中都跳过"，把整段别的配置全删了
			// —— 数据库会直接起不来，单测当场抓住。
			out = append(out, ln)
			if inMain && isEff(t) {
				mainLastEff = len(out) - 1
			}
			continue
		}
		out = append(out, ln)
		if inMain && isEff(t) {
			mainLastEff = len(out) - 1
		}
	}

	add := make([]string, 0, 3)
	if mainName == "" {
		// 整份文件连 [mysqld] / [mariadb] 都没有：单独补一段
		add = append(add, "", "[mysqld]")
	} else if !marked {
		add = append(add, markLine)
	}
	for _, w := range want {
		if !done[w.key] {
			add = append(add, w.key+" = "+w.val)
		}
	}

	if len(add) == 0 {
		return strings.Join(out, "\n")
	}
	if mainName == "" {
		body := strings.TrimRight(strings.Join(out, "\n"), "\n")
		return body + "\n" + strings.Join(add, "\n") + "\n"
	}
	at := mainLastEff + 1
	if at <= 0 {
		// 主段里一行有效配置都没有：就接在主段头后面
		for i, ln := range out {
			if strings.ToLower(strings.TrimSpace(ln)) == mainName {
				at = i + 1
				break
			}
		}
	}
	next := make([]string, 0, len(out)+len(add))
	next = append(next, out[:at]...)
	next = append(next, add...)
	next = append(next, out[at:]...)
	return strings.Join(next, "\n")
}

// dbCapFileValues 从配置正文里读两个键的现值，读不到给 -1。
// 只用于"文件里写的是多少"这类展示，绝不当成生效值——文件里写着 410M、数据库
// 没重启时实际还是 128M，这两个数必须分开报。
func dbCapFileValues(raw string) (poolMB, conns int64) {
	poolMB, conns = -1, -1
	for _, ln := range strings.Split(raw, "\n") {
		switch dbCapKeyOf(ln) {
		case dbCapPoolKey:
			v := strings.TrimSpace(ln[strings.Index(ln, "=")+1:])
			// parseIniSize 回来的单位**已经是 MB**（带 M 的返回数字本身，纯字节的自己
			// 除好了）。这里别再除一次，否则 410M 会被算成 0 —— 单测当场抓到过。
			poolMB = parseIniSize(v)
		case dbCapConnKey:
			v := strings.TrimSpace(ln[strings.Index(ln, "=")+1:])
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				conns = n
			}
		}
	}
	return poolMB, conns
}

// dbCapCheck 拿 mariadbd --help 预演一遍：配置读得进去，数据库下回才起得来。
// 返回 false 时必须还原，不许把这份配置留在盘上。
func dbCapCheck() (bool, string) {
	bin := "mariadbd"
	if !hasBin(bin) {
		bin = "mysqld"
		if !hasBin(bin) {
			return true, "" // 没装数据库，没得验；调用方本来也不会走到这
		}
	}
	out, code, err := runRoot("sh", []string{"-c", bin + " --help --verbose >/dev/null 2>&1"}, dbCapOpTimeout)
	if err != nil || code != 0 {
		return false, firstLine(out)
	}
	return true, ""
}

// dbCapWrite 把算好的值写进配置，写坏了立刻还原。**不重启**。
// 返回的 prev 是改之前的正文，重启失败时要靠它退回去。
func dbCapWrite(poolMB, conns int64) (path string, prev string, changed bool, err error) {
	path, err = dbCapTarget()
	if err != nil {
		return "", "", false, err
	}
	// #nosec G304 -- path 只来自写死的候选表
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return path, "", false, fmt.Errorf("读不到 %s：确认面板有 root 权限", path)
	}
	prev = string(raw)
	next := dbCapRender(prev, poolMB, conns)
	if next == prev {
		return path, prev, false, nil // 已经就是这个值，不用写
	}

	if _, code, werr := runRootStdinText("tee", []string{path}, next, dbCapOpTimeout); werr != nil || code != 0 {
		return path, prev, false, fmt.Errorf("%s 没写进去，确认有 root 权限", path)
	}
	// 写完立刻验：验不过就把原样放回去，一步都不多留
	if ok, why := dbCapCheck(); !ok {
		_, _, _ = runRootStdinText("tee", []string{path}, prev, dbCapOpTimeout)
		return path, prev, false, fmt.Errorf("这份配置数据库读不了，已经还原：%s", why)
	}
	return path, prev, true, nil
}

// dbCapRestart 重启数据库并自检；起不来就还原配置再起一次。
// 这是唯一会让站点断线的动作，只由用户点按钮触发（D-006）。
func dbCapRestart(path, prev string) error {
	svc := "mariadb"
	if !hasBin("mariadbd") && hasBin("mysqld") {
		svc = "mysql"
	}
	if out := runCmdTimeout("systemctl restart "+svc, time.Minute); out == "" {
		// systemctl 没回话不代表失败，下面靠"连不连得上"判断
		_ = out
	}
	// 给数据库十几秒起来：2 核小机器上重启 2~4 秒，慢盘上会久一点
	for i := 0; i < 15; i++ {
		if _, _, ok := dbCapLive(); ok {
			return nil
		}
		time.Sleep(time.Second)
	}
	// 起不来：把配置还原，再起一次。用户宁可要一台用着旧值的数据库，
	// 也不要一台起不来的数据库。
	if path != "" && prev != "" {
		_, _, _ = runRootStdinText("tee", []string{path}, prev, dbCapOpTimeout)
		runCmdTimeout("systemctl restart "+svc, time.Minute)
		for i := 0; i < 15; i++ {
			if _, _, ok := dbCapLive(); ok {
				return fmt.Errorf("数据库用新配置起不来，已经改回原样并重新启动。旧配置还能用，新值这回想生效得先看看日志")
			}
			time.Sleep(time.Second)
		}
	}
	return fmt.Errorf("数据库起不来，配置也已经改回原样。到「网站日志」或系统里看 mariadb 的启动日志")
}

// dbCapSuggest 这台机器该给数据库多少 —— 直接复用内存账，不另算一套。
// 页面上的数字、保存时写进去的数字、检查时比的数字，必须是同一本账。
func dbCapSuggest() (poolMB, conns, dbBudgetMB int64, ok bool) {
	total, _ := readMemInfo()
	if total <= 0 {
		return 0, 0, 0, false
	}
	cores := runtime.NumCPU()
	plan := buildCapacityPlan(total, cores, 0, false, "", nil, dockerInstalled())
	return plan.DBPoolMB, plan.DBConns, plan.DBMB, true
}

// apiDBCapacityStatus 数据库这块：账上给多少、实际跑着多少、文件里写着多少。
// 三个数分开报，不许混成一个——用户最容易被"文件里写好了"骗过去。
func apiDBCapacityStatus(w http.ResponseWriter, r *http.Request) {
	if !dbCapInstalled() {
		okJSON(w, map[string]any{"installed": false}, "这台机器还没装数据库")
		return
	}
	poolWant, connsWant, dbBudget, ok := dbCapSuggest()
	if !ok {
		failCode(w, codeBadParam, "读不到这台机器的内存，算不了账")
		return
	}
	out := map[string]any{
		"installed":     true,
		"suggest_ok":    true,
		"pool_want":     poolWant,
		"conns_want":    connsWant,
		"db_budget":     dbBudget,
		"budget_str":    mbText(dbBudget),
		"pool_want_str": mbText(poolWant),
	}
	if path, err := dbCapTarget(); err == nil {
		out["conf_path"] = path
		// #nosec G304 -- path 来自写死的候选表
		if raw, rerr := os.ReadFile(path); rerr == nil {
			fp, fc := dbCapFileValues(string(raw))
			out["file_pool_mb"] = fp
			out["file_conns"] = fc
			if fp >= 0 {
				out["file_pool_str"] = mbText(fp)
			}
		}
	}
	if livePool, liveConns, live := dbCapLive(); live {
		out["live_pool_mb"] = livePool
		out["live_conns"] = liveConns
		out["live_pool_str"] = mbText(livePool)
		// 生效了没有：以"跑着的值"为准，差 5% 以内就算对上了
		// （buffer pool 会被 MariaDB 向上取整到实例块大小，不会分毫不差）
		near := func(a, b int64) bool {
			if b <= 0 {
				return a == b
			}
			d := a - b
			if d < 0 {
				d = -d
			}
			return d*20 <= b
		}
		out["applied"] = near(livePool, poolWant) && near(liveConns, connsWant)
		out["need_restart"] = !near(livePool, poolWant)
		okJSON(w, out, "")
		return
	}
	out["applied"] = false
	out["live_error"] = "连不上数据库，先确认它是不是在跑"
	okJSON(w, out, "连不上数据库，没法判断现在跑的是多少")
}

// apiDBCapacityApply 把账上的值写进配置文件。不重启，只落盘。
func apiDBCapacityApply(w http.ResponseWriter, r *http.Request) {
	if !dbCapInstalled() {
		failCode(w, codeBadParam, "这台机器还没装数据库")
		return
	}
	poolWant, connsWant, dbBudget, ok := dbCapSuggest()
	if !ok {
		failCode(w, codeBadParam, "读不到这台机器的内存，算不了账")
		return
	}
	if poolWant <= 0 || connsWant <= 0 {
		failCode(w, codeBadParam, "这本账算出来的数据库份额是 0，先看看内存是不是读错了")
		return
	}
	_, prev, changed, err := dbCapWrite(poolWant, connsWant)
	if err != nil {
		failCode(w, codeBadParam, err.Error())
		return
	}
	if changed {
		// 待还原点：只给"重启失败时退回"用，每次覆盖
		dbCapPendingSave(prev)
		// 长期备份：只留第一次那份，是用户人工回退用的原件
		keepDBBackup(prev)
	}
	msg := "写进去了。重启数据库之后生效——这一步会让所有网站断几秒钟，你点了才动"
	if !changed {
		msg = "配置里本来就是这个值，不用重写。想让数据库现在就用上，直接点重启"
	}
	okJSON(w, map[string]any{
		"pool_mb":       poolWant,
		"conns":         connsWant,
		"db_budget_str": mbText(dbBudget),
		"changed":       changed,
	}, msg)
}

// apiDBCapacityRestart 重启数据库让新值生效，起不来自动还原。
func apiDBCapacityRestart(w http.ResponseWriter, r *http.Request) {
	if !dbCapInstalled() {
		failCode(w, codeBadParam, "这台机器还没装数据库")
		return
	}
	path, err := dbCapTarget()
	if err != nil {
		failCode(w, codeBadParam, err.Error())
		return
	}
	// 还原点必须是"写配置之前的样子"。当前文件里多半已经是新值了，
	// 拿它当还原点等于没退——先用待还原点，没有再退到当前文件。
	prev := dbCapPendingLoad()
	if prev == "" {
		// #nosec G304 -- path 来自写死的候选表
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			failCode(w, codeBadParam, "读不到配置 "+path+"，没法在失败时还原，这次不重启")
			return
		}
		prev = string(raw)
	}
	if err := dbCapRestart(path, prev); err != nil {
		failCode(w, codeBadParam, err.Error())
		return
	}
	dbCapPendingDrop()
	pool, conns, _ := dbCapLive()
	okJSON(w, map[string]any{
		"pool_mb":  pool,
		"conns":    conns,
		"pool_str": mbText(pool),
	}, "数据库重启好了，现在生效的是 "+mbText(pool)+" buffer pool、"+itoa64(conns)+" 个连接")
}

// dbCapPendingPath 是"上一次写配置之前的样子"，专门给重启失败时还原用。
//
// 为什么不能直接拿"当前文件"当还原点：用户点了「写进配置」之后，文件里已经
// 是新值了。这时候重启失败、拿当前文件去还原，还原出来的还是那份新值，等于
// 什么都没退。必须留一份"写之前的"。
func dbCapPendingPath() string {
	if DataDir == "" {
		return ""
	}
	return DataDir + "/db-conf-pending-restore.cnf"
}

// dbCapPendingSave 每次真写配置前，把改动前的正文存成待还原点（覆盖）。
func dbCapPendingSave(prev string) {
	p := dbCapPendingPath()
	if p == "" || strings.TrimSpace(prev) == "" {
		return
	}
	_ = os.WriteFile(p, []byte(prev), 0o600) // #nosec G304,G703 -- 路径由面板自己的数据目录拼出
}

// dbCapPendingLoad 读待还原点；没有就返回空串，调用方自己退回当前文件。
func dbCapPendingLoad() string {
	p := dbCapPendingPath()
	if p == "" {
		return ""
	}
	// #nosec G304 -- 路径由面板自己的数据目录拼出
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

// dbCapPendingDrop 重启成功之后清掉：下次别再拿这份老账当还原点。
func dbCapPendingDrop() {
	if p := dbCapPendingPath(); p != "" {
		_ = os.Remove(p)
	}
}

// keepDBBackup 把改动前的配置在面板数据目录里留一份。
// 为什么不只靠内存里的 prev：面板进程万一重启，那份内存就没了，用户想回退都没原件。
func keepDBBackup(prev string) {
	if strings.TrimSpace(prev) == "" {
		return
	}
	if DataDir == "" {
		return
	}
	p := DataDir + "/db-conf-before-capacity.cnf"
	// 已经有一份就不覆盖。用户要的回退点是"面板第一次动手之前的样子"，
	// 不是"上一次改完的样子"——每写一次就覆盖一遍，回退等于退回上一版，
	// 出厂那份就再也找不回来了。
	if _, err := os.Stat(p); err == nil {
		return
	}
	_ = os.WriteFile(p, []byte(prev), 0o600) // #nosec G304,G703 -- 路径由面板自己的数据目录拼出
}

// ===== 原 capacity_budget.go 的文件头注释 =====
// 机器内存怎么分账。
//
// 为什么单独一文件：面板里所有"给几个进程、开几个连接"的数字，最后都落到同一本账上
// ——总内存就那么多，PHP、数据库、系统、应用四家分，谁多谁就少。以前这些数散在各处
// 的表单默认值里（"1 核 1G 给 5~10"），大机器上白瞎、小机器上直接 OOM。账算清了，
// 后面的公式才有分母。
//
// 这里的函数全是纯函数：不读 /proc、不碰文件、不写配置。谁去探测、什么时候探测，
// 是调用方的事（见 D-20261222-05：只在安装、建站、手动重检三个时机）。

// ===== 原 capacity_budget.go =====

// memBudget 是一台机器的内存账，单位 MB。四项之和加余量不超过 TotalMB。
type memBudget struct {
	TotalMB    int64
	SystemMB   int64 // 系统预留：面板自己、nginx、sshd、日志、页缓存
	DBMB       int64 // 数据库：buffer pool + 连接开销
	PHPTotalMB int64 // PHP 全部池加起来能用的内存
	AppMB      int64 // 容器与常驻进程的预留
	SpareMB    int64 // 余量：谁也不给，出事的时候靠它
	Notes      []string
}

// 账里的常量。写成常量不是为了好看，是为了"为什么是这些数"能一次说清：
//   - 系统预留跟着内存走一点（4%），但两头都夹住：小机器至少 512M（nginx 和面板
//     自身的下限），大机器最多 2G（再多也是闲着）。
//   - 余量至少 128M；大机器上给到 8%，但不超过 2G，避免 128G 的机器白留 10G。
//   - PHP 在剩下的内存里拿 45%（小机器 40%），并且总量不超过整机 30%——PHP 进程
//     是"按需涨"的，给太多等于让它在高峰期把数据库的缓冲挤出去。
//   - 数据库拿到剩下的，夹在整机 20%~60%。40%~60% 是 buffer pool 的经验区间，
//     这里再加连接开销，所以下限放到 20%。
const (
	budgetSystemMinMB = 512
	budgetSystemMaxMB = 2048
	budgetSystemPct   = 4
	budgetSpareMinMB  = 128
	budgetSpareMaxMB  = 2048
	budgetSparePct    = 8
	budgetPHPCapPct   = 30
	budgetPHPSharePct = 45
	// 小机器（不到 2G）：PHP 让一让，数据库的缓冲比多开几个 PHP 进程更救命
	budgetPHPShareSmallPct = 40
	budgetSmallLineMB      = 2048
	budgetDBCapPct         = 60
	budgetDBFloorPct       = 20
	budgetAppPct           = 10
	budgetAppMaxMB         = 8192
	// 容器门槛：不到 2G 的机器不给应用留预算，也不让装 Docker（D-20261222-07）
	budgetAppMinTotalMB = 2048
	// PHP 池的地板：一个池至少要能开一个进程，再少就没有意义
	budgetPoolFloorMB = 64
	budgetPHPFloorMB  = 64
	budgetDBFloorMB   = 128
)

// splitMemoryBudget 把总内存切成四份加一份余量。
//
// hasApps 为真才给应用留预算：没装容器的机器上留一份"给未来的应用"，等于现在就让
// PHP 少吃 10%，用户看到的是"这面板配得偏小"，却是为一个还不存在的功能买单。
func splitMemoryBudget(totalMB int64, hasApps bool) memBudget {
	b := memBudget{TotalMB: totalMB}
	if totalMB <= 0 {
		b.Notes = append(b.Notes, "读不到总内存，这次不算账")
		return b
	}
	b.Notes = append(b.Notes, "总内存 "+mbText(totalMB))

	// 1) 系统预留
	switch {
	case totalMB < 1024:
		b.SystemMB = maxInt64(256, totalMB*30/100)
	default:
		b.SystemMB = clampInt64(budgetSystemMinMB+totalMB*budgetSystemPct/100, budgetSystemMinMB, budgetSystemMaxMB)
	}
	b.Notes = append(b.Notes, "系统预留 "+mbText(b.SystemMB)+"（面板自己、nginx、系统进程）")

	// 2) 余量
	b.SpareMB = clampInt64(totalMB*budgetSparePct/100, budgetSpareMinMB, budgetSpareMaxMB)
	if b.SpareMB > totalMB/4 {
		// 极小机器上 8% 连 128M 都不到，直接给到 1/4 就太狠了，退回去按 1/8 算
		b.SpareMB = maxInt64(64, totalMB/8)
	}
	b.Notes = append(b.Notes, "留余量 "+mbText(b.SpareMB)+"（谁也不给，出事靠它兜着）")

	// 3) 应用预留
	if hasApps && totalMB >= budgetAppMinTotalMB {
		b.AppMB = minInt64(totalMB*budgetAppPct/100, budgetAppMaxMB)
		b.Notes = append(b.Notes, "给容器/常驻进程留 "+mbText(b.AppMB))
	} else if hasApps {
		b.Notes = append(b.Notes, "这台机器不到 2G，不给容器留内存（也不建议装 Docker）")
	}

	// 极小的机器（256M 这种）上，"系统 + 余量"可能已经把内存吃光，剩下的算出来是
	// 负数。这时候从余量和系统预留里按序让出一点，保证 PHP 和数据库各有一口——
	// 让出来之后的数仍然在账上，不是凭空变出来的。
	rest := totalMB - b.SystemMB - b.SpareMB - b.AppMB
	if minRest := int64(budgetPoolFloorMB * 2); rest < minRest {
		need := minRest - rest
		take := minInt64(need, maxInt64(0, b.SpareMB-32))
		b.SpareMB -= take
		need -= take
		take = minInt64(need, maxInt64(0, b.SystemMB-96))
		b.SystemMB -= take
		rest = totalMB - b.SystemMB - b.SpareMB - b.AppMB
		if rest < 0 {
			rest = 0
		}
	}

	// 4) PHP 与数据库分剩下的
	sharePct := int64(budgetPHPSharePct)
	if totalMB < budgetSmallLineMB {
		sharePct = budgetPHPShareSmallPct
	}
	php := rest * sharePct / 100
	phpCap := totalMB * budgetPHPCapPct / 100
	if php > phpCap {
		php = phpCap
		b.Notes = append(b.Notes, "PHP 本来想拿剩下的 "+itoa(int(sharePct))+"%，但总数不超过整机 30%，压到 "+mbText(php))
	}
	if php < budgetPHPFloorMB {
		php = minInt64(budgetPHPFloorMB, rest)
	}
	db := rest - php

	// 5) 数据库的两头夹取：超了 60% 把富余退给 PHP，少于 20% 从 PHP 里借
	dbCap := totalMB * budgetDBCapPct / 100
	if db > dbCap {
		spill := db - dbCap
		db = dbCap
		// 退给余量，不退给 PHP：PHP 已经顶到自己 30% 的天花板了，再塞回去就等于
		// 刚立的规矩自己先破。留在余量里，机器内存越大越安全。
		b.SpareMB += spill
		b.Notes = append(b.Notes, "数据库顶到整机 60% 就不再涨，多出来的 "+mbText(spill)+" 退到余量")
	}
	dbFloor := totalMB * budgetDBFloorPct / 100
	if db < dbFloor {
		need := minInt64(dbFloor-db, php-budgetPHPFloorMB)
		if need > 0 {
			db += need
			php -= need
			b.Notes = append(b.Notes, "数据库低于整机 20%，从 PHP 里挪 "+mbText(need)+"过来")
		}
	}

	b.PHPTotalMB = php
	b.DBMB = db
	b.Notes = append(b.Notes, "PHP 合计 "+mbText(php)+"｜数据库 "+mbText(db))
	return b
}

// dbBufferPoolMB 从数据库预算里先扣掉连接开销，剩下的才是 buffer pool。
//
// 为什么要扣：每个连接自己要占排序缓冲、连接缓冲、线程栈，十来个连接就是一两百兆。
// 把 buffer pool 直接设成整个数据库预算，连接一多就把机器顶穿。
func dbBufferPoolMB(dbBudgetMB int64, conns, perConnMB int64) int64 {
	if dbBudgetMB <= 0 {
		return 0
	}
	if perConnMB <= 0 {
		perConnMB = 8
	}
	if conns < 0 {
		conns = 0
	}
	overhead := conns * perConnMB
	pool := dbBudgetMB - overhead
	if pool < budgetDBFloorMB {
		// 连接开销已经把预算吃穿：pool 只留个最小值，剩下的问题交给"连接数是不是开太多"
		return minInt64(budgetDBFloorMB, dbBudgetMB)
	}
	return pool
}

// phpPoolDemand 是一个 PHP 池的需求：池名 + 池里挂了多少站。
type phpPoolDemand struct {
	Name  string
	Sites int64
}

// phpPoolShare 是分给某个池的预算。
type phpPoolShare struct {
	Name     string
	Sites    int64
	BudgetMB int64
	// Children 是"这个池照这份预算能开几个进程"，由 buildCapacityPlan 填。
	// 放在这里而不是另开一张表：预算和进程数分开传，界面上很容易配错行。
	Children int64
}

// splitPHPBudget 把 PHP 总预算按池切开。
//
// 这一步是 D-20261222-15 的核心：池是按 PHP 版本分的，站是池内共享的。如果每个池
// 都拿整机内存算 children，两个版本十个站就是十几倍超分。所以必须先把预算切开，
// 每个池只在自己的那份里算进程数。
//
// 分法：每池先给一份地板（够开一个进程），剩下的按挂站数加权分。挂站多的池多拿，
// 空池（0 个站）也不给 0——它随时可能被挂上站，给 0 就等于"这个版本永远不能用"。
func splitPHPBudget(totalMB int64, pools []phpPoolDemand, floorMB int64) []phpPoolShare {
	n := len(pools)
	if n == 0 {
		return nil
	}
	if floorMB < budgetPoolFloorMB {
		floorMB = budgetPoolFloorMB
	}
	out := make([]phpPoolShare, n)
	if totalMB <= 0 {
		for i, p := range pools {
			out[i] = phpPoolShare{Name: p.Name, Sites: p.Sites}
		}
		return out
	}
	// 预算连地板都给不齐：只能平分，并在调用方那边提示"机器太小，别开这么多版本"
	if totalMB < floorMB*int64(n) {
		each := totalMB / int64(n)
		for i, p := range pools {
			out[i] = phpPoolShare{Name: p.Name, Sites: p.Sites, BudgetMB: each}
		}
		return out
	}

	// 每池先拿地板，剩下的按权重分；权重 = 挂站数，但至少算 1 个站
	rest := totalMB - floorMB*int64(n)
	weights := make([]int64, n)
	var sumW int64
	for i, p := range pools {
		w := p.Sites
		if w < 1 {
			w = 1
		}
		weights[i] = w
		sumW += w
	}
	given := int64(0)
	remainders := make([]int64, n)
	for i := range pools {
		exact := rest * weights[i]
		share := exact / sumW
		remainders[i] = exact % sumW
		out[i] = phpPoolShare{Name: pools[i].Name, Sites: pools[i].Sites, BudgetMB: floorMB + share}
		given += share
	}
	// 整除剩下的零头按余数从大到小补，避免"分完少了 3MB"这种账不平
	left := rest - given
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		if remainders[order[a]] != remainders[order[b]] {
			return remainders[order[a]] > remainders[order[b]]
		}
		return pools[order[a]].Name < pools[order[b]].Name
	})
	for i := int64(0); i < left; i++ {
		out[order[i%int64(n)]].BudgetMB++
	}
	return out
}

// childrenFromBudget 是"这份预算能开几个进程"。
//
// perProcMB 必须是实测的每进程 RSS（取中位数），不是拍脑袋的 30M。给不出实测值时
// 调用方传 0，这里按 40M 兜底，并且这个兜底值偏大——宁可少开两个进程，也别在
// 真实机器上因为算多了直接 OOM。
func childrenFromBudget(budgetMB, perProcMB, minC, maxC int64) int64 {
	if budgetMB <= 0 {
		return 0
	}
	if perProcMB <= 0 {
		perProcMB = 40
	}
	if perProcMB < 20 {
		// 小于 20M 的"实测值"基本是把空进程也算进去了，不能信
		perProcMB = 20
	}
	n := budgetMB / perProcMB
	if minC < 1 {
		minC = 1
	}
	if maxC < minC {
		maxC = minC
	}
	return clampInt64(n, minC, maxC)
}

// fitIntoBudget 把用户手填的数塞回总预算里，超出时按固定顺序削。
//
// 削减顺序：应用 → PHP → 数据库。系统预留和余量不砍——砍了这两样，机器自己先出事，
// 而这种事故用户根本归不到"我多填了几个进程"上。削到地板还装不下，就如实说撑不住，
// 不假装成功（D-20261222-03 要的就是这个"明确的优先级"）。
func fitIntoBudget(want memBudget) (memBudget, []string) {
	b := want
	var notes []string
	sum := b.SystemMB + b.SpareMB + b.AppMB + b.PHPTotalMB + b.DBMB
	if b.TotalMB <= 0 || sum <= b.TotalMB {
		return b, notes
	}
	over := sum - b.TotalMB

	cut := func(field *int64, floor int64, name string) {
		if over <= 0 {
			return
		}
		can := *field - floor
		if can <= 0 {
			return
		}
		take := minInt64(can, over)
		*field -= take
		over -= take
		notes = append(notes, name+"削掉 "+mbText(take))
	}
	cut(&b.AppMB, 0, "应用预留")
	cut(&b.PHPTotalMB, budgetPHPFloorMB, "PHP")
	cut(&b.DBMB, budgetDBFloorMB, "数据库")
	if over > 0 {
		notes = append(notes, "削到地板还差 "+mbText(over)+"，这台机器装不下你填的数，得减站点或换机器")
	}
	return b, notes
}

// mbText 把 MB 写成人话。日志和页面都用它，免得一处 GB 一处 MB。
func mbText(mb int64) string {
	if mb < 0 {
		mb = 0
	}
	return humanSize(mb << 20)
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// ===== 原 capacity_plan.go 的文件头注释 =====
// 内存账接到页面上：把"这台机器该怎么分"算成一份能看懂的计划。
//
// 分两层：
//   - capacityPlan 是纯数据的计划（账 + 每个池分多少、能开几个进程）；
//   - phpBudgetPayload 把它翻译成前端吃的 map，顺带写上人话。
//
// 为什么不直接在 handler 里拼：这一层要能被单测钉住（每个池的进程数加起来不许超
// 过它的预算、池分完之后一分不剩），handler 只负责取数和回话。

// ===== 原 capacity_plan.go =====
// capacityPlan 是一台机器的容量计划，全部单位 MB。
type capacityPlan struct {
	TotalMB    int64
	Cores      int
	SystemMB   int64
	SpareMB    int64
	AppMB      int64
	PHPTotalMB int64
	DBMB       int64
	DBPoolMB   int64
	DBConns    int64
	// PerProcMB 是"每个 PHP 进程吃多少"用的值；Measured 为假表示是兜底估值，
	// 页面上要如实标出来，不能让用户以为这是实测的。
	PerProcMB int64
	Measured  bool
	// PerProcHow 是"这个每进程内存是怎么来的"一句话，由调用方给（实测中位数 / 按
	// 内存上限垫的 / 估的）。不能只靠 Measured 一个布尔：真机上常见的是"空载实测
	// 11M，但按上限一半垫到 64M"，这种既不是纯估也不是纯实测，含糊说成实测就是骗人。
	PerProcHow string
	Pools      []phpPoolShare
	Notes      []string
}

// poolDemandsFrom 把台账里的站点按 PHP 版本数成池需求。
//
// installed 是机器上装着的版本；站点引用了没装的版本也一并列出来——那种站现在打
// 不开，页面上要能看见它"占了预算却没干活"。
func poolDemandsFrom(sites []Site, installed []phpVersion) []phpPoolDemand {
	counts := map[string]int64{}
	for _, s := range sites {
		if s.PHPEnabled != 1 {
			continue
		}
		v := s.PHPVersion
		if v == "" {
			v = "未指定"
		}
		counts[v]++
	}
	seen := map[string]bool{}
	var out []phpPoolDemand
	for _, v := range installed {
		if seen[v.Version] {
			continue
		}
		seen[v.Version] = true
		out = append(out, phpPoolDemand{Name: v.Version, Sites: counts[v.Version]})
		delete(counts, v.Version)
	}
	// 剩下的：站点在用、但机器上没装（或版本号写错），按名字排一下，结果稳定
	rest := make([]string, 0, len(counts))
	for v := range counts {
		rest = append(rest, v)
	}
	sort.Strings(rest)
	for _, v := range rest {
		out = append(out, phpPoolDemand{Name: v, Sites: counts[v]})
	}
	if len(out) == 0 {
		// 一个 PHP 站都没有，也要给一个池的位置：不然页面上"PHP 合计"是一笔
		// 没有落处的钱，用户看不出这钱给谁了
		out = append(out, phpPoolDemand{Name: "无 PHP 站", Sites: 0})
	}
	return out
}

// buildCapacityPlan 算账 + 分池 + 每池能开几个进程。
//
// perProcMB / measured 由调用方给：有实测给实测中位数并置 measured，没实测给 0，
// 这里按兜底值走并在计划里标成"估的"。
func buildCapacityPlan(totalMB int64, cores int, perProcMB int64, measured bool, perProcHow string, demand []phpPoolDemand, hasApps bool) capacityPlan {
	p := capacityPlan{TotalMB: totalMB, Cores: cores, PerProcMB: perProcMB, Measured: measured, PerProcHow: perProcHow}
	b := splitMemoryBudget(totalMB, hasApps)
	p.SystemMB, p.SpareMB, p.AppMB = b.SystemMB, b.SpareMB, b.AppMB
	p.PHPTotalMB, p.DBMB = b.PHPTotalMB, b.DBMB
	p.Notes = append(p.Notes, b.Notes...)

	if cores < 1 {
		cores = 1
	}
	// 连接数用核数打底：每核 4 个、最少留 40（后台任务、监控、面板自己的连接都要占），
	// 最多 500（再多 buffer pool 就被连接开销吃穿了，得不偿失）
	p.DBConns = clampInt64(int64(cores)*4, 40, 500)
	p.DBPoolMB = dbBufferPoolMB(p.DBMB, p.DBConns, 8)
	if p.DBPoolMB < p.DBMB/2 {
		p.Notes = append(p.Notes, fmt.Sprintf("数据库 %s 里有 %s 是留给 %d 个连接的（每个按 8M 算），buffer pool 只剩 %s",
			mbText(p.DBMB), mbText(p.DBConns*8), p.DBConns, mbText(p.DBPoolMB)))
	} else {
		p.Notes = append(p.Notes, fmt.Sprintf("数据库 %s：buffer pool %s + %d 个连接各留 8M",
			mbText(p.DBMB), mbText(p.DBPoolMB), p.DBConns))
	}

	if perProcMB <= 0 {
		// 兜底值取 40M：比常见空闲值（12~20M）偏高，宁可少开两个也别把机器压死
		p.PerProcMB = 40
		p.Measured = false
	} else if perProcMB < 20 {
		p.PerProcMB = 20
		p.Notes = append(p.Notes, fmt.Sprintf("实测每个进程只有 %dM，低得不像真在跑网站（多半是空进程），按 20M 算", perProcMB))
	} else {
		p.PerProcMB = perProcMB
	}
	if p.PerProcHow == "" {
		if p.Measured {
			p.PerProcHow = "空载实测中位数"
		} else {
			p.PerProcHow = "估的（没有实测值，按偏大的值兜底）"
		}
	}

	shares := splitPHPBudget(b.PHPTotalMB, demand, budgetPoolFloorMB)
	for i := range shares {
		shares[i].Children = childrenFromBudget(shares[i].BudgetMB, p.PerProcMB, 2, 512)
	}
	p.Pools = shares
	return p
}

// poolShareOf 在计划里找某个 PHP 版本的池子。
// 找不到就返回 false——调用方要按"没有这份预算"处理，不能瞎套别的池。
func poolShareOf(pools []phpPoolShare, name string) (phpPoolShare, bool) {
	for _, p := range pools {
		if p.Name == name {
			return p, true
		}
	}
	return phpPoolShare{}, false
}

// phpBudgetPayload 把计划翻成前端用的结构，人话都写在这里。
func phpBudgetPayload(p capacityPlan) map[string]any {
	pools := make([]map[string]any, 0, len(p.Pools))
	var totalChildren int64
	for _, s := range p.Pools {
		pools = append(pools, map[string]any{
			"name":       s.Name,
			"sites":      s.Sites,
			"budget_mb":  s.BudgetMB,
			"children":   s.Children,
			"budget_str": mbText(s.BudgetMB),
			"note": fmt.Sprintf("%s 池：挂 %d 个站，分到 %s，每个进程按 %s 算，最多 %d 个",
				s.Name, s.Sites, mbText(s.BudgetMB), mbText(p.PerProcMB), s.Children),
		})
		totalChildren += s.Children
	}
	perProc := mbText(p.PerProcMB)
	perProcNote := p.PerProcHow
	return map[string]any{
		"total_mb":     p.TotalMB,
		"total_str":    mbText(p.TotalMB),
		"cores":        p.Cores,
		"system_mb":    p.SystemMB,
		"system_str":   mbText(p.SystemMB),
		"spare_mb":     p.SpareMB,
		"spare_str":    mbText(p.SpareMB),
		"app_mb":       p.AppMB,
		"app_str":      mbText(p.AppMB),
		"php_mb":       p.PHPTotalMB,
		"php_str":      mbText(p.PHPTotalMB),
		"db_mb":        p.DBMB,
		"db_str":       mbText(p.DBMB),
		"db_pool_mb":   p.DBPoolMB,
		"db_pool_str":  mbText(p.DBPoolMB),
		"db_conns":     p.DBConns,
		"per_proc_mb":  p.PerProcMB,
		"per_proc":     perProc,
		"measured":     p.Measured,
		"per_proc_how": perProcNote,
		"pools":        pools,
		"children":     totalChildren,
		"notes":        p.Notes,
	}
}

// capacityPreview 是"模拟一台机器"：填总内存和核数，看会怎么配、为什么。
//
// 只算不回写，不读本机、不碰配置。存在的理由是：手上没有 32 核 64G 的机器，而
// 用户要买/要迁的时候必须能先看见结果。
func apiCapacityPreview(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	totalGB := intValOf(m["total_gb"])
	totalMB := intValOf(m["total_mb"])
	if totalGB > 0 {
		totalMB = totalGB * 1024
	}
	if totalMB <= 0 {
		failCode(w, codeBadParam, "填一个总内存（GB），比如 16")
		return
	}
	if totalMB > 4*1024*1024 {
		failCode(w, codeBadParam, "这个数太大了（上限 4TB），先确认单位是 GB 不是 MB")
		return
	}
	cores := intValOf(m["cores"])
	if cores <= 0 {
		// 没填核数就按"内存够大、核也够"的常规配比估：每 4G 一个核，最少 2、最多 64。
		// 核数只影响连接数和 nginx worker，不影响 PHP 进程数，估错一点不致命。
		cores = int(totalMB / 4096)
		if cores < 2 {
			cores = 2
		}
		if cores > 64 {
			cores = 64
		}
	}
	sites := intValOf(m["sites"])
	if sites < 0 || sites == -999 {
		sites = 0
	}
	if sites > 5000 {
		failCode(w, codeBadParam, "站数填得太多了（上限 5000）")
		return
	}

	// 模拟用的池结构：把站数平摊到机器上真装着的 PHP 版本上；一个版本都没装，
	// 就给一个占位池，免得"PHP 合计"这笔钱没有落处。
	var demand []phpPoolDemand
	versions := scanPHPVersions()
	if len(versions) == 0 {
		demand = []phpPoolDemand{{Name: "PHP", Sites: int64(sites)}}
	} else {
		per := int64(0)
		if sites > 0 {
			per = int64(sites) / int64(len(versions))
		}
		for _, v := range versions {
			demand = append(demand, phpPoolDemand{Name: v.Version, Sites: per})
		}
	}
	plan := buildCapacityPlan(int64(totalMB), cores, 0, false, "", demand, false)
	out := phpBudgetPayload(plan)
	out["simulated"] = true
	out["sites"] = sites
	var kids int64
	for _, s := range plan.Pools {
		kids += s.Children
	}
	okJSON(w, out, "按 "+mbText(int64(totalMB))+" 和 "+itoa(cores)+" 核核算完了：这台机器最多开 "+
		itoa(int(kids))+" 个 PHP 进程（分 "+itoa(len(plan.Pools))+" 个池）")
}
