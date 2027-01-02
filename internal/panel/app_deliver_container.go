package panel

// 容器型应用的交付清单：还是七项，关切跟原生程序一样（断了有人拉吗、
// 出事了看得到吗、会不会把整台机器吃干、外面能不能只从域名进来），
// 但判据必须换成 docker 那边能看到的真相。
//
// 不照搬原生程序那七条，是因为有一半在容器里根本不存在：
// 容器没有 systemd 单元、没有专用系统账号、也没有"程序目录"。
// 硬套会得到一条永远红的项，用户看两次就不看了。

import (
	"strconv"
	"strings"
)

// appCtrDeliverFacts 这一遍看到的事实。
type appCtrDeliverFacts struct {
	State      appCtrState
	ConfOK     bool
	NginxOK    bool
	NginxMsg   string
	ImageLocal bool
	LogText    string
}

var (
	appCtrDeliverInspectFn = appCtrInspect
	appCtrDeliverImageFn   = func(img string) bool {
		_, code, err := appCtrDocker([]string{"image", "inspect", img}, appCtrOpTimeout)
		return err == nil && code == 0
	}
	appCtrDeliverLogsFn = appCtrLogsText
)

// appCtrDeliverFactsOf 查这一遍的事实。反代的判断跟原生程序共用同一套。
func appCtrDeliverFactsOf(a App) appCtrDeliverFacts {
	f := appCtrDeliverFacts{}
	f.State = appCtrDeliverInspectFn(a.Name)
	if f.State.Exists {
		f.LogText = appCtrDeliverLogsFn(a.Name, 20)
	}
	f.ImageLocal = appCtrDeliverImageFn(a.Image)
	f.ConfOK = appDeliverConfFn(a)
	f.NginxOK, f.NginxMsg = appDeliverNginxFn()
	return f
}

// appCtrDeliverItems 纯判断，不碰系统。
func appCtrDeliverItems(a App, f appCtrDeliverFacts) []WPHealthItem {
	return []WPHealthItem{
		appCtrDeliverLive(a, f),
		appCtrDeliverRestart(f),
		appCtrDeliverLogs(f),
		appCtrDeliverMem(f),
		appCtrDeliverBind(f),
		appCtrDeliverConf(f),
		appCtrDeliverImage(a, f),
	}
}

func appCtrDeliverLive(a App, f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "live", Label: "容器在跑", Page: "/hosting"}
	switch {
	case !f.State.Exists:
		it.Status = healthBad
		it.Detail = "这台机器上找不到容器 " + appCtrName(a.Name) + "，访客现在看到的是 502。"
		it.Fix = "点「改」保存一次，面板会按台账把容器重新建出来。"
	case !f.State.Running:
		it.Status = healthBad
		it.Detail = "容器在，但停着（状态：" + orDefault(f.State.Status, "已停止") + "），访客现在看到的是 502。"
		it.Fix = "在这条应用上点「启动」；如果它一起来就退，点「看日志」看它说了什么。"
	default:
		it.Status = healthOK
		it.Detail = "容器在跑，端口 publish 在本机回环上。"
	}
	return it
}

func appCtrDeliverRestart(f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "restart", Label: "重启和崩了都能回来", Page: "/hosting"}
	pol := f.State.Restart
	switch pol {
	case "unless-stopped", "always":
		it.Status = healthOK
		it.Detail = "重启策略 " + pol + "：机器重启后 docker 会把它拉起来，进程崩了也会自己重起；你说停它才停。"
	case "":
		it.Status = healthBad
		it.Detail = "没设重启策略（或者容器还不存在）：机器一重启它就没了，半夜崩了也没人拉。"
		it.Fix = "点「改」保存一次，面板会按标准参数重建。"
	default:
		it.Status = healthWarn
		it.Detail = "重启策略是 " + pol + "：崩了会重起，但机器重启后不会自己回来。"
		it.Fix = "点「改」保存一次，面板会改成 unless-stopped。"
	}
	return it
}

