package panel

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// 数据库有两种走法，用环境变量 SANYI_DB_MODE 切：
//
//	cli    —— 调 mariadb 命令行（默认，和历史上完全一样）
//	driver —— 进程内直连 unix socket，省掉对客户端二进制的依赖，结果是结构化的
//
// 只有**查询**走驱动。建库、改密码、导入导出这些照旧走命令行，原因是硬性的：
// MySQL 协议默认不允许一次发多条语句，而建库要连着 CREATE DATABASE / CREATE USER /
// GRANT 三条；导入 .sql 文件本身也离不开命令行。所以 driver 是"读的快捷方式"，
// 不是"把命令行整个替换掉"。
const (
	dbModeCLI    = "cli"
	dbModeDriver = "driver"
	dbModeEnv    = "SANYI_DB_MODE"
)

var (
	dbModeWarnOnce   sync.Once
	dbDriverWarnOnce sync.Once
	dbConnMu         sync.Mutex
	dbConn           *sql.DB
	dbConnErr        error
	dbConnErrAt      time.Time
)

// dbMode 读环境变量。写错了不猜，按 cli 走，并且只提示一次。
func dbMode() string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(dbModeEnv)))
	switch raw {
	case dbModeDriver:
		return dbModeDriver
	case "", dbModeCLI:
		return dbModeCLI
	default:
		dbModeWarnOnce.Do(func() {
			log.Printf("[db] %s=%q 不认识，按 cli 处理（可选值：cli / driver）", dbModeEnv, raw) // #nosec G706 -- raw 已用 %q 转义，换行之类不会污染日志格式
		})
		return dbModeCLI
	}
}

// 常见的 socket 位置。不同发行版不一样，Debian 系在 /run/mysqld，
// RHEL 系（含 OpenCloudOS）在 /var/lib/mysql，MariaDB 自己有时放 /run/mariadb。
var dbSockCandidates = []string{
	"/run/mysqld/mysqld.sock",
	"/var/lib/mysql/mysql.sock",
	"/run/mariadb/mariadb.sock",
	"/tmp/mysql.sock",
}

// dbFindSocket 先按常见位置找，找不到再读配置文件里的 socket 指令。
func dbFindSocket() string {
	for _, p := range dbSockCandidates {
		if st, err := os.Stat(p); err == nil && st.Mode()&os.ModeSocket != 0 {
			return p
		}
	}
	for _, cfg := range []string{"/etc/my.cnf", "/etc/mysql/my.cnf", "/etc/my.cnf.d/server.cnf"} {
		if p := socketFromIni(cfg); p != "" {
			if st, err := os.Stat(p); err == nil && st.Mode()&os.ModeSocket != 0 {
				return p
			}
		}
	}
	return ""
}

// socketFromIni 从 ini 里抠 socket= 那一行。只认第一个，够用。
func socketFromIni(path string) string {
	b, err := os.ReadFile(path) // #nosec G304,G703 -- 数据库配置文件路径由程序内部按驱动名拼出
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		low := strings.ToLower(line)
		if !strings.HasPrefix(low, "socket") {
			continue
		}
		if i := strings.Index(line, "="); i > 0 {
			return strings.TrimSpace(line[i+1:])
		}
	}
	return ""
}

// dbDriverDB 懒连接。root 走 unix socket 免密，和命令行那套是同一个身份。
//
// 连不上不缓存死：面板可能先起来、数据库后装好（应用商店里一键装），
// 那时候要能自己恢复，所以失败只记一个 30 秒退避，过了还重试。
func dbDriverDB() (*sql.DB, error) {
	dbConnMu.Lock()
	defer dbConnMu.Unlock()
	if dbConn != nil {
		return dbConn, nil
	}
	if !dbConnErrAt.IsZero() && time.Since(dbConnErrAt) < 30*time.Second {
		return nil, dbConnErr
	}

	sock := dbFindSocket()
	if sock == "" {
		dbConnErr, dbConnErrAt = fmt.Errorf("没找到 MySQL socket 文件"), time.Now()
		return nil, dbConnErr
	}
	dsn := "root@unix(" + sock + ")/?timeout=5s&readTimeout=20s&writeTimeout=20s&interpolateParams=true&charset=utf8mb4"
	c, err := sql.Open("mysql", dsn)
	if err != nil {
		dbConnErr, dbConnErrAt = err, time.Now()
		return nil, err
	}
	c.SetMaxOpenConns(4)
	c.SetMaxIdleConns(2)
	c.SetConnMaxLifetime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.PingContext(ctx); err != nil {
		c.Close()
		dbConnErr, dbConnErrAt = fmt.Errorf("连不上 socket %s：%v", sock, err), time.Now()
		return nil, dbConnErr
	}
	dbConn, dbConnErr, dbConnErrAt = c, nil, time.Time{}
	return c, nil
}

