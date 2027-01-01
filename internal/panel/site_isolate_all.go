package panel

// 存量站一键改成独立运行。
//
// 站点隔离做出来之后，"要不要独立"一直是建站时勾一下的事，老站一律不动——
// 因为改老站要改属主、换 socket、reload php-fpm，一步错了整机 PHP 一起白屏。
// 于是老站一直跟 nginx 共用同一个身份：任何一个站被挂马，就能顺着读别的站的
// 配置文件，wp-config.php 里的库密码也在里面。这件事不能只写在说明书里等着
// 用户自己一处处点，得给一条"一次全改、逐站报结果"的路。
//
// 四条硬规矩：
//   1. **只在用户点了之后才动。** 启动自检绝不自动改运行身份——那是"整站换个人跑"，
//      自动做等于替用户做了不可逆的事，出事还找不到是谁改的。
//   2. **逐站独立成败。** 一台失败只记在它名下，后面的照旧走完。失败那台当场把
//      池、账号撤掉、台账退回 0，绝不留"台账说独立、机器上还共用"的状态。
//   3. **全程占住建站锁。** 跟建站、改站、删站排同一队：这一趟正在把站点目录
//      交给别的用户，半路上被人插进来建站或删站，会踩在同一批文件上。
//   4. **请求只占坑，不干活。** 逐站 useradd + 写池 + reload php-fpm + 改属主 +
//      重发配置，十来个站要十几秒到一分钟；放在请求里既会超时，也会被 nginx
//      那头当成面板卡死了。走后台任务，页面轮询看进度。

import (
	"fmt"
	"net/http"
	"strings"
)

var isolateAllJob = &bgJobState{}

// isolateAllRun 抽成变量：测试里换成假的，免得点一下真去 useradd、reload php-fpm。
var isolateAllRun = isolateAllRunReal

type isolateFail struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// isolateAllReport 交给页面逐站说清楚，不用"成功 N 个失败 M 个"糊过去。
type isolateAllReport struct {
	Total  int           `json:"total"`
	Done   []string      `json:"done"`
	Failed []isolateFail `json:"failed"`
}

// loosePHPSites 还有几个开着 PHP 的站没跑在自己的身份上（看台账，不看机器）。
//
// 只看 PHPEnabled：纯静态站没有 PHP 进程，本来就不需要独立身份。
// 不看 Status：停用的站目录还躺在盘上、属主还是 nginx，共用身份的站一样能读进去，
// 洞不因为"停用"就关上。
func loosePHPSites() []Site {
	storeMu.RLock()
	defer storeMu.RUnlock()
	var out []Site
	for _, s := range db.Sites {
		if s.PHPEnabled == 1 && strings.TrimSpace(s.PHPVersion) != "" && s.Isolated != 1 {
			out = append(out, s)
		}
	}
	return out
}

// apiSitesIsolateAll 一键把剩下的 PHP 站改成各自独立运行。
func apiSitesIsolateAll(w http.ResponseWriter, r *http.Request) {
	loose := loosePHPSites()
	if len(loose) == 0 {
		okJSON(w, map[string]any{"started": false, "reason": "开着 PHP 的站都已经独立运行了，没有要改的"}, "ok")
		return
	}
	if !startBGJob(isolateAllJob, "isolate-all", "改成独立运行",
		sessionOf(r).Username, "站点改独立运行", isolateAllRun) {
		stage := ""
		if sn := isolateAllJob.snapshot(); sn["running"] == true {
			stage = fmt.Sprint(sn["stage"])
		}
		msg := "面板正在忙别的长任务"
		if stage != "" {
			msg += "（" + stage + "）"
		}
		failJSON(w, msg+"，等它跑完再点", 1)
		return
	}
	okJSON(w, map[string]any{"started": true, "total": len(loose)}, "ok")
}

// apiSitesIsolateAllJob 页面轮询进度用。
func apiSitesIsolateAllJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, isolateAllJob.snapshot(), "ok")
}

// isolateAllRunReal 真干活：一站一站地建池、交属主、落账、重发配置。
func isolateAllRunReal(stage func(string)) error {
	loose := loosePHPSites()
	if len(loose) == 0 {
		return nil
	}

	// 从这一行到 defer 之间，建站/改站/删站/启停全部排队等着。慢，但这批活
	// 正在改站点目录的属主，让人插进来就是两个进程同时 chown 同一棵树。
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()

	rep := isolateAllReport{Total: len(loose)}
	for i, s := range loose {
		stage(fmt.Sprintf("正在把 %s 换成它自己的运行身份（%d/%d）", s.Name, i+1, len(loose)))
		root := siteDocRoot(s)
		if err := sisoInstall(s.Name, root, s.PHPVersion); err != nil {
			rep.Failed = append(rep.Failed, isolateFail{s.Name, firstLine(err.Error())})
			continue
		}
		if err := sisoOwnTree(root, s.Name); err != nil {
			// 属主没交过去，网站文件对它自己的身份来说是不可写的，症状是 403/白屏。
			// 不硬留着：撤回池和账号，让它回到原来那个"能跑但不隔离"的状态。
			_ = sisoDropPool(s.Name, s.PHPVersion, root)
			rep.Failed = append(rep.Failed, isolateFail{s.Name,
				"专用身份建好了，但网站文件交不过去：" + firstLine(err.Error())})
			continue
		}

		// 落账：先把台账里的 1 写上，再重发配置。顺序反了的话，配置里已经指新
		// socket、台账还写共用，界面会照着台账说"没隔离"，白跑一趟。
		storeMu.Lock()
		idx := -1
		for k := range db.Sites {
			if db.Sites[k].ID == s.ID {
				idx = k
				break
			}
		}
		var next Site
		if idx >= 0 {
			db.Sites[idx].Isolated = 1
			next = db.Sites[idx]
		}
		storeMu.Unlock()
		if idx < 0 {
			// 改的过程中这个站被删了（理论上不可能，siteCreateMu 拦着，但别赌）
			_ = sisoDropPool(s.Name, s.PHPVersion, root)
			rep.Failed = append(rep.Failed, isolateFail{s.Name, "改的过程中这个站没了，已经撤回"})
			continue
		}
		if err := publishSiteEditErr(next); err != nil {
			// socket 换了但配置发不出去：站会 502。台账改回去、池撤掉，保持原样。
			storeMu.Lock()
			db.Sites[idx].Isolated = 0
			db.save()
			storeMu.Unlock()
			_ = sisoDropPool(s.Name, s.PHPVersion, root)
			rep.Failed = append(rep.Failed, isolateFail{s.Name,
				"配置没能重新发出去：" + firstLine(err.Error())})
			continue
		}
		storeMu.Lock()
		db.save()
		storeMu.Unlock()
		rep.Done = append(rep.Done, s.Name)
	}

	isolateAllJob.setResult(rep)
	if n := len(rep.Failed); n > 0 {
		isolateAllJob.setFinal(fmt.Sprintf("%d 个站改好了，%d 个没改成",
			len(rep.Done), n))
		return nil
	}
	isolateAllJob.setFinal(fmt.Sprintf("%d 个站全改好了，现在每个开 PHP 的站都跑在自己的身份上",
		len(rep.Done)))
	return nil
}
