// 外部数据库：库在别的机器上（云数据库、另一台服务器），面板只做四件事——
// 记住它、连一下试试、列出来、忘了它。建库、删库、备份、改密码一概不碰。
//
// 这条界线必须划死。删站时顺手把云上的库删了，或者把别人的库导进本机回收站，
// 都不是"功能没做好"，是事故。所以下面每个写操作先问一句 d.External。
package panel

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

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
