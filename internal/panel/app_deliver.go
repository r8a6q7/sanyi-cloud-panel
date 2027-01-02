package panel

// 应用能不能交给别人用（D-009 第二块：上线门槛清单）。
//
// 跟 appHealthReport（体检）的分工，别混：
//   - 体检回答"现在通不通"：后端回不回话、进程在不在跑、库连得上吗。红了就是故障，当场要处理。
//   - 这份清单回答"交给别人能不能撑住"：机器重启了还回来吗、半夜崩了有人拉吗、
//     出事了有日志吗、它能不能把整台机器的内存吃干。红了是隐患，现在能用，早晚出事。
//
// 七项全是只读：读服务文件、查账号在不在、看反代片段、跑一次 nginx -t。
// 不改系统、不重启服务，随时能点。

import (
	"net/http"
	"os"
	"strconv"
	"strings"
)

// AppDeliver 一条应用的交付清单。
type AppDeliver struct {
	AppID   int            `json:"app_id"`
	App     string         `json:"app"`
	Verdict string         `json:"verdict"` // ok / near / no
	Summary string         `json:"summary"`
	Items   []WPHealthItem `json:"items"`
	// Health 顺带把体检结果带上：交付看的是"以后"，但"现在"也得是好的。
	Health  *AppHealth `json:"health,omitempty"`
	Checked string     `json:"checked_at"`
}

// appDeliverFacts 这一遍看到的事实。
// 全部由外面查好了喂进来，纯判断部分不碰系统——测试才能把每一种情况都摆出来。
type appDeliverFacts struct {
	UnitText   string // 服务文件全文；没有就是空
	UnitFound  bool   // 服务文件在不在
	Enabled    bool   // systemd 里是不是 enabled
	ConfOK     bool   // 反代片段在系统里、且跟台账一致
	NginxOK    bool   // nginx -t 过没过
	NginxMsg   string // 没过时的原因
	UserExists bool   // 专用账号在系统里存不存在
}

// 三个查系统的出口做成变量，测试换掉就不用真读 /etc/systemd、真跑 nginx。
var (
	appDeliverUnitTextFn = func(name string) (string, bool) {
		// #nosec G304 -- 路径由单元名拼出，单元名在 appSvcUnitName 里限过字符集
		b, err := os.ReadFile(appSvcUnitPathFn(name))
		if err != nil {
			return "", false
		}
		return string(b), true
	}
	appDeliverStateFn = func(name string) appSvcState { return appSvcReadState(name) }
	appDeliverUserFn  = func(name string) bool {
		u, err := sisoLookup(appSvcUserName(name))
		return err == nil && u != nil
	}
	appDeliverConfFn = func(a App) bool {
		want, err := renderAppConf(a)
		if err != nil {
			return false
		}
		return localMatches(systemNginxConf(appConfPrefix+a.Name), want)
	}
	appDeliverNginxFn = func() (bool, string) {
		out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
		return judgeNginxConf(out, err == nil && code == 0)
	}
)

// unitValue 取服务文件里某个指令的值，取第一条。
// 只认行首的 `Key=`，不管段落：这份判断用到的键（User/Restart/StandardOutput/MemoryMax）
// 都只出现在 [Service] 段，跨段重名的可能性为零，不必写状态机。
func unitValue(text, key string) string {
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if v, ok := strings.CutPrefix(ln, key+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// unitWantsMultiUser 服务文件里写没写"开机要起"。
// 必须看在 [Install] 段里：写在 [Service] 段是无效的，systemd 不认，但文本里照样有这行字。
func unitWantsMultiUser(text string) bool {
	inInstall := false
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "[") && strings.HasSuffix(ln, "]") {
			inInstall = ln == "[Install]"
			continue
		}
		if inInstall && strings.HasPrefix(ln, "WantedBy=") {
			for _, t := range strings.Fields(strings.TrimPrefix(ln, "WantedBy=")) {
				if t == "multi-user.target" {
					return true
				}
			}
		}
	}
	return false
}

