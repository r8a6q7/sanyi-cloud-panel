package panel

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// ===== 原 database_manage.go =====
// 手动建库的标识符白名单：小写字母开头，只含小写字母、数字、下划线，3-32 位。
// 库名/账号过了这个白名单才能进 SQL，从根上杜绝反引号和单引号注入。
var dbIdentRe = regexp.MustCompile(`^[a-z][a-z0-9_]{2,31}$`)

func validDbIdent(s string) bool {
	return dbIdentRe.MatchString(s)
}

// sqlEscape 转义字符串里的单引号：SQL 标准写法是把单引号双写（两个单引号）。
// 这样即便密码允许特殊字符，也不会破坏 SQL 结构。
// sqlEscape 把密码放进 SQL 单引号字面量。反斜杠必须先处理：
// MySQL 默认把 \ 当转义符，只转义单引号的话 "x\'; ..." 仍能把引号闭合掉。
func sqlEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	return strings.ReplaceAll(s, "'", "''")
}

// mariadbReady 判断数据库连得上。cli 模式要求 mariadb 命令在；
// driver 模式不依赖那个命令，所以不查 hasBin。
func mariadbReady() bool {
	if dbMode() == dbModeCLI && !hasBin("mariadb") {
		return false
	}
	_, err := dbQueryRows("SELECT 1;", 15*time.Second)
	return err == nil
}

// ensureMariaDBOnly 只装 MariaDB（不拖 PHP / wp-cli），并确保它在跑。
func ensureMariaDBOnly() error {
	if !hasBin("mariadb") || !hasBin("mariadbd") {
		// 别写死 apt：腾讯云/阿里云的国产系统镜像（OpenCloudOS、TencentOS、Anolis）是 dnf 系，
		// 在那里跑 apt-get 只会得到一句 command not found，用户以为这个按钮坏了。
		pm := detectPkgManager()
		if pm == "" {
			return fmt.Errorf("认不出这台机器的系统（apt / dnf / yum 都没有），装不了 MariaDB")
		}
		if failed := pkgInstallEach(10*time.Minute, webStackPackages(pm, true, false)); len(failed) > 0 || !hasBin("mariadb") {
			return fmt.Errorf("MariaDB 没装上。装不上的包：%s", strings.Join(failed, "、"))
		}
	}
	// 装完先把耳朵收回来：发行版默认让数据库监听 0.0.0.0，
	// 安全组哪天被放行 3306，这台机器上所有库（每个站的 WordPress 库）就对着公网开门。
	if changed, err := hardenMariaDBBind(); err == nil && changed {
		runCmdTimeout("systemctl restart mariadb || systemctl restart mysql", time.Minute)
	}
	return ensureMariaDBRunning()
}

// mariadbBindConfCandidates 各发行版里真正会被读到的配置文件，按可能性排序。
// 只改到"存在且被加载"的那一个，别到处乱写。
var mariadbBindConfCandidates = []string{
	"/etc/my.cnf.d/mariadb-server.cnf",
	"/etc/my.cnf.d/server.cnf",
	"/etc/mysql/mariadb.conf.d/50-server.cnf",
	"/etc/mysql/my.cnf",
	"/etc/my.cnf",
}

// hardenMariaDBBind 把 MariaDB 改成只监听本机，返回是否有改动（改了要重启才生效）。
// 为什么不靠安全组：安全组是用户手里能改的东西，一旦有人为了"远程连一下数据库"
// 把 3306 放行，整台机器所有库就暴露了。数据库本来只该给本机的 PHP 用。
func hardenMariaDBBind() (bool, error) {
	for _, cnf := range mariadbBindConfCandidates {
		if st, err := os.Stat(cnf); err != nil || st.IsDir() {
			continue
		}
		return hardenMariaDBBindAt(cnf)
	}
	return false, fmt.Errorf("没找到 MariaDB 的配置文件")
}

