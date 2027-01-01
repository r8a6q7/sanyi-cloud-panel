package panel

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 自检：站点隔离留下的池、账号、私有目录还在机器上。
//
// 池是会真起进程的——php-fpm 按 pm.max_children 给它留份额，站都没了还在吃内存。
// 所以这事不止"占块地方"，值得在首页待办里提一句，不用等打开网站页才看见。
func alertSiteOrphans() []Alert {
	storeMu.RLock()
	known := sisoKnownKeys()
	storeMu.RUnlock()
	n := len(findOrphanIsolation(known))
	if n == 0 {
		return nil
	}
	return []Alert{{
		Key: "site:orphan", Level: stWarn, Kind: "site",
		Title: fmt.Sprintf("机器上还有 %d 样站点隔离留下的东西", n),
		Detail: "独立运行的池文件、专用账号、私有临时目录，对应的站已经不在列表里了。" +
			"池留着，PHP 会照它起进程占内存；账号留着是个多余的身份。",
		Action: "去「网站」页看一眼，点一下就能清掉（网站文件不动）",
		Page:   "/sites",
	}}
}

// 自检：系统里还在跑、任务列表里已经没有的定时片段。
//
// 这份东西 cron 照它跑——备份、删文件、重启服务都可能，面板上看不见也停不掉。
// 同样值得在首页待办里提一句。
func alertCronOrphans() []Alert {
	storeMu.RLock()
	known := map[int]bool{}
	for _, j := range db.Crons {
		known[j.ID] = true
	}
	storeMu.RUnlock()
	n := len(findOrphanCrons(known))
	if n == 0 {
		return nil
	}
	return []Alert{{
		Key: "cron:orphan", Level: stWarn, Kind: "cron",
		Title: fmt.Sprintf("系统里还有 %d 个定时任务不在任务列表里", n),
		Detail: "删任务时没删干净、或者从旧机器搬过来的片段。它们到点照样执行，" +
			"但面板上看不见、也停不掉。",
		Action: "去「定时任务」页看一眼，点一下就能清掉",
		Page:   "/cron",
	}}
}

// alertPerfAndDefault 系统 nginx 里那两样"一次装好、之后常驻"的东西不见了：
// 出站压缩配置，和没绑定域名时的兜底页面。
//
// 两样都是启动时装一次就再没人管。它们悄悄消失时：
//   - 压缩没了：这台机器上所有站每个访客都多耗两三倍流量，页面照样能打开，
//     谁也发现不了（用户明确在意省流量，这条尤其要说）。
//   - 兜底没了：没绑定域名的请求会落到 nginx 里排在最前面的那个 server 块——
//     通常就是某个客户的站。访客拿 IP 打开看到别人的网站，这是串站。
//
// 机器上压根没装 nginx 时不报（面板可能只被拿来管一部分东西）。
func alertPerfAndDefault() []Alert {
	if DemoMode {
		return nil
	}
	if _, err := exec.LookPath("nginx"); err != nil {
		return nil
	}
	var out []Alert
	// #nosec G304 -- 固定目录下的固定文件名
	if b, err := os.ReadFile(filepath.Join(systemNginxConfDir, systemNginxPrefix+perfConfName+".conf")); err != nil ||
		!bytes.Contains(b, []byte("gzip")) {
		out = append(out, Alert{
			Key: "site:perf", Level: stWarn, Kind: "site",
			Title: "这台机器的站点压缩没开着",
			Detail: "出站压缩那份配置不在了（重装过 nginx、清理时误删、另一份配置把它盖掉了）。" +
				"网页和接口没压缩，同一个页面的流量会是压缩后的两到三倍，网站照样能打开，光看页面发现不了。",
			Action: "重启一次面板会自动装回来；或者在「设置 → 更新和维护」里点一次体检，按提示修",
			Page:   "/sites",
		})
	}
	// #nosec G304 -- 固定目录下的固定文件名
	if _, err := os.ReadFile(systemNginxConf(defaultConfName)); err != nil {
		out = append(out, Alert{
			Key: "site:default", Level: stWarn, Kind: "site",
			Title: "兜底页面不在了，没绑定域名的访问会串到别人的站",
			Detail: "兜底配置是接住「直接拿服务器 IP 打开」这类请求的。它不在的时候，" +
				"这类请求会交给 nginx 里排在最前面的那个站点——访客打开看到的是别人的网站。",
			Action: "重启一次面板会自动装回来",
			Page:   "/sites",
		})
	}
	return out
}

