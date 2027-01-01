package panel

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- 上一版留下的站点配置（孤儿） ----------
//
// 场景：面板重装、或者从别的机器把数据目录换了一遍。台账里已经没有某个站了，
// 但 /etc/nginx/conf.d/sanyi-xxx.conf 还在。它会带来两种毛病：
//   1) 引用的证书/目录已经不在了 → nginx -t 直接失败 → 新站一个都建不了；
//   2) 多个残留配置都 listen 80 default_server → 一建站就报 duplicate default server。
// 用户看到的现象是"面板重装完，什么都建不了"，而原因在他根本没动过的地方。
//
// 所以：启动后能查出来、能在页面上看到、点一下就能停用（改名，不删文件，随时能找回）。

type orphanConf struct {
	File string `json:"file"` // 文件名：sanyi-xxx.conf
	Site string `json:"site"` // 去掉前缀后缀的名字：站点名，或 app-<应用名>
	Kind string `json:"kind"` // site：站点配置；app：应用托管的反代配置
	Path string `json:"path"`
	// Name 台账里该对上的名字（站点名 / 应用名）。不给前端看，只给"改名前再核一次"用。
	Name string `json:"-"`
}

// findOrphanConfs 系统 nginx 目录里、台账对不上的面板配置。
func findOrphanConfs() []orphanConf {
	entries, err := os.ReadDir(systemNginxConfDir)
	if err != nil {
		return nil
	}
	var out []orphanConf
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, systemNginxPrefix) || !strings.HasSuffix(n, ".conf") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(n, systemNginxPrefix), ".conf")
		// 面板自己管、但**不对应任何站**的系统配置文件，一律跳过：
		//   default：兜底站（没绑域名的请求一律 404 提示），必须存在；
		//   perf：全机出站压缩那一段（见 perf.go）。它不是站点，扫进来就会
		//         被页面上一条"有旧配置挡着，会让新站建不起来"报出来，
		//         用户按提示点一下"清理"，压缩配置就被改名停用了——省流量的
		//         活干完又被自己人一键关掉，还查不出为什么。
		// 以后再加这类"面板自己的系统配置"（限流、WAF 之类），名单在这里加。
		if name == defaultConfName || name == perfConfName {
			continue
		}
		// 台账里本来就有这个名字的网站（比如站名就叫 app-shop）：先按网站认。
		// 顺序不能反——反了的话，站名以 app- 开头的站会被当成应用孤儿，
		// 用户一点清理，正在用的站点配置就被改名停用了。
		if siteExistsByName(name) {
			continue
		}
		kind, realName := "site", name
		// 应用托管的反代配置也发到这个目录，文件名是 sanyi-app-<应用名>.conf。
		// 台账里还有这个应用，这份配置就是它的命——当成"上一版留下的旧站配置"
		// 报出来、让用户点清理，应用会当场 502，而它自己的服务还在跑，看着更迷糊。
		if appName, ok := strings.CutPrefix(name, appConfPrefix); ok {
			kind, realName = "app", appName
			if appExistsByName(appName) {
				continue
			}
		}
		out = append(out, orphanConf{
			File: n, Site: name, Kind: kind, Name: realName,
			Path: filepath.Join(systemNginxConfDir, n),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

// apiSiteOrphans 看看有多少个孤儿配置（只读，页面打开时问一次）。
func apiSiteOrphans(w http.ResponseWriter, r *http.Request) {
	items := findOrphanConfs()
	// 顺带告诉前端 nginx 现在健不健康：孤儿配置往往就是 nginx 起不来的原因。
	// 机器上压根没装 nginx 就别报"配置坏了"，那是误报。
	confOK, confMsg := true, ""
	if _, err := exec.LookPath("nginx"); err == nil {
		out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
		confOK, confMsg = judgeNginxConf(out, err == nil && code == 0)
		if confOK {
			confMsg = ""
		}
	}
	okJSON(w, map[string]any{
		"items":     items,
		"count":     len(items),
		"nginx_ok":  confOK,
		"nginx_msg": confMsg,
	}, "")
}

// apiSiteOrphansDisable 把孤儿配置改名停用（不删，改成 .off-时间戳，随时能改回来），
// 然后校验 + 重载 nginx。
//
// 锁的用法（2026-12-20 改）：以前这条整段占着全局写锁——扫清单要读台账，
// 改名、nginx -t、reload 都是几毫秒到几十毫秒一段，孤儿一多（或者 nginx 慢）
// 就攒成好几秒，这期间全站写操作全在排队。
// 现在分三段：读锁里只扫清单 → 锁外改名校验重载 → 最后拿一下写锁记一条日志。
func apiSiteOrphansDisable(w http.ResponseWriter, r *http.Request) {
	// 第一段：扫孤儿清单。要找台账里的站点名对一遍，所以拿读锁；毫秒级。
	//
	// 只在"锁归 handler 自己管"的时候拿——要是哪天豁免被去掉、外层 storeGuard
	// 又替它拿了写锁，同一个 goroutine 再拿读锁就是自锁（2026-12-20 冻过面板的那条路）。
	var items []orphanConf
	if storeLockSelfManaged(r) {
		if !waitStoreLock(r, false) {
			storeBusy(w, r)
			return
		}
		items = findOrphanConfs()
		storeMu.RUnlock()
	} else {
		// 外层 storeGuard 的写锁已经在手里，直接读，别再拿一次
		items = findOrphanConfs()
	}

	if len(items) == 0 {
		okJSON(w, map[string]any{"moved": 0}, "没有需要清理的旧配置")
		return
	}
	// 第二段之前先过系统操作闸门。
	//
	// 这条要改 /etc/nginx/conf.d 里的文件、再重载系统 nginx，属于"动机器上原有的东西"，
	// 跟装软件、改防火墙一个口径：只看不动档位要挡住，改前确认档位要问一句。
	// 放在扫完清单之后：确认框里能把要停用的文件名一个个摆出来，用户才知道点的是什么；
	// 这时候手里没有任何锁，闸门内部那一下写锁（记"确认系统改动"）不会重入。
	if !sysGuardGate(w, r, "把这台机器的 nginx 里 "+strconv.Itoa(len(items))+
		" 个不归面板管的旧配置（"+orphanFileNames(items)+
		"，站点或应用托管的都算，改成 .off-时间戳、不删文件），然后校验并重载 nginx") {
		return
	}
	ts := time.Now().Format("20060102-150405")
	moved := make([]string, 0, len(items))
	movedItems := make([]orphanConf, 0, len(items))
	for _, it := range items {
		// 改名前再核一次：扫清单到改名之间是锁外的，别人可能刚好建了一模一样的站。
		// 以前整段占着写锁没有这个空档，现在锁放开了，就得自己把这道补上，
		// 否则会把别人刚建好的站配置改名停掉（站点当场 502）。
		if !orphanStillOrphan(r, it) {
			continue
		}
		to := it.Path + ".off-" + ts
		if _, code, err := runRoot("mv", []string{it.Path, to}, nginxOpTimeout); err != nil || code != 0 {
			failJSON(w, "有个文件改名没成功："+it.File+"。可能是权限问题，登录服务器手工处理一下", 1)
			return
		}
		moved = append(moved, it.File)
		movedItems = append(movedItems, it)
	}
	// 校验失败不能装作成功：把改动退回去，保持用户原样
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		// 只退这次真改过名的那些（中途被跳过的不在 movedItems 里）
		for _, it := range movedItems {
			_ = runRootQuiet("mv", []string{it.Path + ".off-" + ts, it.Path})
		}
		failJSON(w, "停用这些旧配置后 nginx 还是校验不过："+explainNginxErr(out)+"。已经改回原样了，没动你的东西", 1)
		return
	}
	if len(moved) == 0 {
		okJSON(w, map[string]any{"moved": 0}, "这些旧配置现在都对上台账里的站点了（刚才有人建了同名站或同名应用），一个都没动")
		return
	}
	reloadMsg := ""
	if err := reloadNginx(); err != nil {
		reloadMsg = err.Error()
	}
	msg := "已停用 " + strconv.Itoa(len(moved)) + " 个旧配置"
	if reloadMsg != "" {
		msg += "（" + reloadMsg + "）"
	}

	// 收尾：记一条操作日志。写锁只包这一下（内存追加 + 落盘），毫秒级。
	// 这条以前根本不记——用户点了"停用"，事后翻操作日志什么都看不到。
	who := ""
	if s := sessionOf(r); s != nil {
		who = s.Username
	}
	// 锁跟着"谁管的锁"走：自己管就现拿，外层拿着就直接写，两种都不会重入。
	if storeLockSelfManaged(r) {
		storeMu.Lock()
		defer storeMu.Unlock()
	}
	db.logOp(who, "停用野配置", strconv.Itoa(len(moved))+" 个："+strings.Join(moved, "、"))
	db.save()

	okJSON(w, map[string]any{"moved": len(moved), "files": moved}, msg)
}

// orphanFileNames 把要停用的文件名拼成一句话给确认框用。
// 孤儿多的时候不逐个念完，前 5 个够用户认出是哪批了。
func orphanFileNames(items []orphanConf) string {
	const maxShow = 5
	names := make([]string, 0, maxShow+1)
	for i, it := range items {
		if i == maxShow {
			names = append(names, "等 "+strconv.Itoa(len(items))+" 个")
			break
		}
		names = append(names, it.File)
	}
	return strings.Join(names, "、")
}

// orphanStillOrphan 改名前再核一次：这个名字在台账里还是"没有站"吗？
//
// 锁跟着"谁管的锁"走：handler 自己管就现拿一把读锁，外层 storeGuard 拿着写锁就直接读，
// 两种都不会重入。
func orphanStillOrphan(r *http.Request, it orphanConf) bool {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	// 这个名字回到台账里了（不管是站还是应用）就不能动：动一下，对方当场打不开
	if siteExistsByName(it.Site) {
		return false
	}
	if it.Kind == "app" {
		return !appExistsByName(it.Name)
	}
	return true
}

// runRootQuiet 只关心"做没做到"，也不要输出。
func runRootQuiet(bin string, args []string) error {
	_, code, err := runRoot(bin, args, nginxOpTimeout)
	if err != nil || code != 0 {
		return err
	}
	return nil
}
