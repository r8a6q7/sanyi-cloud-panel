package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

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

// mariadbReady 判断 mariadb 命令存在且能连上（root 走 unix_socket 免密）。
func mariadbReady() bool {
	if !hasBin("mariadb") {
		return false
	}
	_, code, err := runRoot("mariadb", []string{"-N", "-B", "-e", "SELECT 1;"}, 15*time.Second)
	return err == nil && code == 0
}

// ensureMariaDBOnly 只装 MariaDB（不拖 PHP / wp-cli），并确保它在跑。
func ensureMariaDBOnly() error {
	if !hasBin("mariadb") || !hasBin("mariadbd") {
		cmd := "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq " + mariadbPackages
		if out := runCmdTimeout(cmd, 10*time.Minute); !hasBin("mariadb") {
			return fmt.Errorf("MariaDB 没装成功：%s", out)
		}
	}
	return ensureMariaDBRunning()
}

// realDatabaseNames 拉真实库列表，用来核对台账与实际是否一致。
func realDatabaseNames() (map[string]bool, error) {
	out, code, err := runRoot("mariadb", []string{"-N", "-B", "-e", "SHOW DATABASES;"}, 15*time.Second)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("读不到真实库列表")
	}
	set := map[string]bool{}
	for _, n := range strings.Split(strings.TrimSpace(out), "\n") {
		if n = strings.TrimSpace(n); n != "" {
			set[n] = true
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
	out, code, err := runRoot("mariadb", []string{"-N", "-B", "-e", q}, 15*time.Second)
	if err != nil || code != 0 {
		return ""
	}
	v := strings.TrimSpace(out)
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

// changeDatabasePassword 改某个库账号的密码，并同步台账。
func changeDatabasePassword(id int, newPass string) error {
	newPass = strings.TrimSpace(newPass)
	if len(newPass) < 8 || len(newPass) > 64 {
		return fmt.Errorf("新密码长度要在 8-64 位之间")
	}
	idx := -1
	for i := range db.Dbs {
		if db.Dbs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("数据库不存在")
	}
	rec := db.Dbs[idx]
	if !mariadbReady() {
		return fmt.Errorf("MariaDB 连不上，先确认它在运行")
	}
	sql := fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s'; FLUSH PRIVILEGES;",
		rec.Account, sqlEscape(newPass))
	// 同样走标准输入，密码别进命令行参数。
	if _, code, err := runRootStdinText("mariadb", nil, sql, acmeOtherTimeout); err != nil || code != 0 {
		return fmt.Errorf("密码没改成功")
	}
	db.Dbs[idx].Password = newPass
	db.save()
	return nil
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
	if err := changeDatabasePassword(id, strVal(m, "password")); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "改数据库密码", itoa(id))
	okJSON(w, nil, "密码已改好")
}