// parseMemoryMax 把 "512M" / "1G" 这类写法换成 MB。认不出返回 0（当没设）。
func parseMemoryMax(v string) int64 {
	v = strings.TrimSpace(v)
	mult := int64(1)
	switch {
	case strings.HasSuffix(v, "G"):
		mult, v = 1024, strings.TrimSuffix(v, "G")
	case strings.HasSuffix(v, "M"):
		v = strings.TrimSuffix(v, "M")
	case strings.HasSuffix(v, "K"):
		return 0 // K 级的限制只可能是几百 KB，等于没设
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0
	}
	return n * mult
}

// appDeliverNoUnit 这条应用根本没有可用的服务文件：手动起的，或者台账说有、机器上没有。
// 五件（自启/拉起/日志/账号/内存上限）全部落空，没必要列五条一样的红项，合成一条说清楚。
func appDeliverNoUnit(a App) WPHealthItem {
	it := WPHealthItem{Key: "managed", Label: "进程交给面板管着", Page: "/hosting"}
	if a.Run != appSvcRunService {
		it.Status = healthBad
		it.Detail = "这条应用的进程是你自己起的，面板不碰它：机器重启不会自己回来、崩了没人拉、" +
			"出事了没日志看，也没有独立账号和内存上限。这样交给别人用，第一晚就可能躺下。"
		it.Fix = "点「改」，把「谁来管程序」换成「让面板管着」——自启、崩了拉起、看日志、独立账号、内存上限这五件随之齐备。"
		return it
	}
	it.Status = healthBad
	it.Detail = "台账说面板管着它，机器上却找不到服务文件（" + appSvcUnitName(a.Name) + "）。" +
		"这台机器上它其实是没人管的状态，重启不会回来。"
	it.Fix = "点「改」保存一次，面板会按台账把服务重新装回来。"
	return it
}

// appDeliverAutostart 机器重启之后它自己回不回来。
func appDeliverAutostart(f appDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "autostart", Label: "机器重启后自己回来", Page: "/hosting"}
	switch {
	case !unitWantsMultiUser(f.UnitText):
		it.Status = healthBad
		it.Detail = "服务文件里没写「开机要起」（[Install] 段缺 WantedBy=multi-user.target）。" +
			"机器一重启，它就不会自己回来——面板上看着还在，域名打不开。"
		it.Fix = "点「改」保存一次，面板按标准写法把服务重装一遍。"
	case !f.Enabled:
		it.Status = healthWarn
		it.Detail = "服务写了开机要起，但 systemd 里现在是 disabled：重启之后照样不回来。"
		it.Fix = "点「启动」（面板会顺带设成启用）；不行就「改」保存一次。"
	default:
		it.Status = healthOK
		it.Detail = "已设成开机自启（systemd 里 enabled），机器重启会自己回来。"
	}
	return it
}

// appDeliverRestart 半夜崩了，有没有人把它拉起来。
func appDeliverRestart(f appDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "restart", Label: "崩了自己爬起来", Page: "/hosting"}
	v := unitValue(f.UnitText, "Restart")
	switch v {
	case "always", "on-failure", "on-abnormal", "on-abort":
		it.Status = healthOK
		it.Detail = "写了 Restart=" + v + "，崩了 systemd 会拉起来"
		if sec := unitValue(f.UnitText, "RestartSec"); sec != "" {
			it.Detail += "，隔 " + sec + " 秒"
		}
		it.Detail += "。"
	case "":
		it.Status = healthBad
		it.Detail = "服务文件里没写 Restart：程序崩了不会有人拉它，得等你发现。"
		it.Fix = "点「改」保存一次，面板会补上 Restart=always 和 RestartSec=3。"
	default:
		it.Status = healthWarn
		it.Detail = "写的是 Restart=" + v + "，大部分崩溃（例如被内存上限杀掉）不会被拉起。"
		it.Fix = "点「改」保存一次，换成 always。"
	}
	return it
}