// hardenMariaDBBindAt 针对某个配置文件收口，单独摘出来是为了能测。
// 规则：已经有 127.0.0.1 就不动；有 0.0.0.0 就换掉；没有就插到 [mysqld] 后面；
// 连 [mysqld] 都没有就把整个段追加到文件尾。
func hardenMariaDBBindAt(path string) (bool, error) {
	// #nosec G304 -- path 只来自 mariadbBindConfCandidates 里写死的几个系统路径（测试里传临时文件）
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	text := string(raw)
	lines := strings.Split(text, "\n")

	inMysqld := false
	mysqldAt := -1
	changed := false
	out := make([]string, 0, len(lines)+2)
	for _, ln := range lines {
		trim := strings.TrimSpace(ln)
		low := strings.ToLower(trim)
		if strings.HasPrefix(low, "[") {
			inMysqld = low == "[mysqld]" || low == "[mariadb]"
			if inMysqld && mysqldAt < 0 {
				mysqldAt = len(out)
			}
			out = append(out, ln)
			continue
		}
		if inMysqld && strings.HasPrefix(strings.ReplaceAll(low, " ", ""), "bind-address") {
			if strings.Contains(low, "127.0.0.1") {
				return false, nil // 已经是本机监听，什么都不用做
			}
			out = append(out, "bind-address=127.0.0.1")
			changed = true
			continue
		}
		out = append(out, ln)
	}
	if !changed {
		if mysqldAt < 0 {
			out = append(out, "", "[mysqld]", "bind-address=127.0.0.1")
		} else {
			out = append(out[:mysqldAt+1], append([]string{"bind-address=127.0.0.1"}, out[mysqldAt+1:]...)...)
		}
	}
	newText := strings.Join(out, "\n")
	if newText == text {
		return false, nil
	}
	// 留一份原件：改坏了用户能自己退回去，不会"数据库再也起不来、还不知道为什么"
	_ = os.WriteFile(path+".sanyi.bak", raw, 0o644)                    // #nosec G703 -- 同上，path 是写死的系统配置路径
	if err := os.WriteFile(path, []byte(newText), 0o644); err != nil { // #nosec G703 -- 同上，path 是写死的系统配置路径
		return false, err
	}
	return true, nil
}

// realDatabaseNames 拉真实库列表，用来核对台账与实际是否一致。
func realDatabaseNames() (map[string]bool, error) {
	rows, err := dbQueryRows("SHOW DATABASES;", 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("读不到真实库列表")
	}
	set := map[string]bool{}
	for _, r := range rows {
		if len(r) > 0 && strings.TrimSpace(r[0]) != "" {
			set[strings.TrimSpace(r[0])] = true
		}
	}
	return set, nil
}

// realDatabaseSize 查单个库的真实大小（MB），查不到返回空串。
func realDatabaseSize(name string) string {
	if !validDbIdent(name) {
		return ""
	}
	q := fmt.Sprintf(
		"SELECT ROUND(SUM(data_length+index_length)/1048576,2) FROM information_schema.TABLES WHERE table_schema='%s';",
		sqlEscape(name))
	rows, err := dbQueryRows(q, 15*time.Second)
	if err != nil || len(rows) == 0 || len(rows[0]) == 0 {
		return ""
	}
	v := strings.TrimSpace(rows[0][0])
	if v == "" || v == "NULL" {
		return "0.00"
	}
	return v
}

// createDatabaseInput 手动建库的入参。
type createDatabaseInput struct {
	Name     string
	Account  string
	Password string
	Remark   string
	// SiteName 绑到哪个网站。绑了之后，备份这个站会自动带上这个库。
	// 允许为空：只想建个独立的库不行吗，行。
	SiteName string
}