// dbResetConn 丢掉现有连接。数据库重启、被卸载重装之后靠它重新连，
// 不然一条死连接会让 driver 模式一直报错。
func dbResetConn() {
	dbConnMu.Lock()
	defer dbConnMu.Unlock()
	if dbConn != nil {
		dbConn.Close()
		dbConn = nil
	}
	// 退避期内必须有错误值，否则调用方会拿到 (nil, nil) 去用，直接空指针
	dbConnErr, dbConnErrAt = fmt.Errorf("数据库连接刚重置过，30 秒内先走命令行"), time.Now()
}

// dbQueryRows 跑一条只读 SQL，返回按行拆好的字段。
// driver 模式下只要出任何岔子（比如某些发行版把 root 改成 unix_socket 认证，
// 驱动不认这个插件），就地退回命令行，保证功能不因为一个开关而挂掉。
func dbQueryRows(query string, timeout time.Duration) ([][]string, error) {
	if dbMode() == dbModeDriver {
		rows, err := dbQueryDriver(query, timeout)
		if err == nil {
			return rows, nil
		}
		dbDriverWarnOnce.Do(func() {
			log.Printf("[db] driver 模式不可用，本次起改走命令行：%v", err)
		})
	}
	return dbQueryCLI(query, timeout)
}

func dbQueryCLI(query string, timeout time.Duration) ([][]string, error) {
	if !hasBin("mariadb") {
		return nil, fmt.Errorf("没装 mariadb 客户端")
	}
	out, code, err := runRoot("mariadb", []string{"-N", "-B", "-e", query}, timeout)
	if err != nil || code != 0 {
		// 客户端自己的报错（socket 在哪、账号认不认、SQL 哪一行错）全在 out 里。
		// 只回一句「退出码 1」等于让人去猜，日志和页面都留一句原话才有得查。
		why := dbErrSnippet(out)
		if why == "" {
			if err != nil {
				return nil, fmt.Errorf("执行 SQL 失败：%v", err)
			}
			return nil, fmt.Errorf("执行 SQL 失败：退出码 %d", code)
		}
		log.Printf("[db] mariadb 客户端报错（code=%d）：%s", code, why) // #nosec G706 -- 内容是 mariadb 客户端的报错原文，只进面板日志
		return nil, fmt.Errorf("执行 SQL 失败：%s", why)
	}
	return parseTSVRows(out), nil
}

// dbErrSnippet 从 mariadb 客户端的输出里摘一句能看的话：
// 优先最后一行 ERROR，没有就退到最后一个非空行；太长就截断。
// 客户端把报错打到 stderr、正常结果打到 stdout，runArgs 两个都收进同一个缓冲，
// 所以这里只能按行挑，不能整段回给用户。
func dbErrSnippet(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if strings.Contains(l, "ERROR") {
			return clipRunes(l, 200)
		}
		if last == "" {
			last = l
		}
	}
	return clipRunes(last, 200)
}

// parseTSVRows 解析 mariadb -N -B 的输出：行用 \n，字段用 \t，空值显示 NULL。
func parseTSVRows(out string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		rows = append(rows, strings.Split(line, "\t"))
	}
	return rows
}