// appDeliverLogs 出事了能不能看到日志。
func appDeliverLogs(f appDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "logs", Label: "出事能看日志", Page: "/hosting"}
	out := unitValue(f.UnitText, "StandardOutput")
	errOut := unitValue(f.UnitText, "StandardError")
	if strings.HasPrefix(out, "journal") || strings.HasPrefix(errOut, "journal") {
		it.Status = healthOK
		it.Detail = "输出进了系统日志（journal），面板上点「看日志」能直接看到最近的输出。"
		return it
	}
	it.Status = healthWarn
	it.Detail = "输出没进系统日志（StandardOutput=" + orDefault(out, "默认") + "），" +
		"面板上点「看日志」大概率是空的，程序为什么崩只能自己猜。"
	it.Fix = "点「改」保存一次，面板会把输出接进 journal。"
	return it
}

// appDeliverAccount 是不是用独立账号跑、是不是 root。
func appDeliverAccount(a App, f appDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "account", Label: "独立账号跑，不是 root", Page: "/hosting"}
	u := unitValue(f.UnitText, "User")
	want := appSvcUserName(a.Name)
	switch {
	case u == "" || u == "root":
		it.Status = healthBad
		it.Detail = "服务没指定运行账号（或者写的就是 root）：程序以最高权限在跑，" +
			"它一旦被攻破，整台机器都是别人的。这正是 D-010 要堵的口子。"
		it.Fix = "点「改」保存一次，面板会建一个 " + want + " 专用账号给它用。"
	case u != want:
		it.Status = healthWarn
		it.Detail = "服务用的账号是 " + u + "，不是面板给这条应用准备的 " + want + "。" +
			"能跑，但两条应用会共用同一个身份，互相能翻到对方的文件。"
		it.Fix = "点「改」保存一次，换回专用账号。"
	case !f.UserExists:
		it.Status = healthBad
		it.Detail = "服务文件里的账号 " + u + " 在这台机器上不存在，服务根本起不来（systemd 会直接拒绝）。"
		it.Fix = "点「改」保存一次，面板会把账号建回来。"
	default:
		it.Status = healthOK
		it.Detail = "以 " + u + " 这个专用账号在跑，账号在系统里，不是 root。"
	}
	return it
}

// appDeliverMemCap 内存有没有上限：没有上限的程序，一个内存泄漏能把整台机器拖死。
func appDeliverMemCap(f appDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "memcap", Label: "内存有上限", Page: "/hosting"}
	raw := unitValue(f.UnitText, "MemoryMax")
	mb := parseMemoryMax(raw)
	switch {
	case raw == "":
		it.Status = healthWarn
		it.Detail = "没设内存上限：它要吃多少给多少，真泄漏起来会把整台机器（连同面板）拖死。"
		it.Fix = "点「改」保存一次，面板会按内存账给它分一份上限。"
	case mb <= 0:
		it.Status = healthWarn
		it.Detail = "写了 MemoryMax=" + raw + "，但这个值读不出来或者小到没意义。"
		it.Fix = "点「改」保存一次，让面板重新算一份。"
	default:
		it.Status = healthOK
		it.Detail = "上限 " + strconv.FormatInt(mb, 10) + " MB，超过就被限住，不会拖死整台机器。"
	}
	return it
}

// appDeliverBind 后端只听本机回环，不直接对外。
func appDeliverBind(a App) WPHealthItem {
	it := WPHealthItem{Key: "bind", Label: "只听 127.0.0.1，不直接对外", Page: "/hosting"}
	if _, err := parseAppTarget(a.Target); err != nil {
		it.Status = healthBad
		it.Detail = "后端地址不合规：" + err.Error() + "。"
		it.Fix = "点「改」，把后端改成 127.0.0.1:端口。程序只听本机、由 nginx 转到它，访客才碰不到它。"
		return it
	}
	it.Status = healthOK
	it.Detail = "后端只在 127.0.0.1 上听，外面进不来，只有 nginx 能转给它。"
	return it
}