// createDatabaseManual 真建库：建库 + 建独立用户 + 只授权本库 + 只允许本机连。
// 任何一步失败都不写台账，避免“看着有、其实没有”。
func createDatabaseManual(in createDatabaseInput) (*Database, error) {
	name := strings.TrimSpace(in.Name)
	if !validDbIdent(name) {
		return nil, fmt.Errorf("库名不合法：3-32 位，小写字母开头，只能含小写字母、数字、下划线")
	}
	account := strings.TrimSpace(in.Account)
	if account == "" {
		account = name
	}
	if !validDbIdent(account) {
		return nil, fmt.Errorf("账号名不合法：3-32 位，小写字母开头，只能含小写字母、数字、下划线")
	}
	password := strings.TrimSpace(in.Password)
	if password == "" {
		password = randomPassword(24)
	}
	if len(password) < 8 || len(password) > 64 {
		return nil, fmt.Errorf("密码长度要在 8-64 位之间；留空则自动生成 24 位强密码")
	}

	// 先确认环境，没装就装
	if err := ensureMariaDBOnly(); err != nil {
		return nil, err
	}

	// 重名检查（真实库 + 台账）
	real, err := realDatabaseNames()
	if err != nil {
		return nil, err
	}
	if real[name] {
		return nil, fmt.Errorf("数据库 %s 已经存在，换个名字", name)
	}
	for _, d := range db.Dbs {
		if d.Name == name {
			return nil, fmt.Errorf("台账里已经有 %s 了", name)
		}
	}

	escPass := sqlEscape(password)
	stmts := []string{
		fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;", name),
		fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'localhost' IDENTIFIED BY '%s';", account, escPass),
		fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s';", account, escPass),
		fmt.Sprintf("GRANT ALL PRIVILEGES ON `%s`.* TO '%s'@'localhost';", name, account),
		"FLUSH PRIVILEGES;",
	}
	for i, sql := range stmts {
		// SQL 从标准输入喂进去：命令行参数会出现在 ps 里，密码不能走参数。
		if _, code, err := runRootStdinText("mariadb", []string{"--default-character-set", "utf8mb4"},
			sql, acmeOtherTimeout); err != nil || code != 0 {
			// 不回显整条 SQL：里面有明文密码，回显会漏进响应、日志和浏览器历史。
			return nil, fmt.Errorf("建库没成功（第 %d 步），请检查数据库服务是否正常", i+1)
		}
	}

	rec := &Database{
		Name: name, DbType: "MariaDB", Charset: "utf8mb4",
		Account: account, Password: password, Host: "localhost",
		Size: "0.00", Remark: strings.TrimSpace(in.Remark), CreatedAt: now(),
	}
	// 站点名要真存在才记，防止前端传个错名字，备份时对着空气找库
	if sn := strings.TrimSpace(in.SiteName); sn != "" {
		for _, st := range db.Sites {
			if st.Name == sn {
				rec.SiteName = sn
				break
			}
		}
	}
	rec.ID = db.next("databases")
	db.Dbs = append(db.Dbs, *rec)
	db.save()
	return rec, nil
}

// wpDbPasswordRe 匹配 wp-config.php 里 DB_PASSWORD 那一行（单双引号都认）。
var wpDbPasswordRe = regexp.MustCompile(`(?m)(define\(\s*['"]DB_PASSWORD['"]\s*,\s*)(['"])(?:[^'"\\]|\\.)*(['"])(\s*\)\s*;)`)