// alertIsolatedMissing 台账上勾了「独立运行身份」、机器上却找不到它的独立运行池。
//
// 这时站点配置里写的 socket 没人听，这个站的 PHP 页面全是 502/500；而列表上
// 那一栏还写着「独立运行」，用户以为隔离做好了，其实连跑都跑不起来。
// 启动自检会重建一轮（`sisoRepairOnBoot`），建不起来的那几个只写进日志，
// 用户永远看不到——所以这里补一条能看见的。
func alertIsolatedMissing() []Alert {
	if DemoMode || db == nil {
		return nil
	}
	storeMu.RLock()
	sites := append([]Site(nil), db.Sites...)
	storeMu.RUnlock()
	var names []string
	for _, s := range sites {
		if s.Isolated != 1 || s.PHPEnabled != 1 || s.Name == "" {
			continue
		}
		if sisoInstalled(s.Name) {
			continue
		}
		names = append(names, s.Name)
	}
	if len(names) == 0 {
		return nil
	}
	shown := names
	if len(shown) > 5 {
		shown = shown[:5]
	}
	tail := ""
	if len(names) > len(shown) {
		tail = " 等 " + itoa(len(names)) + " 个"
	}
	return []Alert{{
		Key: "site:isolated", Level: stError, Kind: "site",
		Title: fmt.Sprintf("有 %d 个站的独立运行环境不在，PHP 页面打不开", len(names)),
		Detail: "这几个站台账上勾了独立运行，但机器上找不到它们各自的运行池：" +
			strings.Join(shown, "、") + tail + "。少了这个池，PHP 页面会直接 502/500。" +
			"搬机器、只恢复台账、手删过 /etc 里的池文件之后容易这样。",
		Action: "去「网站」页打开这个站的设置，把「独立运行身份」关掉再打开一次，面板会重建",
		Page:   "/sites",
	}}
}

// alertNginxConfDrift 台账里开着的站、系统 nginx 里那份配置却不在或跟面板里对不上。
//
// 这是"网站会打不开"的头号原因，而且页面看不出任何异常：站点列表写着运行中，
// 打开就是 404/502，或者还在按改之前的旧配置跑。启动时自检会修一轮
// （`syncSystemConfs`），可运行中被删掉——清理误伤、手删、另一个面板实例动手——
// 就没人再管了，只能等用户发现网站挂了来问。
//
// 这里只报不修：告警扫描是只读的，修的动作留给启动自检和「网站体检」的一键修复。
func alertNginxConfDrift() []Alert {
	if DemoMode {
		return nil
	}
	storeMu.RLock()
	sites := append([]Site(nil), db.Sites...)
	storeMu.RUnlock()
	var names []string
	for _, s := range sites {
		if s.Name == "" || s.Status != 1 {
			continue
		}
		// #nosec G304 -- 两份路径都由固定目录 + 校验过的站点名拼出
		want, err := os.ReadFile(filepath.Join(nginxConfDir(), s.Name+".conf"))
		got, gerr := os.ReadFile(systemNginxConf(s.Name))
		if err == nil && gerr == nil && bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
			continue
		}
		names = append(names, s.Name)
	}
	if len(names) == 0 {
		return nil
	}
	shown := names
	if len(shown) > 5 {
		shown = shown[:5]
	}
	tail := ""
	if len(names) > len(shown) {
		tail = " 等 " + itoa(len(names)) + " 个"
	}
	return []Alert{{
		Key: "site:confdrift", Level: stWarn, Kind: "site",
		Title: fmt.Sprintf("有 %d 个网站的配置在系统里没接上", len(names)),
		Detail: "这些站台账里是开着的，但系统 nginx 用的那份配置不在、或者跟面板里的对不上：" +
			strings.Join(shown, "、") + tail + "。它们打开可能是 404/502，" +
			"也可能还在按改之前的旧配置跑。重启一次面板会自动补上。",
		Action: "去「网站」页找这个站，点「网站体检」里的一键修复；或者重启一次面板让它自己补",
		Page:   "/sites",
	}}
}

// alertCrondProbe 给单测留的口子（真实现要 fork 三次 systemctl，测试里不跑）。
var alertCrondProbe = func() string { return crondProbe(3 * time.Second) }