// appDeliverConf 访客从域名能不能进来：片段在不在、nginx 认不认。
func appDeliverConf(f appDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "conf", Label: "域名能进得来", Page: "/hosting"}
	switch {
	case !f.ConfOK:
		it.Status = healthBad
		it.Detail = "系统里没有这条应用的反代片段，或者内容跟台账对不上。访客打这个域名是 404。"
		it.Fix = "点「重发配置」；还是不行就看「诊断」里的 nginx 检查。"
	case !f.NginxOK:
		it.Status = healthBad
		it.Detail = "nginx 配置检查没过：" + orDefault(f.NginxMsg, "原因没拿到") + "。" +
			"这种时候 nginx 一重载就会失败，可能连别的站一起受影响。"
		it.Fix = "先在「诊断」里把 nginx 的问题修掉，再回来重发这条应用的配置。"
	default:
		it.Status = healthOK
		it.Detail = "反代片段在系统里、跟台账一致，nginx 配置检查也过。"
	}
	return it
}

// orDefault 空串给个兜底词，免得界面上出现"StandardOutput="这种断句。
func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// appDeliverItems 七项清单。没有可用服务文件时收成三条（一条说清五件事，加绑定、配置）。
func appDeliverItems(a App, f appDeliverFacts) []WPHealthItem {
	items := make([]WPHealthItem, 0, 7)
	if !f.UnitFound {
		items = append(items, appDeliverNoUnit(a))
	} else {
		items = append(items,
			appDeliverAutostart(f),
			appDeliverRestart(f),
			appDeliverLogs(f),
			appDeliverAccount(a, f),
			appDeliverMemCap(f),
		)
	}
	items = append(items, appDeliverBind(a), appDeliverConf(f))
	return items
}

// appDeliverFactsOf 把这一遍的事实查出来。
func appDeliverFactsOf(a App) appDeliverFacts {
	f := appDeliverFacts{}
	if a.Run == appSvcRunService {
		f.UnitText, f.UnitFound = appDeliverUnitTextFn(a.Name)
		if f.UnitFound {
			f.Enabled = appDeliverStateFn(a.Name).Enabled
			f.UserExists = appDeliverUserFn(a.Name)
		}
	}
	f.ConfOK = appDeliverConfFn(a)
	f.NginxOK, f.NginxMsg = appDeliverNginxFn()
	return f
}

// appDeliverReport 一条应用的交付清单 + 一句总结 + 顺带的体检结果。
func appDeliverReport(a App) AppDeliver {
	// 容器型是另一套"谁起进程"，判据完全不同（见 app_deliver_container.go）
	if a.Kind == appCtrKind {
		return appCtrDeliverReport(a)
	}
	f := appDeliverFactsOf(a)
	items := appDeliverItems(a, f)
	rep := AppDeliver{AppID: a.ID, App: a.Name, Items: items, Checked: now()}

	bad, warn := 0, 0
	for _, it := range items {
		switch it.Status {
		case healthBad:
			bad++
		case healthWarn:
			warn++
		}
	}
	switch {
	case bad > 0:
		rep.Verdict = "no"
	case warn > 0:
		rep.Verdict = "near"
	default:
		rep.Verdict = "ok"
	}

	// 没有服务文件的那种，缺的东西比"1 项"多得多，总结要按实话写，不能让数字骗人
	switch {
	case !f.UnitFound && a.Run != appSvcRunService:
		rep.Summary = "现在还不能交：程序是你自己起的。自启、崩了拉起、看日志、独立账号、内存上限这五件事一件都没做到，" +
			"先换成「让面板管着」。"
	case !f.UnitFound:
		rep.Summary = "现在还不能交：台账说面板管着，机器上找不到服务文件。先点「改」保存一次，把服务装回来。"
	case bad > 0 && warn > 0:
		rep.Summary = "还差 " + strconv.Itoa(bad) + " 项才能交（另有 " + strconv.Itoa(warn) + " 项提醒）"
	case bad > 0:
		rep.Summary = "还差 " + strconv.Itoa(bad) + " 项才能交"
	case warn > 0:
		rep.Summary = "能用，有 " + strconv.Itoa(warn) + " 项提醒，最好补上"
	default:
		rep.Summary = "七项都齐，能交给别人用了"
	}

	h := appHealthReport(a)
	rep.Health = &h
	return rep
}

// apiAppDeliver 交付清单接口。只读，随时能点。
func apiAppDeliver(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	rep := appDeliverReport(a)
	okJSON(w, rep, rep.Summary)
}
