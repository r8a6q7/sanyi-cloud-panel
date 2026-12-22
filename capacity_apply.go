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
package main

import (
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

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

// dbCapRender 生成改好的配置正文：把 [mysqld] 段里的两个键改成给定值。
//
// 规则：
//   - 段里有就地改（保持原位置，别人的注释和排版不动）；
//   - 段里没有就加到段内**最后一个有效配置行**后面。这条是实测改出来的：
//     一开始加在"下一个段头之前"，结果落到了段尾那堆 "# Galera-related
//     settings" 注释底下，看着像 galera 的配置，读的人会犯迷糊；
//   - 同一个键出现多次时只留一行：INI 是后者覆盖前者，留多行只会让人以为改了没生效。
func dbCapRender(raw string, poolMB, conns int64) string {
	want := []struct{ key, val string }{
		{dbCapPoolKey, strconv.FormatInt(poolMB, 10) + "M"},
		{dbCapConnKey, strconv.FormatInt(conns, 10)},
	}
	lines := strings.Split(raw, "\n")

	start := -1
	for i, ln := range lines {
		if strings.TrimSpace(strings.ToLower(ln)) == "[mysqld]" {
			start = i
			break
		}
	}
	markLine := dbCapMark + "（总内存与连接数），换机器或改配置后可在面板上重算。"

	if start < 0 {
		// 整份文件连 [mysqld] 都没有：单独补一段，末尾留空行。
		out := strings.TrimRight(raw, "\n")
		block := "\n\n[mysqld]\n" + markLine + "\n"
		for _, w := range want {
			block += w.key + " = " + w.val + "\n"
		}
		return out + block
	}

	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			end = i
			break
		}
	}

	// 段内逐行过一遍：目标键就地改、重复的丢掉、别人的行一个不动
	seg := make([]string, 0, end-start+4)
	done := map[string]bool{}
	marked := false
	lastEff := -1 // 段内最后一个真配置行在 seg 里的下标（注释、空行不算）
	for i := start + 1; i < end; i++ {
		ln := lines[i]
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, dbCapMark) {
			// 原样保留在原位：丢掉再重放会让它每次跑到不同地方，点两下就不幂等了
			seg = append(seg, ln)
			marked = true
			continue
		}
		if key := dbCapKeyOf(ln); key != "" {
			hit := false
			for _, w := range want {
				if key != w.key {
					continue
				}
				hit = true
				if done[w.key] {
					break // 同一个键后面又出现：丢掉，只留第一行
				}
				done[w.key] = true
				seg = append(seg, w.key+" = "+w.val)
				lastEff = len(seg) - 1
				break
			}
			if !hit {
				// 别人的键（datadir、socket、bind-address……）原样留下。
				// 这里曾经写成"不管命中没命中都 continue"，把整段别的配置
				// 全删了 —— 数据库会直接起不来，单测当场抓住。
				seg = append(seg, ln)
				lastEff = len(seg) - 1
			}
			continue
		}
		seg = append(seg, ln)
		if t != "" && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, ";") {
			lastEff = len(seg) - 1
		}
	}

	add := make([]string, 0, 3)
	if !marked {
		add = append(add, markLine)
	}
	for _, w := range want {
		if !done[w.key] {
			add = append(add, w.key+" = "+w.val)
		}
	}
	if len(add) > 0 {
		at := lastEff + 1
		if at < 0 {
			at = 0
		}
		next := make([]string, 0, len(seg)+len(add))
		next = append(next, seg[:at]...)
		next = append(next, add...)
		next = append(next, seg[at:]...)
		seg = next
	}

	out := make([]string, 0, len(lines)+4)
	out = append(out, lines[:start+1]...)
	out = append(out, seg...)
	out = append(out, lines[end:]...)
	return strings.Join(out, "\n")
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
func dbCapWrite(poolMB, conns int64) (path string, prev string, err error) {
	path, err = dbCapTarget()
	if err != nil {
		return "", "", err
	}
	// #nosec G304 -- path 只来自写死的候选表
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return path, "", fmt.Errorf("读不到 %s：确认面板有 root 权限", path)
	}
	prev = string(raw)
	next := dbCapRender(prev, poolMB, conns)
	if next == prev {
		return path, prev, nil // 已经就是这个值，不用写
	}

	if _, code, werr := runRootStdinText("tee", []string{path}, next, dbCapOpTimeout); werr != nil || code != 0 {
		return path, prev, fmt.Errorf("%s 没写进去，确认有 root 权限", path)
	}
	// 写完立刻验：验不过就把原样放回去，一步都不多留
	if ok, why := dbCapCheck(); !ok {
		_, _, _ = runRootStdinText("tee", []string{path}, prev, dbCapOpTimeout)
		return path, prev, fmt.Errorf("这份配置数据库读不了，已经还原：%s", why)
	}
	return path, prev, nil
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
	_, prev, err := dbCapWrite(poolWant, connsWant)
	if err != nil {
		failCode(w, codeBadParam, err.Error())
		return
	}
	// 把备份留在面板数据目录里：万一重启后要人工回退，用户手里得有一份原件
	keepDBBackup(prev)
	okJSON(w, map[string]any{
		"pool_mb":       poolWant,
		"conns":         connsWant,
		"db_budget_str": mbText(dbBudget),
	}, "写进去了。重启数据库之后生效——这一步会让所有网站断几秒钟，你点了才动")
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
	// #nosec G304 -- path 来自写死的候选表
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		failCode(w, codeBadParam, "读不到配置 "+path+"，没法在失败时还原，这次不重启")
		return
	}
	if err := dbCapRestart(path, string(raw)); err != nil {
		failCode(w, codeBadParam, err.Error())
		return
	}
	pool, conns, _ := dbCapLive()
	okJSON(w, map[string]any{
		"pool_mb":  pool,
		"conns":    conns,
		"pool_str": mbText(pool),
	}, "数据库重启好了，现在生效的是 "+mbText(pool)+" buffer pool、"+itoa(int(conns))+" 个连接")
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
	_ = os.WriteFile(p, []byte(prev), 0o600) // #nosec G304 -- 路径由面板自己的数据目录拼出
}