// syncWordPressDBPassword 把新密码写回站点里的 wp-config.php，改之前先把原文件备份。
//
// 为什么非得写：库密码一改，WordPress 下一秒就连不上库，整站白屏报"数据库连接错误"，
// 而面板只说"密码已改好"。新手根本不知道 wp-config.php 是什么、在哪、改哪一行。
// 找不到 wp-config.php 不算错——可能这个库还没接站，或者站不是 WordPress。
func syncWordPressDBPassword(root, dbName, newPass string) ([]string, error) {
	if strings.TrimSpace(root) == "" {
		return nil, nil
	}
	// 两处都可能放着真在用的配置（有的站根目录一份、public 子目录一份）。
	// 以前找到第一份就停，另一份留在旧密码，站点照样白屏——两处都改。
	var done []string
	cands := []string{
		filepath.Join(root, "wp-config.php"),
		filepath.Join(root, "public", "wp-config.php"),
	}
	for _, p := range cands {
		raw, err := os.ReadFile(p) // #nosec G304 -- 路径由台账里的站点根目录拼出
		if err != nil {
			continue
		}
		txt := string(raw)
		// 库名对不上就不动：同一台机器上可能放着好几套配置，改错一处就是另一站白屏。
		if strings.TrimSpace(dbName) != "" && !strings.Contains(txt, dbName) {
			continue
		}
		if !wpDbPasswordRe.MatchString(txt) {
			continue
		}
		// 密码里可能有反斜杠和单引号，写进 PHP 单引号字符串要先转义，否则语法就炸了。
		// 顺序不能反：先把反斜杠补成两个，再补单引号，不然会把刚补的反斜杠又转义一遍。
		esc := strings.ReplaceAll(newPass, `\`, `\\`)
		esc = strings.ReplaceAll(esc, `'`, `\'`)
		replaced := wpDbPasswordRe.ReplaceAllStringFunc(txt, func(m string) string {
			sub := wpDbPasswordRe.FindStringSubmatch(m)
			if len(sub) < 5 {
				return m
			}
			return sub[1] + "'" + esc + "'" + sub[4]
		})
		bak := p + ".sanyi-bak-" + time.Now().Format("20060102-150405")
		if err := os.WriteFile(bak, raw, 0o600); err != nil { // #nosec G304,G703 -- 路径由台账里的站点根目录拼出，文件名固定
			return done, fmt.Errorf("旧配置备份不出来，为防写坏，这次没动它")
		}
		if err := os.WriteFile(p, []byte(replaced), 0o600); err != nil { // #nosec G304,G703 -- 路径由台账里的站点根目录拼出，文件名固定
			return done, fmt.Errorf("配置文件写不进去")
		}
		done = append(done, p)
	}
	return done, nil
}

// changeDatabasePassword 改某个库账号的密码，并同步台账。
// 返回的 note 是给用户看的补充说明（比如"已经同步写进网站的配置文件"），没内容就是空串。
func changeDatabasePassword(id int, newPass string) (string, error) {
	newPass = strings.TrimSpace(newPass)
	if len(newPass) < 8 || len(newPass) > 64 {
		return "", fmt.Errorf("新密码长度要在 8-64 位之间")
	}
	idx := -1
	for i := range db.Dbs {
		if db.Dbs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", fmt.Errorf("数据库不存在")
	}
	rec := db.Dbs[idx]
	// 外部库的密码在人家那台机器上改，面板改不了——我这边没有那台机器的 root，
	// 就算有也不该伸手。让用户去云控制台改，改完回来重登记一次。
	if rec.External {
		return "", fmt.Errorf("这是外部数据库，密码得到那台机器上（或云控制台）改。改完把这条记录删掉，重新连一次就行")
	}
	if !mariadbReady() {
		return "", fmt.Errorf("MariaDB 连不上，先确认它在运行")
	}
	sql := fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s'; FLUSH PRIVILEGES;",
		rec.Account, sqlEscape(newPass))
	// 同样走标准输入，密码别进命令行参数。
	if _, code, err := runRootStdinText("mariadb", nil, sql, acmeOtherTimeout); err != nil || code != 0 {
		return "", fmt.Errorf("密码没改成功")
	}
	db.Dbs[idx].Password = newPass
	db.save()

	// 有站绑着这个库，就把新密码同步写进它的 wp-config.php，
	// 不然 WordPress 立刻白屏，用户还得理解"数据库密码"和"配置文件"的关系。
	var notes []string
	for _, s := range db.Sites {
		if strings.TrimSpace(rec.SiteName) == "" || s.Name != rec.SiteName {
			continue
		}
		paths, err := syncWordPressDBPassword(siteDocRoot(s), rec.Name, newPass)
		if err != nil {
			notes = append(notes, "网站「"+s.Name+"」的配置文件没能自动改（"+err.Error()+"），需要手动把新密码填进 wp-config.php")
		} else if len(paths) > 0 {
			notes = append(notes, "网站「"+s.Name+"」的配置文件已同步成新密码（"+strings.Join(paths, "、")+"），旧文件备份在同目录 *.sanyi-bak-*")
		}
	}
	return strings.Join(notes, "；"), nil
}

// ---------- HTTP handler ----------