func appCtrDeliverLogs(f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "logs", Label: "出事能看日志", Page: "/hosting"}
	switch {
	case !f.State.Exists:
		it.Status = healthBad
		it.Detail = "容器不在，没有日志可看。"
		it.Fix = "先把容器建出来。"
	case strings.TrimSpace(f.LogText) == "":
		it.Status = healthWarn
		it.Detail = "容器在跑，但最近没有输出。程序自己不打日志时，出事只能靠猜。"
		it.Fix = "让程序启动时打两行（版本、监听端口），面板这边不用改。"
	default:
		it.Status = healthOK
		it.Detail = "点「看日志」能看到容器最近的输出。"
	}
	return it
}

func appCtrDeliverMem(f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "memcap", Label: "内存有上限", Page: "/hosting"}
	switch {
	case f.State.MemMB > 0:
		it.Status = healthOK
		it.Detail = "容器内存上限 " + strconv.FormatInt(f.State.MemMB, 10) + " MB，超了只会杀掉这个容器，不会拖死整台机器。"
	default:
		it.Status = healthWarn
		it.Detail = "没设内存上限：容器要吃多少给多少，真泄漏起来会把整台机器（连同面板）拖死。"
		it.Fix = "点「改」，在「内存上限」里填一个（比如 256）。"
	}
	return it
}

func appCtrDeliverBind(f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "bind", Label: "只听本机", Page: "/hosting"}
	ips := f.State.HostIPs
	switch {
	case len(ips) == 0:
		it.Status = healthWarn
		it.Detail = "没看到端口映射：要么容器没起，要么它用的是 host 网络。"
		it.Fix = "点「改」保存一次，面板会按 127.0.0.1:本机端口 重新 publish。"
	default:
		for _, ip := range ips {
			if ip != "127.0.0.1" {
				it.Status = healthBad
				it.Detail = "端口绑在 " + ip + " 上，等于绕过 nginx 直接暴露在公网：证书、访问日志、限流全都不管用。"
				it.Fix = "点「改」保存一次，面板只绑 127.0.0.1。"
				return it
			}
		}
		it.Status = healthOK
		it.Detail = "端口只绑在 127.0.0.1，外面的人必须走 nginx 才能进来。"
	}
	return it
}

func appCtrDeliverConf(f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "conf", Label: "域名进得来", Page: "/hosting"}
	switch {
	case !f.ConfOK:
		it.Status = healthBad
		it.Detail = "系统里没有这条反代配置，或者跟台账对不上：域名打进来没人接。"
		it.Fix = "点「重发配置」。"
	case !f.NginxOK:
		it.Status = healthBad
		it.Detail = "nginx 检查没过：" + orDefault(f.NginxMsg, "看面板日志里的 nginx 输出")
		it.Fix = "先修 nginx 配置，再点「重发配置」。"
	default:
		it.Status = healthOK
		it.Detail = "反代配置在系统里，nginx 检查通过。"
	}
	return it
}

func appCtrDeliverImage(a App, f appCtrDeliverFacts) WPHealthItem {
	it := WPHealthItem{Key: "image", Label: "镜像还在本机", Page: "/hosting"}
	if f.ImageLocal {
		it.Status = healthOK
		it.Detail = "本机有 " + a.Image + "，重建容器、换机器时不用等仓库。"
		return it
	}
	it.Status = healthWarn
	it.Detail = "本机找不到 " + a.Image + "：现在跑着的容器还能撑着（用的是本地那份），但重建或搬机器时要重新拉，仓库删了就拉不到了。"
	it.Fix = "点「改」保存一次会重新拉一遍；重要的镜像最好也存一份到自己的仓库。"
	return it
}

// appCtrDeliverReport 容器型的交付清单 + 一句总结 + 顺带的体检。
func appCtrDeliverReport(a App) AppDeliver {
	f := appCtrDeliverFactsOf(a)
	items := appCtrDeliverItems(a, f)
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
	switch {
	case !f.State.Exists:
		rep.Summary = "现在还不能交：这台机器上找不到这个容器，访客打进来就是 502。点「改」保存一次就能建回来。"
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