// 自检：系统的定时服务停着，面板里那些「启用」的任务其实一个都不执行。
//
// 页面把它们都打着「启用」，用户以为到点会自动跑，结果什么都没发生。
// 网站自动备份、数据库定时备份是面板自己的调度，不受影响——这点要在话里说清，
// 不然用户会以为连备份也停了。
func alertCrond() []Alert {
	storeMu.RLock()
	enabled := 0
	for _, j := range db.Crons {
		if j.Status == 1 {
			enabled++
		}
	}
	storeMu.RUnlock()
	if enabled == 0 {
		return nil
	}
	if alertCrondProbe() != crondOff {
		return nil // 在跑、或者判不出来：都不说
	}
	return []Alert{{
		Key: "cron:crond", Level: stWarn, Kind: "cron",
		Title: "系统的定时服务停着，面板里的定时任务一个都不会跑",
		Detail: fmt.Sprintf("面板里开着 %d 个定时任务，页面上都打着「启用」，但管定时的那道服务没在跑，"+
			"到点没人执行。网站备份和数据库备份是面板自己管的，不受这个影响。", enabled),
		Action: "把定时服务打开：systemctl enable --now crond（Ubuntu 上叫 cron）",
		Page:   "/cron",
	}}
}

// 自检 1：面板自己还能不能写盘
func alertPanelWrite() []Alert {
	probe := filepath.Join(DataDir, ".alert-probe")
	if err := os.WriteFile(probe, []byte("1"), 0o600); err != nil {
		return []Alert{{
			Key: "panel:write", Level: stError, Kind: "panel",
			Title:  "面板存不住东西了",
			Detail: "数据目录写不进去，你在面板上做的任何改动都会丢。",
			Action: "先看磁盘是不是满了（下面那条会说）；不是满的话，检查数据目录权限有没有被改。",
			Page:   "/dashboard",
		}}
	}
	_ = os.Remove(probe)
	return nil
}

// 自检 2：磁盘
func alertDisks(warn int) []Alert {
	var out []Alert
	for _, d := range diskInfo() {
		fillDiskUsage(d)
		mnt, _ := d["mount"].(string)
		pct, _ := d["percent"].(float64)
		if a := diskAlert(pct, mnt, warn, d["free"]); a != nil {
			out = append(out, *a)
		}
	}
	return out
}

// diskAlert 是纯判断，方便单测。
func diskAlert(percent float64, mount string, warn int, free any) *Alert {
	if percent < float64(warn) {
		return nil
	}
	level := stWarn
	if percent >= 95 {
		level = stError
	}
	freeTxt := ""
	if f, ok := free.(float64); ok {
		freeTxt = fmt.Sprintf("，只剩 %.1f GB", f)
	}
	title := fmt.Sprintf("磁盘快满了：%s 已用 %.0f%%", mount, percent)
	if level == stError {
		title = fmt.Sprintf("磁盘要满了：%s 已用 %.0f%%", mount, percent)
	}
	return &Alert{
		Key:    "disk:" + mount,
		Level:  level,
		Kind:   "disk",
		Title:  title,
		Detail: fmt.Sprintf("%s 这块盘用了 %.0f%%%s。满了以后网站会写不进日志、数据库会停、备份会失败。", mount, percent, freeTxt),
		Action: "到「文件」里清掉不要的备份包和回收站；日志大的可以清；实在不够就扩盘。",
		Page:   "/files",
	}
}