// apiDatabasesCreate 手动建库。
func apiDatabasesCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	rec, err := createDatabaseManual(createDatabaseInput{
		Name:     strVal(m, "name"),
		Account:  strVal(m, "account"),
		Password: strVal(m, "password"),
		Remark:   strVal(m, "remark"),
		SiteName: strVal(m, "site_name"),
	})
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "新建数据库", rec.Name)
	okJSON(w, map[string]any{"id": rec.ID, "name": rec.Name, "account": rec.Account}, "数据库已建好")
}

// apiDatabasesUpdate 只改「绑哪个网站」和备注。
// 库名改不了（改了 WordPress 配置全废），密码有单独入口。
// 绑定关系是备份自动带库的依据，必须能改，不然建错了只能删库重建。
func apiDatabasesUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	for i := range db.Dbs {
		if db.Dbs[i].ID != id {
			continue
		}
		if _, ok := m["site_name"]; ok {
			sn := strings.TrimSpace(strVal(m, "site_name"))
			bound := ""
			for _, st := range db.Sites {
				if st.Name == sn {
					bound = sn
					break
				}
			}
			if sn != "" && bound == "" {
				failJSON(w, "没找到这个网站，刷新页面重新选", 1)
				return
			}
			db.Dbs[i].SiteName = bound
		}
		if _, ok := m["remark"]; ok {
			db.Dbs[i].Remark = strings.TrimSpace(strVal(m, "remark"))
		}
		db.save()
		db.logOp(sessionOf(r).Username, "更新数据库", db.Dbs[i].Name)
		okJSON(w, nil, "已更新")
		return
	}
	failJSON(w, "没有这个库", 1)
}

