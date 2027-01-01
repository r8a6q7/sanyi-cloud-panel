package panel

import (
	"context"
	"crypto/tls"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// ===== 原 app_health.go =====
// appHTTPTimeout 走 HTTP 比 TCP 连一下慢，给宽点，但仍然要有上限。
const appHTTPTimeout = 5 * time.Second

// AppHealth 一条应用的体检报告，形状跟站点体检对齐，前端可以照着渲染。
type AppHealth struct {
	AppID   int            `json:"app_id"`
	App     string         `json:"app"`
	Level   string         `json:"level"`
	Summary string         `json:"summary"`
	Items   []WPHealthItem `json:"items"`
	Checked string         `json:"checked_at"`
}

// appHealthAnswer 到后端发一次真实请求，看它回什么。
// 返回（状态码，错误）。错误非空表示请求根本没走完。
func appHealthAnswer(a App) (int, error) {
	host, port, err := net.SplitHostPort(a.Target)
	if err != nil {
		return 0, fmt.Errorf("后端地址看不懂：%s", a.Target)
	}
	path := a.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// 挂路径的应用（/api）探的就是那个路径：探 / 可能压根没路由，回 404 会误导人
	url := "http://" + net.JoinHostPort(host, port) + path
	client := &http.Client{
		Timeout: appHTTPTimeout,
		Transport: &http.Transport{
			DialContext:       (&net.Dialer{Timeout: appProbeTimeout}).DialContext,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- 只连本机回环，证书校验没有意义
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}
	// Host 头按应用域名来，跟访客从 nginx 进来时一致；没域名（理论上不会）就用地址
	if d := strings.TrimSpace(a.Domain); d != "" {
		req.Host = d
	}
	req.Header.Set("User-Agent", "SanyiPanel-AppHealth/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	// 把响应体读掉再关，不然连接会挂在那儿等超时
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32*1024))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// healthAppAnswer 后端到底回不回话。这是这次补的核心一条。
func healthAppAnswer(a App) WPHealthItem {
	it := WPHealthItem{Key: "answer", Label: "后端回不回话", Page: "/hosting"}
	if !appTargetUp(a.Target) {
		it.Status = healthBad
		it.Detail = "本机 " + a.Target + " 连不上：程序没在跑，或者它只听别的地址。访客打开会看到 502。"
		it.Fix = "把程序起起来。面板管着的去点「启动」，自己跑的要自己起。"
		return it
	}
	code, err := appHealthAnswer(a)
	if err != nil {
		// 端口通、HTTP 不通：常见是端口被别的程序占了，或者它是个非 HTTP 服务（Redis、gRPC）
		it.Status = healthBad
		it.Detail = "端口 " + a.Target + " 有东西在听，但它不回 HTTP（" + plainErr(err) + "）。" +
			"要么这个端口被别的程序占了，要么你的程序不是 HTTP 服务。"
		it.Fix = "确认这个端口上是你的程序；不是的话改端口，或者把占着它的程序挪开。"
		return it
	}
	switch {
	case code >= 500:
		it.Status = healthBad
		it.Detail = fmt.Sprintf("程序在跑，但请求返回 %d——它自己一直在报错。访客看到的是「服务器内部错误」，不是打不开。", code)
		it.Fix = "去看程序日志（面板管着的点「看日志」），多半是库连不上、缺环境变量、或者代码里抛了异常。"
	case code >= 400:
		it.Status = healthWarn
		it.Detail = fmt.Sprintf("返回 %d。4xx 一般是「你要的东西不存在」或者「要登录」，不代表程序坏了。", code)
		it.Fix = "如果访客本来就该看到这个页面，不用管；如果应该出内容，检查路径和权限。"
	default:
		it.Status = healthOK
		it.Detail = fmt.Sprintf("返回 %d，程序在自己出页面。", code)
	}
	return it
}

// healthAppProcess 谁来管这个进程、现在什么状态。
func healthAppProcess(a App) WPHealthItem {
	it := WPHealthItem{Key: "process", Label: "进程谁管、活着没", Page: "/hosting"}
	if a.Run != appSvcRunService {
		it.Status = healthWarn
		it.Detail = "进程由你自己起，面板不碰它——重启机器之后它不会自己回来。"
		it.Fix = "想让面板管着（开机自启、崩了自动拉起、能看日志），点「改」换成「让面板管着」。"
		return it
	}
	st := appSvcReadState(a.Name)
	if !st.UnitFound {
		it.Status = healthBad
		it.Detail = "台账说面板管着它，机器上却找不到这个服务（" + appSvcUnitName(a.Name) + "）。"
		it.Fix = "点「改」保存一次，让面板把服务重新装回来。"
		return it
	}
	switch {
	case st.Active == "failed":
		it.Status = healthBad
		it.Detail = "服务启动失败，systemd 已经放弃它了。"
		it.Fix = "点「看日志」找原因；命令写错、工作目录不对、端口被占，都会这样。"
	case st.Sub == "running":
		it.Status = healthOK
		it.Detail = fmt.Sprintf("运行中，进程 %d，占 %d MB。", st.PID, st.MemMB)
		if st.Restarts > 0 {
			it.Detail += fmt.Sprintf("自己拉起过 %d 次——说明它崩过，只是被拉回来了。", st.Restarts)
			if st.Restarts >= 3 {
				it.Status = healthWarn
				it.Fix = "反复崩说明有稳定触发的原因，点「看日志」看每次崩之前的最后几行。"
			}
		}
	default:
		it.Status = healthWarn
		it.Detail = "服务在，但现在没在跑（" + st.Active + "）。"
		it.Fix = "点「启动」；起不来就点「看日志」。"
	}
	return it
}

// healthAppDb 挂的库还连不连得上，用这个应用自己的账号连——不是 root。
// root 连得上不代表程序账号能用；程序报"连不上库"时，这一项要能指到真正的原因。
func healthAppDb(a App) WPHealthItem {
	it := WPHealthItem{Key: "db", Label: "连的库通不通", Page: "/databases"}
	if strings.TrimSpace(a.Db) == "" {
		it.Status = healthOK
		it.Detail = "没挂库。不需要库的程序这样就行。"
		return it
	}
	rec := appDbRecord(a.Db)
	if rec == nil {
		it.Status = healthBad
		it.Detail = "台账里找不到库「" + a.Db + "」了（可能被删掉或者改名了）。"
		it.Fix = "去「数据库」看一眼；库没了就先恢复，再回来点「改」重新挑一次。"
		return it
	}
	// 参数文件丢了也是问题：程序按约定读这个文件，文件没有就读到空值
	if _, err := os.Stat(appDbEnvPath(a)); err != nil {
		it.Status = healthWarn
		it.Detail = "库的记录在，但程序目录里的 " + appDbEnvFile + " 不在了，程序读不到连接参数。"
		it.Fix = "点「重写连接参数」，面板会按台账重新生成。"
		return it
	}
	cfg := mysqlConnConfig(*rec)
	pool, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		it.Status = healthBad
		it.Detail = "连接参数有问题：" + err.Error()
		return it
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		it.Status = healthBad
		it.Detail = "用这个应用挂的账号连「" + rec.Name + "」失败：" + plainErr(err)
		it.Fix = "密码可能改过了：改完到「数据库」确认，再回来点「重写连接参数」。"
		return it
	}
	it.Status = healthOK
	if rec.External {
		it.Detail = "连的是外部库 " + dbAddrOf(*rec) + "，用这个应用的账号连得通。"
	} else {
		it.Detail = "用这个应用的账号连上了本机的「" + rec.Name + "」。"
	}
	return it
}

// healthAppConf 反代配置还在不在系统里。台账有、配置没了，访客直接 404。
func healthAppConf(a App) WPHealthItem {
	it := WPHealthItem{Key: "conf", Label: "反代配置在不在", Page: "/hosting"}
	want, err := renderAppConf(a)
	if err != nil {
		it.Status = healthBad
		it.Detail = "这条应用现在渲染不出配置：" + err.Error()
		it.Fix = "多半是域名跟别的站/应用撞了，或者端口写错了。点「改」看一眼。"
		return it
	}
	if !localMatches(systemNginxConf(appConfPrefix+a.Name), want) {
		it.Status = healthBad
		it.Detail = "系统里没有这条应用的反代配置（或者内容跟台账对不上），访客打这个域名会 404。"
		it.Fix = "点「重发配置」。还是不行就看「诊断」里的 nginx 检查。"
		return it
	}
	it.Status = healthOK
	it.Detail = "配置在系统里，内容跟台账一致。"
	return it
}

// appHealthReport 一条应用的四项体检 + 一句总结。
func appHealthReport(a App) AppHealth {
	items := []WPHealthItem{
		healthAppConf(a),
		healthAppAnswer(a),
		healthAppProcess(a),
		healthAppDb(a),
	}
	bad, warn := 0, 0
	for _, it := range items {
		if it.Status == healthBad {
			bad++
		} else if it.Status == healthWarn {
			warn++
		}
	}
	rep := AppHealth{AppID: a.ID, App: a.Name, Items: items, Checked: now()}
	switch {
	case bad > 0:
		rep.Level = healthBad
		rep.Summary = fmt.Sprintf("有 %d 项要处理，%d 项提醒", bad, warn)
	case warn > 0:
		rep.Level = healthWarn
		rep.Summary = fmt.Sprintf("能用，有 %d 项提醒", warn)
	default:
		rep.Level = healthOK
		rep.Summary = "四项都对：配置在、后端在回话、进程正常"
		if strings.TrimSpace(a.Db) != "" {
			rep.Summary += "、库连得上"
		}
	}
	return rep
}

// apiAppHealth 一条应用的体检接口。
func apiAppHealth(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	rep := appHealthReport(a)
	okJSON(w, rep, rep.Summary)
}

// ===== 原 app_db.go =====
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
