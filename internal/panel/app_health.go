package panel

// 应用体检：不只看端口在不在听，还要看它到底回不回话、连不连得上库。
//
// 为什么必须加（用户点出来的）：巡检原来只探 TCP。程序活着、端口开着，
// 但每个请求都 500——面板全绿，客户看到的是白屏或"服务器内部错误"。
// 站点那边早就有体检了，应用这边一直没有，等于报喜不报忧。
//
// 判据刻意分得细：
//   - 连不上端口：程序没在跑（现在这条巡检已经报了，这里再说一次，给人一条路走到底）
//   - 连上了但 HTTP 不通：端口让别的东西占着，或者它根本不是 HTTP 服务
//   - 5xx：程序在跑、但自己一直在报错——这是最坑的一种，看上去什么都好
//   - 4xx / 3xx / 2xx：算活着。4xx 不代表坏了（访问的文件不存在、要登录，都是 4xx）
//
// 请求走 127.0.0.1 + Host 头带应用域名：跟访客经 nginx 进来时后端看到的东西尽量一致。
// 有些框架按 Host 拼绝对地址、按 Host 判断站点，不带 Host 会拿到 400，误判成"程序坏了"。

import (
	"context"
	"crypto/tls"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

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