// apiDatabasesPassword 改库密码。
func apiDatabasesPassword(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	note, err := changeDatabasePassword(id, strVal(m, "password"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "改数据库密码", itoa(id))
	msg := "密码已改好"
	if note != "" {
		msg += "。" + note
	}
	okJSON(w, nil, msg)
}

// recreateDatabaseFromRecord 台账里记着这个库、机器上却已经没有它了（客户手删过、
// 或者换了台机器恢复），按台账原来的账号密码重建一个空库，好让备份的数据灌回去。
//
// 不走 createDatabaseManual：那个函数见到同名就拒，是防用户手填重名用的；
// 这里重名的正是它自己，必须放行。台账不改一个字段——库还是那个库，只是外壳重建。
// 调用方可能已在 storeGuard 写锁里，所以这里不 save。
func recreateDatabaseFromRecord(rec Database) error {
	// 这两个名字是要直接拼进 SQL 的。正常建的库自己就守 validDbIdent 这条规则，
	// 走到这里过不去的只有“台账被手改过 / 从别处搬来的老台账”那几种情况。
	// 拼 SQL 前的最后一道自己挡：宁可这次重建失败，也不让一个带反引号的库名
	// 把语句截断成两条。放在查服务前面——名字不规矩，连服务都不用碰。
	if !validDbIdent(rec.Name) {
		return fmt.Errorf("这个库的名字不寻常（%s），不敢拿它拼 SQL，请检查台账", rec.Name)
	}
	account := strings.TrimSpace(rec.Account)
	if account != "" && !validDbIdent(account) {
		return fmt.Errorf("这个库的账号名不寻常（%s），不敢拿它拼 SQL，请检查台账", account)
	}
	if err := ensureMariaDBOnly(); err != nil {
		return err
	}
	stmts := []string{
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;", rec.Name),
	}
	// 老台账里可能没记账号（早期手工加的库），没账号就只建库，不碰用户
	if account != "" {
		escPass := sqlEscape(rec.Password)
		stmts = append(stmts,
			fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'localhost' IDENTIFIED BY '%s';", account, escPass),
			fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s';", account, escPass),
			fmt.Sprintf("GRANT ALL PRIVILEGES ON `%s`.* TO '%s'@'localhost';", rec.Name, account),
			"FLUSH PRIVILEGES;",
		)
	}
	for i, sql := range stmts {
		if _, code, err := runRootStdinText("mariadb", []string{"--default-character-set", "utf8mb4"},
			sql, acmeOtherTimeout); err != nil || code != 0 {
			return fmt.Errorf("建库没成功（第 %d 步），请检查数据库服务是否正常", i+1)
		}
	}
	return nil
}

// ===== 原 database_external.go 的文件头注释 =====
// 外部数据库：库在别的机器上（云数据库、另一台服务器），面板只做四件事——
// 记住它、连一下试试、列出来、忘了它。建库、删库、备份、改密码一概不碰。
//
// 这条界线必须划死。删站时顺手把云上的库删了，或者把别人的库导进本机回收站，
// 都不是"功能没做好"，是事故。所以下面每个写操作先问一句 d.External。

// ===== 原 database_external.go =====
// dbAddrOf 把台账里的地址拼成驱动认的 host:port。
// 用 net.JoinHostPort 而不是直接拼冒号：IPv6 得带方括号，拼错了报的错没人看得懂。
func dbAddrOf(d Database) string {
	port := d.Port
	if port <= 0 {
		port = 3306
	}
	return net.JoinHostPort(strings.TrimSpace(d.Host), strconv.Itoa(port))
}

// externalDSN 用驱动自带的 Config 拼连接串，不手写字符串。
// 手拼的话密码里一个 @ 或 / 就能把整串拆散，用户只会看到"连不上"，永远查不出来。
func externalDSN(d Database) string {
	c := mysql.NewConfig()
	c.User = d.Account
	c.Passwd = d.Password
	c.Net = "tcp"
	c.Addr = dbAddrOf(d)
	c.DBName = d.Name
	c.Timeout = 8 * time.Second
	c.ReadTimeout = 10 * time.Second
	c.WriteTimeout = 10 * time.Second
	c.AllowNativePasswords = true
	c.Params = map[string]string{"charset": "utf8mb4"}
	return c.FormatDSN()
}

// friendlyDBErr 把驱动的报错翻成用户能照着做的事。
// 原样抛出去的话，用户看到的是一串 i/o timeout、Access denied for user，
// 除了"坏了"什么也读不出来。
func friendlyDBErr(err error) string {
	if err == nil {
		return ""
	}
	// 先按驱动给的错误码分。MySQL 里"密码不对"和"这个账号对这个库没权限"
	// 都报 access denied，光看文字会把 1044 说成密码错，害用户一直去改密码。
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1045:
			return "账号或密码不对"
		case 1044:
			return "库名写错了，或者这个账号没有这个库的权限"
		case 1049:
			return "对方机器上没有这个库，先在那里把库建好"
		case 1130:
			return "对方没把这台服务器的 IP 加进允许名单（白名单）"
		case 1040:
			return "对方数据库连接数满了，等一会儿或去那边调大上限"
		case 2002, 2003, 2005:
			return "对方这个端口没开门。要么数据库没在跑，要么防火墙/安全组没放行"
		}
	}
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "connection refused"):
		return "对方这个端口没开门。要么数据库没在跑，要么防火墙/安全组没放行"
	case strings.Contains(s, "unknown database"):
		return "对方机器上没有这个库，先在那里把库建好"
	case strings.Contains(s, "access denied"):
		return "账号或密码不对"
	case strings.Contains(s, "is not allowed to connect"):
		return "对方没把这台服务器的 IP 加进允许名单（白名单）"
	case strings.Contains(s, "context deadline exceeded"), strings.Contains(s, "i/o timeout"),
		strings.Contains(s, "timeout"):
		return "连不上，超时了。检查地址填得对不对、对方防火墙有没有放行这台服务器"
	case strings.Contains(s, "no such host"), strings.Contains(s, "server misbehaving"):
		return "这个地址解析不出来，检查有没有写错"
	case strings.Contains(s, "connection reset"):
		return "连上了又被对方掐断，多半是对方的加密要求或白名单"
	}
	return err.Error()
}