// 自检 3：站点打不开
func alertSites(sites []Site) []Alert {
	if len(sites) == 0 {
		return nil
	}
	if !portListening(80) {
		return []Alert{{
			Key: "web:port80", Level: stError, Kind: "site",
			Title:  "网站服务没起来，所有网站都打不开",
			Detail: "80 端口没在监听。外面的人访问你的域名，会看到「无法连接」。",
			Action: "到「我的网站」随便点一个站点停用再启用；还不行就生成诊断包。",
			Page:   "/sites",
		}}
	}
	// 并发探，单个 4 秒超时，最多等 15 秒收工——站点多的时候不能一轮卡几分钟
	type res struct {
		site Site
		msg  string
	}
	ch := make(chan res, len(sites))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 4 * time.Second}
	for _, s := range sites {
		wg.Add(1)
		safeGo("站点可用性检查", func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			host := s.Domain
			if host == "" {
				host = "127.0.0.1"
			}
			req, err := http.NewRequest("GET", "http://127.0.0.1/", nil)
			if err != nil {
				ch <- res{s, "请求没发出去"}
				return
			}
			req.Host = host
			resp, err := client.Do(req)
			if err != nil {
				ch <- res{s, "连不上"}
				return
			}
			code := resp.StatusCode
			_, _ = io.CopyN(io.Discard, resp.Body, 2048)
			resp.Body.Close()
			if code >= 500 {
				ch <- res{s, fmt.Sprintf("报错 %d", code)}
			} else {
				ch <- res{s, ""}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
	close(ch)

	var out []Alert
	for r := range ch {
		if r.msg == "" {
			continue
		}
		name := r.site.Name
		if name == "" {
			name = r.site.Domain
		}
		out = append(out, Alert{
			Key: "site:" + name, Level: stError, Kind: "site",
			Title:  "网站「" + name + "」打不开",
			Detail: fmt.Sprintf("从本机访问这个站点%s。外面的人现在看到的也是打不开。", r.msg),
			Action: "先停用再启用；PHP 站看下 PHP 版本有没有装；还不行生成诊断包。",
			Page:   "/sites",
		})
	}
	return out
}

// alertApps 应用的"后面那个程序还在不在"。
//
// 应用层以前完全不在巡检视野里：反代配置是通的、nginx 不报错，访客打开看到 502，
// 面板首页却一片安静。只有当用户自己点进应用页，才发现端口早没人听了。
//
// 只探本机端口，和建应用时那个探活用的是同一个（700ms）：不准也不算漏报，
// 但足够区分"程序在跑"和"压根没起"。
func alertApps(apps []App) []Alert {
	if len(apps) == 0 {
		return nil
	}
	type res struct {
		a  App
		up bool
	}
	ch := make(chan res, len(apps))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for _, a := range apps {
		wg.Add(1)
		safeGo("应用探活", func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ch <- res{a, appTargetUp(a.Target)}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
	}
	close(ch) // 超时也关：已经探完的那几条照样报，没探完的下一轮再报

	var out []Alert
	for r := range ch {
		if r.up {
			continue
		}
		name := r.a.Name
		host := r.a.Domain
		out = append(out, Alert{
			Key: "app:" + name, Level: stError, Kind: "app",
			Title:  "应用「" + name + "」打不开：它后面的程序没在跑",
			Detail: "访客打开 " + host + " 会看到「502 网关错误」。面板到本机 " + r.a.Target + " 连不上——那个程序没启动、崩了，或者换端口了。",
			Action: "去「应用托管」页看它的状态：面板管着进程的点重启；自己跑的把程序起起来",
			Page:   "/hosting",
		})
	}
	return out
}

// alertAppOrphans 机器上还有台账不认的应用服务（删应用没卸干净、搬机器搬过来的）。
//
// 只数目录里的单元文件和悬空软链，不问 systemd——告警扫描是定时跑的、首页还走缓存，
// 不能每条单元都去 systemctl show 一次。细节留给「应用托管」页去列。
func alertAppOrphans() []Alert {
	n := len(scanOrphanAppRefs(orphanAppScope()))
	if n == 0 {
		return nil
	}
	return []Alert{{
		Key: "app:orphan", Level: stWarn, Kind: "app",
		Title: fmt.Sprintf("机器上还有 %d 个面板不认的应用服务", n),
		Detail: "以前删掉的应用、或者改成「自己跑」时没卸干净留下的。它们开机时会被系统拉起来、" +
			"占着端口，以后再建同名应用会绑不上端口，还查不出谁占的。",
		Action: "去「应用托管」页看一眼，点一下就能清掉",
		Page:   "/hosting",
	}}
}

// 自检 4：证书
func alertCerts(certs []SSLCert, warnDays int) []Alert {
	var out []Alert
	for _, c := range certs {
		t := parseCertDate(c.ValidTo)
		if t.IsZero() {
			out = append(out, Alert{
				Key: "cert:parse:" + c.Domain, Level: stWarn, Kind: "cert",
				Title:  "证书「" + c.Domain + "」到期时间读不出来",
				Detail: "登记里没有能认出来的到期时间，所以没法提前提醒你续期。",
				Action: "到「网站加密锁」对这个域名重新申请一次，日期就会刷新。",
				Page:   "/ssl",
			})
			continue
		}
		out = append(out, certAlert(c.Domain, t, time.Now(), warnDays)...)
	}
	return out
}

// certAlert 也是纯判断，方便单测。
func certAlert(domain string, validTo time.Time, now time.Time, warnDays int) []Alert {
	days := int(validTo.Sub(now).Hours() / 24)
	switch {
	case days < 0:
		return []Alert{{
			Key: "cert:" + domain, Level: stError, Kind: "cert",
			Title:  "证书「" + domain + "」已经过期了",
			Detail: fmt.Sprintf("过期了 %d 天。浏览器会直接拦下来，访客看到「不安全」的红页面就走了。", -days),
			Action: "到「网站加密锁」重新申请。自动续期没成功的话，面板日志里能看到原因。",
			Page:   "/ssl",
		}}
	case days <= warnDays:
		level := stWarn
		if days <= 7 {
			level = stError
		}
		return []Alert{{
			Key: "cert:" + domain, Level: level, Kind: "cert",
			Title:  fmt.Sprintf("证书「%s」还有 %d 天到期", domain, days),
			Detail: "自动续期一般会自己搞定，但要是续不上，到期那天网站就会被打不开。",
			Action: "先不用管，让它自己续；到还剩 3 天还没续上，就手动申请一次。",
			Page:   "/ssl",
		}}
	}
	return nil
}

// 自检 5：数据库服务
func alertDatabase(dbCount int) []Alert {
	if dbCount == 0 {
		return nil
	}
	if dbFindSocket() != "" || portListening(3306) {
		return nil
	}
	return []Alert{{
		Key: "db:service", Level: stError, Kind: "db",
		Title:  "数据库服务没起来",
		Detail: "面板上登记了数据库，但本机连不上数据库服务。用到数据库的网站会报错，连不上也存不了东西。",
		Action: "到「数据库」点一下「检查连接」；页面会给出具体原因。修不好就生成诊断包。",
		Page:   "/databases",
	}}
}

// 自检 6：登记的外部数据库还连不连得上。
// 本机库由 alertDatabase 管；外部库在那台机器上，本机服务起来也说明不了它好不好，
// 只能真连一次。几个库并发查，总时长不随库数线性涨，不会把巡检拖垮。
func alertExternalDBs(exts []Database) []Alert {
	if len(exts) == 0 {
		return nil
	}
	type res struct {
		d   Database
		err error
	}
	ch := make(chan res, len(exts))
	for _, d := range exts {
		go func(d Database) { ch <- res{d, pingExternalDB(d)} }(d)
	}
	out := []Alert{}
	for range exts {
		r := <-ch
		if r.err == nil {
			continue
		}
		out = append(out, Alert{
			Key:    "db:ext:" + strconv.Itoa(r.d.ID),
			Level:  stError,
			Kind:   "db",
			Title:  "外部数据库「" + r.d.Name + "」连不上了",
			Detail: "它在那台机器上（" + dbAddrOf(r.d) + "）：" + r.err.Error() + "。用着这个库的网站会打不开，或者存不了东西。",
			Action: "到「数据库」点这条的「测一下」看具体原因。密码或白名单变了，得去那台机器上改。",
			Page:   "/databases",
		})
	}
	return out
}

// 自检：网站根目录下还有目录，台账里却没有对应的站。
//
// 反过来的情况早就在报了——「网站」页会把"台账里有、磁盘上没有"的站标成「目录不在了」。
// 这一头一直没人管：演练留下的目录、在命令行里手删过站、换机器只搬了台账，磁盘上
// 就会躺着一堆没主的目录。它们占着地方，更要紧的是「迁移接管」会把它们当成可以
// 接管的旧站列出来，看着像还有业务在跑。
//
// 只读一层目录、只比名字：首页待办每次刷新都会算一遍，不能像迁移页那样去读 nginx
// 配置和 wp-config（那是 scanAdoptSites 的活，一个目录要探好几样东西）。
func alertUnrecordedDirs() []Alert {
	storeMu.RLock()
	known := make(map[string]bool, len(db.Sites))
	for _, s := range db.Sites {
		known[s.Name] = true
	}
	storeMu.RUnlock()

	ents, err := os.ReadDir(NginxWebRoot)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		// 点开头的不算站（.well-known 这类是给证书验证用的）；名字不合法的跳过，
		// 拿它拼路径会出事。
		if strings.HasPrefix(n, ".") || known[n] || !safeToken(n) {
			continue
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)

	shown := names
	if len(shown) > 5 {
		shown = shown[:5]
	}
	list := strings.Join(shown, "、")
	if len(names) > len(shown) {
		list += fmt.Sprintf(" 等 %d 个", len(names))
	}
	return []Alert{{
		Key: "site:unrecorded", Level: stWarn, Kind: "site",
		Title: fmt.Sprintf("机器上有 %d 个网站目录，面板里没有对应的站", len(names)),
		Detail: list + "。演练留下的、在命令行里删过站、换机器只搬了台账，都会剩下这种目录。" +
			"它们占着磁盘，打开「迁移接管」还会被当成可以接管的旧站列出来。",
		Action: "确认不要了，就在服务器上把对应目录删掉；哪个站还要用，去「迁移接管」把它登记回来",
		Page:   "/sites",
	}}
}