func dbQueryDriver(query string, timeout time.Duration) ([][]string, error) {
	db, err := dbDriverDB()
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rs, err := db.QueryContext(ctx, query) // #nosec G701 -- SQL 全由面板代码构造；外部片段先过 validDbIdent / sqlIdent / sqlEscape
	if err != nil {
		// 连接级错误（数据库重启过、socket 换了）靠这次重置在 30 秒后退避重连
		dbResetConn()
		return nil, err
	}
	defer rs.Close()

	cols, err := rs.Columns()
	if err != nil {
		return nil, err
	}
	var rows [][]string
	for rs.Next() {
		raw := make([]sql.RawBytes, len(cols))
		dest := make([]any, len(cols))
		for i := range raw {
			dest[i] = &raw[i]
		}
		if err := rs.Scan(dest...); err != nil {
			return nil, err
		}
		row := make([]string, len(cols))
		for i, v := range raw {
			if v == nil {
				// 和命令行保持一致：空值给 "NULL"，调用方不用分两套判断
				row[i] = "NULL"
			} else {
				row[i] = string(v)
			}
		}
		rows = append(rows, row)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

// runDBCheck 是 `sanyi-panel db-check` 的实现：一句话说清现在什么情况、能不能切。
func runDBCheck(args []string) int {
	fmt.Println("三亿控云 · 数据库连接自检")
	fmt.Println()

	mode := dbMode()
	envRaw := strings.TrimSpace(os.Getenv(dbModeEnv))
	if envRaw == "" {
		fmt.Printf("[i] 当前模式：cli（%s 没设，默认就是命令行）\n", dbModeEnv)
	} else {
		fmt.Printf("[i] 当前模式：%s（%s=%s）\n", mode, dbModeEnv, envRaw)
	}
	fmt.Println()

	hasClient := hasBin("mariadb")
	if hasClient {
		v, _, _ := runRoot("mariadb", []string{"--version"}, 10*time.Second)
		v = strings.TrimSpace(strings.SplitN(v, "\n", 2)[0])
		fmt.Printf("[OK] mariadb 客户端：有（%s）\n", v)
	} else {
		fmt.Println("[X] mariadb 客户端：没有（cli 模式必须有它）")
	}

	hasServer := hasBin("mariadbd")
	if hasServer {
		fmt.Println("[OK] mariadbd 服务端：已安装")
	} else {
		fmt.Println("[X] mariadbd 服务端：没装")
	}

	sock := dbFindSocket()
	if sock != "" {
		fmt.Printf("[OK] socket 文件：%s\n", sock)
	} else {
		fmt.Println("[X] socket 文件：常见位置都没找到")
	}
	fmt.Println()

	// 两条路各试一次，都如实报告
	cliOK := false
	if hasClient {
		if _, err := dbQueryCLI("SELECT 1;", 15*time.Second); err == nil {
			cliOK = true
			fmt.Println("[OK] 命令行能连上（root 走 socket 免密）")
		} else {
			fmt.Printf("[X] 命令行连不上：%v\n", err)
		}
	} else {
		fmt.Println("[!] 命令行这条路跳过：没有客户端")
	}

	drvOK := false
	var drvErr error
	if sock != "" {
		if _, err := dbQueryDriver("SELECT 1;", 10*time.Second); err == nil {
			drvOK = true
			fmt.Println("[OK] 驱动能连上（进程内直连 socket）")
		} else {
			drvErr = err
			fmt.Printf("[X] 驱动连不上：%v\n", err)
		}
	} else {
		drvErr = fmt.Errorf("没有 socket 文件")
		fmt.Println("[!] 驱动这条路跳过：没有 socket 文件")
	}
	fmt.Println()

	switch {
	case drvOK && cliOK:
		fmt.Println("结论：两条路都通。建议保持默认 cli（行为最稳），需要时再把 SANYI_DB_MODE 设成 driver。")
	case drvOK && !cliOK:
		fmt.Printf("结论：只有驱动能用。请设 %s=driver，否则数据库页面用不了。\n", dbModeEnv)
	case !drvOK && cliOK:
		fmt.Printf("结论：驱动用不了（%v），命令行正常，保持默认 cli 就行，不用改。\n", drvErr)
	default:
		fmt.Println("结论：两条都不通。先确认 MariaDB 装好并且服务在跑（面板「应用商店」里可以一键装）。")
		return ecSelf
	}
	return 0
}