// pingExternalDB 真连一次并跑一句 SELECT 1。
// 只证明"能连、能查"，绝不在人家的库里建表建库。
func pingExternalDB(d Database) error {
	conn, err := sql.Open("mysql", externalDSN(d))
	if err != nil {
		return fmt.Errorf("地址写法不对：%s", friendlyDBErr(err))
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	conn.SetConnMaxLifetime(time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := conn.PingContext(ctx); err != nil {
		return fmt.Errorf("%s", friendlyDBErr(err))
	}
	var one int
	if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("连上了但查不动：%s", friendlyDBErr(err))
	}
	return nil
}

// validDbHost 只放域名和 IPv4。IPv6 单独支持要处理方括号，眼下没这个需求，
// 与其放进来半懂不懂，不如直接说清"先填域名或 IPv4"。
func validDbHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '-'
		if !ok {
			return false
		}
	}
	if strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.HasPrefix(h, "-") {
		return false
	}
	return true
}

// validExternalIdent 外部库的库名/账号名：不挑大小写（有些云库允许大写和横线），
// 但不能含引号、反引号、分号、空格——这些东西进了 SQL 就是注入。
func validExternalIdent(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '$'
		if !ok {
			return false
		}
	}
	return true
}

// ---------- HTTP ----------

// apiDatabasesExternalCreate 登记一个外部库。连得上才记，连不上当场说原因。
func apiDatabasesExternalCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	host := strings.TrimSpace(strVal(m, "host"))
	port := intFromAny(m["port"], 3306)
	name := strings.TrimSpace(strVal(m, "name"))
	account := strings.TrimSpace(strVal(m, "account"))
	password := strVal(m, "password")
	remark := strings.TrimSpace(strVal(m, "remark"))

	if !validDbHost(host) {
		failJSON(w, "地址只能填域名或 IPv4（比如 db.example.com 或 10.0.0.8），不要带 http:// 和端口号", 1)
		return
	}
	if port < 1 || port > 65535 {
		failJSON(w, "端口要在 1-65535 之间，MySQL 默认 3306", 1)
		return
	}
	if !validExternalIdent(name) {
		failJSON(w, "库名不对：最长 64 位，只能有字母、数字、下划线、横线、$", 1)
		return
	}
	if !validExternalIdent(account) {
		failJSON(w, "账号名不对：最长 64 位，只能有字母、数字、下划线、横线、$", 1)
		return
	}
	for _, d := range db.Dbs {
		if d.External && strings.EqualFold(d.Host, host) && d.Port == port && d.Name == name {
			failJSON(w, "这个库已经登记过了，不用再连一遍", 1)
			return
		}
	}

	rec := Database{
		Name: name, DbType: "外部数据库", Charset: "utf8mb4",
		Account: account, Password: password, Host: host, Port: port,
		Size: "—", Remark: remark, CreatedAt: now(), External: true,
	}
	if err := pingExternalDB(rec); err != nil {
		failJSON(w, "没连上："+err.Error(), 1)
		return
	}
	rec.ID = db.next("databases")
	db.Dbs = append(db.Dbs, rec)
	db.save()
	db.logOp(sessionOf(r).Username, "登记外部数据库", host+"/"+name)
	okJSON(w, map[string]any{"id": rec.ID, "name": rec.Name},
		"连上了，已经记下来。这个库的建、删、备份面板都不管，需要的时候去那台机器上操作")
}

// apiDatabasesExternalTest 再连一次，看它还通不通（对方改密码、关端口都会走到这儿）。
func apiDatabasesExternalTest(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for _, d := range db.Dbs {
		if d.ID != id {
			continue
		}
		if !d.External {
			failJSON(w, "这是本机上的库，不用这么测", 1)
			return
		}
		start := time.Now()
		if err := pingExternalDB(d); err != nil {
			failJSON(w, "没连上："+err.Error(), 1)
			return
		}
		// 局域网里 1 毫秒都不到，直接报 0 会让人以为没真连。
		ms := time.Since(start).Milliseconds()
		if ms < 1 {
			ms = 1
		}
		okJSON(w, map[string]any{"ms": ms}, "通的，连上了")
		return
	}
	failJSON(w, "没有这个库", 1)
}
