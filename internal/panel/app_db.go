package panel

// 应用连数据库：面板知道库的账号密码，就顺手把连接参数写成文件放进程序目录，
// 不让用户每部署一次手抄一遍。
//
// 为什么写文件而不是只在页面上显示：
//   - 程序真正能用的形态是环境变量/配置文件。页面上显示，用户还得打开编辑器贴一遍，
//     那就是把「抄一遍」从数据库页搬到了应用页，没解决任何问题。
//   - 文件放在程序目录里，程序自己的启动脚本 `set -a; . ./sanyi-db.env` 就能读到，
//     换机器、重新部署、换密码，重写一次文件就都对了。
//
// 密码在文件里、权限 600、属主是跑这个程序的那个账号：
// 面板管的程序用专用账号，读得到、别人读不到；用户自己跑的程序归 root。
// 接口一律不回密码原文——要看密码去服务器上看文件，或者去「数据库」页。

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 文件固定叫这个名，程序侧、文档侧、备份说明都按它对齐。
const appDbEnvFile = "sanyi-db.env"

// appDbRecord 按库名在台账里找那条记录。找不到返回 nil。
func appDbRecord(name string) *Database {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	for i := range db.Dbs {
		if db.Dbs[i].Name == name {
			rec := db.Dbs[i]
			return &rec
		}
	}
	return nil
}

// appDbIsExternal 这条应用连的是不是别人机器上的库。
func appDbIsExternal(a App) bool {
	rec := appDbRecord(a.Db)
	return rec != nil && rec.External
}

// appDbEnvPath 这份参数文件放在哪儿：程序目录里。
// 程序目录的算法和应用备份、恢复用的是同一个（appDir），不另起一套。
func appDbEnvPath(a App) string {
	return filepath.Join(appDir(a), appDbEnvFile)
}

// appDbEnvText 拼出文件内容。
// 只放程序真正要用的六样，不加花活：以后要加东西，老程序读不认识的变量也没危险，
// 但没必要现在就塞。
func appDbEnvText(rec Database) string {
	host := "127.0.0.1"
	port := 3306
	if rec.External {
		host = strings.TrimSpace(rec.Host)
		if rec.Port > 0 {
			port = rec.Port
		}
	}
	var b strings.Builder
	b.WriteString("# 三亿控云面板生成：这个应用连数据库要用的参数。\n")
	b.WriteString("# 库的密码改了、或者换了库，回面板点一下「重写连接参数」就行，别手改这个文件。\n")
	b.WriteString("# 用法（shell）：set -a; . ./" + appDbEnvFile + "; set +a\n")
	b.WriteString("DB_HOST=" + host + "\n")
	b.WriteString("DB_PORT=" + strconv.Itoa(port) + "\n")
	b.WriteString("DB_NAME=" + rec.Name + "\n")
	b.WriteString("DB_USER=" + rec.Account + "\n")
	b.WriteString("DB_PASS=" + rec.Password + "\n")
	return b.String()
}

// writeAppEnv 把参数文件写进程序目录，权限 600。
// 目录不存在就先建：用户常常是先挂应用、再把程序包传上来，这时候目录还没建。
func writeAppEnv(a App) (string, error) {
	rec := appDbRecord(a.Db)
	if rec == nil {
		return "", fmt.Errorf("台账里找不到库「%s」的记录", strings.TrimSpace(a.Db))
	}
	dir := appDir(a)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("程序目录建不出来：%v", err)
	}
	p := appDbEnvPath(a)
	// #nosec G306 -- 里面是数据库密码，600 是故意的，别改成 644
	if err := os.WriteFile(p, []byte(appDbEnvText(*rec)), 0o600); err != nil {
		return "", fmt.Errorf("连接参数没写进去：%v", err)
	}
	_ = os.Chmod(p, 0o600)
	// 面板管的程序用专用账号跑，文件得让它读得到；用户自己跑的就留 root。
	// 这一步失败不算致命：文件已经在了，读不到会在体检里报出来。
	if a.Run == appSvcRunService {
		if u, err := sisoLookup(appSvcUserName(a.Name)); err == nil && u != nil {
			if uid, e1 := strconv.Atoi(u.Uid); e1 == nil {
				if gid, e2 := strconv.Atoi(u.Gid); e2 == nil {
					_ = os.Chown(p, uid, gid)
				}
			}
		}
	}
	return p, nil
}

// appDbPayload 给页面看的连接参数：不回密码。
func appDbPayload(a App) map[string]any {
	out := map[string]any{
		"db":   strings.TrimSpace(a.Db),
		"file": appDbEnvPath(a),
	}
	rec := appDbRecord(a.Db)
	if rec == nil {
		return out
	}
	host := "127.0.0.1"
	port := 3306
	if rec.External {
		host = strings.TrimSpace(rec.Host)
		if rec.Port > 0 {
			port = rec.Port
		}
	}
	out["host"] = host
	out["port"] = port
	out["name"] = rec.Name
	out["user"] = rec.Account
	out["external"] = rec.External
	// 文件在不在，页面要说实话：台账挂着库、文件被删了，程序读不到参数会起不来
	if st, err := os.Stat(appDbEnvPath(a)); err == nil && st.Mode().IsRegular() {
		out["file_exists"] = true
	} else {
		out["file_exists"] = false
	}
	return out
}

// apiAppDbEnv 看这条应用连的库和参数文件在哪。密码不出去。
func apiAppDbEnv(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	okJSON(w, appDbPayload(a), "ok")
}

// apiAppDbRewrite 按台账重写一份参数文件（库密码改过、或者文件被删了）。
func apiAppDbRewrite(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(a.Db) == "" {
		failJSON(w, "这条应用还没连库，先在「改」里挑一个库", 1)
		return
	}
	p, err := writeAppEnv(a)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "重写应用连接参数", "应用 "+a.Name+" ← 库 "+a.Db)
	okJSON(w, appDbPayload(a), "写好了："+p+"。程序里 set -a; . ./"+appDbEnvFile+"; set +a 就能读到")
}

// mysqlConnConfig 按台账记录拼一份连接配置：本机库走 socket（快，也不受 bind-address
// 影响），外部库走 TCP。沿用站点体检那套判断，不另立一套算法。
func mysqlConnConfig(rec Database) *mysql.Config {
	c := mysql.NewConfig()
	c.User = rec.Account
	c.Passwd = rec.Password
	c.DBName = rec.Name
	c.Timeout = 3 * time.Second
	c.ReadTimeout = 5 * time.Second
	c.AllowNativePasswords = true
	if rec.External {
		c.Net = "tcp"
		c.Addr = dbAddrOf(rec)
		return c
	}
	if sock := dbFindSocket(); sock != "" {
		c.Net = "unix"
		c.Addr = sock
	} else {
		c.Net = "tcp"
		c.Addr = net.JoinHostPort("127.0.0.1", "3306")
	}
	return c
}
