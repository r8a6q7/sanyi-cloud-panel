// 告警：谁不干活了、哪儿快没地方了、证书是不是要过期。
//
// 设计上的三条底线：
//  1. 不轰炸。同一条事情没变化，冷却期内只提醒一次；好了要发一条"恢复了"。
//     做反了就是垃圾短信，最后被人屏蔽，等于没做。
//  2. 扫描在后台跑，不在页面渲染时跑。站点探测要连外网/连本机端口，
//     塞进页面里会让每次刷新都卡几秒。
//  3. 只在状态真的变了才发通知：新出现、变严重、变轻、恢复。
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	alertStateFile = "alerts_state.json"
	alertTick      = 5 * time.Minute
	alertCooldown  = 6 * time.Hour
	alertBootDelay = 60 * time.Second
	alertDiskWarn  = 85 // 磁盘占用百分比，超过就提醒
	alertCertWarn  = 30 // 证书剩余天数，少于就提醒
)

// Alert 是给页面看的一条告警。字段全部用大白话，不留术语。
type Alert struct {
	Key    string `json:"key"`    // 去重标识，例如 cert:example.com
	Level  string `json:"level"`  // error / warn
	Kind   string `json:"kind"`   // cert / disk / site / db / panel
	Title  string `json:"title"`  // 一句话说清出了什么事
	Detail string `json:"detail"` // 具体情况
	Action string `json:"action"` // 该怎么办
	Page   string `json:"page"`   // 去哪个页面处理
	Since  string `json:"since"`  // 什么时候开始不对劲
}

// ---------- 当前告警的内存缓存 ----------
var (
	alertCacheMu sync.RWMutex
	alertCache   []Alert
	alertCacheAt time.Time
	alertRoundMu sync.Mutex // 同一时刻只跑一轮扫描，避免重叠
)

func setAlertCache(items []Alert, at time.Time) {
	alertCacheMu.Lock()
	alertCache = items
	alertCacheAt = at
	alertCacheMu.Unlock()
}

// currentAlerts 给页面和接口用：只读缓存，绝不现场扫描。
func currentAlerts() ([]Alert, time.Time) {
	alertCacheMu.RLock()
	defer alertCacheMu.RUnlock()
	out := make([]Alert, len(alertCache))
	copy(out, alertCache)
	return out, alertCacheAt
}

// ---------- 采集 ----------

// alertSnapshot 把要判断的数据一次性拷出来。
// 拷贝必须在锁里做完、探测必须在锁外做：站点探测最长要几秒，
// 拿着读锁不放会把所有写操作（建站、改设置）一起憋住。
// alertConf 是一次扫描要用的全部配置。
//
// 后台线程读 Settings 必须跟写请求互斥，否则就是 Go 里最狠的那种崩法：
// concurrent map read and map write——不是报错，是整个进程当场没了。
// 所以配置在锁里一次取全，出锁以后只用这份副本。
type alertConf struct {
	Enabled  bool
	DiskPct  int
	CertDays int
	Webhook  string
	Mail     mailConf
	QuietOn  bool
	QuietS   int // 免打扰起点，单位是"当天第几分钟"
	QuietE   int // 免打扰终点，跨零点的写法是 起点 > 终点
}

// inQuiet 这一刻在不在免打扰时段里。
func (c alertConf) inQuiet(now time.Time) bool {
	if !c.QuietOn {
		return false
	}
	return quietContains(c.QuietS, c.QuietE, now.Hour()*60+now.Minute())
}

func alertSnapshot() (sites []Site, certs []SSLCert, dbCount int, exts []Database, apps []App, conf alertConf) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	if db == nil {
		conf = alertConf{Enabled: true, DiskPct: alertDiskWarn, CertDays: alertCertWarn}
	} else {
		sites = append([]Site(nil), db.Sites...)
		certs = append([]SSLCert(nil), db.Certs...)
		// 应用也拷一份出锁：探活要连 TCP，拿着锁不放会把建站、改设置一起憋住
		apps = append([]App(nil), db.Apps...)
		// dbCount 只数"在这台机器上的库"：它被用来判断本机数据库服务是不是该在。
		// 把外部库数进来，一台只连云数据库的机器会天天被告知"数据库服务没起来"。
		for _, d := range db.Dbs {
			if d.External {
				exts = append(exts, d)
				continue
			}
			dbCount++
		}
		conf = alertConf{
			Enabled:  db.getSetting("alert_enabled") != "0",
			DiskPct:  alertDiskWarnPct(),
			CertDays: alertCertWarnDays(),
			Webhook:  strings.TrimSpace(db.getSetting("alert_webhook")),
			Mail:     loadMailConf(),
		}
	}
	if db != nil {
		// 免打扰也在这里读：跟其它设置同一把锁，后台线程绝不直接摸 Settings
		if st, en, ok := parseQuiet(db.getSetting(alertQuietKey)); ok {
			conf.QuietOn, conf.QuietS, conf.QuietE = true, st, en
		}
	}
	if conf.DiskPct == 0 {
		conf.DiskPct = alertDiskWarn
	}
	if conf.CertDays == 0 {
		conf.CertDays = alertCertWarn
	}
	return
}

func collectAlerts() []Alert {
	var out []Alert
	sites, certs, dbCount, exts, apps, conf := alertSnapshot()
	out = append(out, alertPanelWrite()...)
	out = append(out, alertDisks(conf.DiskPct)...)
	out = append(out, alertSites(sites)...)
	out = append(out, alertCerts(certs, conf.CertDays)...)
	out = append(out, alertCertRenew(certs)...)
	out = append(out, alertDatabase(dbCount)...)
	out = append(out, alertExternalDBs(exts)...)
	out = append(out, alertApps(apps)...)
	out = append(out, alertAppOrphans()...)
	out = append(out, alertSiteOrphans()...)
	out = append(out, alertCronOrphans()...)
	out = append(out, alertCrond()...)
	out = append(out, alertNginxConfDrift()...)
	out = append(out, alertIsolatedMissing()...)
	out = append(out, alertPerfAndDefault()...)
	sort.SliceStable(out, func(i, j int) bool {
		return levelRank(out[i].Level) > levelRank(out[j].Level)
	})
	return out
}

func levelRank(level string) int {
	switch level {
	case stError:
		return 2
	case stWarn:
		return 1
	}
	return 0
}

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

// ---------- 状态机：什么时候该发通知 ----------

type alertRecord struct {
	Level        string `json:"level"`
	Title        string `json:"title"`
	Page         string `json:"page"`
	FirstSeen    int64  `json:"first_seen"`
	LastNotified int64  `json:"last_notified"`
}

type alertState struct {
	Records map[string]*alertRecord `json:"records"`
}

func loadAlertState() *alertState {
	st := &alertState{Records: map[string]*alertRecord{}}
	b, err := os.ReadFile(filepath.Join(DataDir, alertStateFile)) // #nosec G304 -- 路径由程序内置的数据目录拼出
	if err != nil {
		return st
	}
	if err := json.Unmarshal(b, st); err != nil || st.Records == nil {
		// 文件坏了就当没有：宁可多发一次，也不能因为一个坏文件从此不再提醒
		return &alertState{Records: map[string]*alertRecord{}}
	}
	return st
}

func saveAlertState(st *alertState) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(DataDir, alertStateFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(DataDir, alertStateFile))
}

// 事件种类：new 新出现 / worse 变严重 / better 变轻 / repeat 冷却后再提醒 / recover 好了
type alertEvent struct {
	Kind  string
	Alert Alert
}

// reconcile 是这套东西的心脏：对比"这次扫到的"和"上次记着的"，决定发什么。
// 单独拿出来是为了能直接单测，不用真去扫磁盘。
func reconcile(st *alertState, cur []Alert, now time.Time, cooldown time.Duration) []alertEvent {
	seen := map[string]bool{}
	events := []alertEvent{}
	for _, a := range cur {
		seen[a.Key] = true
		rec, ok := st.Records[a.Key]
		if !ok {
			st.Records[a.Key] = &alertRecord{
				Level: a.Level, Title: a.Title, Page: a.Page,
				FirstSeen: now.Unix(), LastNotified: now.Unix(),
			}
			a.Since = formatUnix(now.Unix())
			events = append(events, alertEvent{"new", a})
			continue
		}
		a.Since = formatUnix(rec.FirstSeen)
		if levelRank(a.Level) > levelRank(rec.Level) {
			rec.Level, rec.Title, rec.Page = a.Level, a.Title, a.Page
			rec.LastNotified = now.Unix()
			events = append(events, alertEvent{"worse", a})
			continue
		}
		if levelRank(a.Level) < levelRank(rec.Level) {
			// 变轻了：不能一声不吭把红条撤掉，得说一句，免得人以为一直很严重
			rec.Level, rec.Title, rec.Page = a.Level, a.Title, a.Page
			rec.LastNotified = now.Unix()
			events = append(events, alertEvent{"better", a})
			continue
		}
		if now.Sub(time.Unix(rec.LastNotified, 0)) >= cooldown {
			rec.LastNotified = now.Unix()
			events = append(events, alertEvent{"repeat", a})
		}
	}
	for k, rec := range st.Records {
		if seen[k] {
			continue
		}
		delete(st.Records, k)
		events = append(events, alertEvent{"recover", Alert{
			Key: k, Level: rec.Level, Title: rec.Title, Page: rec.Page,
			Since: formatUnix(rec.FirstSeen),
		}})
	}
	// 恢复的排后面说，先讲坏消息
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Kind != "recover" && events[j].Kind == "recover"
	})
	return events
}

func formatUnix(u int64) string {
	return time.Unix(u, 0).Format("2006-01-02 15:04:05")
}

// alertMessage 把一轮里的事件拼成一条消息。合并发，不一条一个。
func alertMessage(events []alertEvent) (subject, body string) {
	bad := 0
	for _, e := range events {
		if e.Kind != "recover" {
			bad++
		}
	}
	switch {
	case bad == 0:
		subject = brandName() + "：都恢复正常了"
	case bad == 1 && len(events) == 1:
		subject = brandName() + "：" + events[0].Alert.Title
	default:
		subject = fmt.Sprintf("%s：%d 件事需要你看一眼", brandName(), bad)
	}
	head := map[string]string{
		"new": "刚发现问题", "worse": "问题变严重了",
		"better": "没那么严重了", "repeat": "还是没解决", "recover": "已恢复正常",
	}[events[0].Kind]

	var b strings.Builder
	b.WriteString(head)
	b.WriteString("\n\n")
	for _, e := range events {
		b.WriteString("【")
		b.WriteString(map[string]string{
			"new": "新问题", "worse": "变严重", "better": "变轻了",
			"repeat": "仍未解决", "recover": "已恢复",
		}[e.Kind])
		b.WriteString("】")
		if e.Kind == "recover" {
			b.WriteString(e.Alert.Title)
			b.WriteString(" （之前从 ")
			b.WriteString(e.Alert.Since)
			b.WriteString(" 开始不对劲，现在已经好了）\n\n")
			continue
		}
		b.WriteString(e.Alert.Title)
		b.WriteString("\n")
		if e.Alert.Detail != "" {
			b.WriteString("　")
			b.WriteString(e.Alert.Detail)
			b.WriteString("\n")
		}
		if e.Alert.Action != "" {
			b.WriteString("　怎么办：")
			b.WriteString(e.Alert.Action)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("（来自" + brandName() + "面板，这台机器上还能看到完整情况）")
	return subject, b.String()
}

// ---------- 一轮扫描 ----------

func runAlertRound(now time.Time) int {
	return runAlertRoundForce(now, false)
}

// runAlertRoundForce force=true 是"人在面板上亲手点的现在查一遍"：
// 免打扰只管自动那一轮，人自己点的不挡——半夜点测试还要等早上才发，那才叫坑。
func runAlertRoundForce(now time.Time, force bool) int {
	alertRoundMu.Lock()
	defer alertRoundMu.Unlock()

	cur := collectAlerts()
	setAlertCache(cur, now)

	_, _, _, _, _, conf := alertSnapshot()
	if !conf.Enabled {
		return 0
	}
	if !force && conf.inQuiet(now) {
		// 免打扰时段：页面上的红黄条照常更新（打开面板就看得见），只是不往外发。
		// 关键是不动 alertState——一旦把"已通知"记下去，这段攒着的问题就再也不会发出去了。
		// 等过了这个时段，下一轮扫到同样的东西，还是第一次，照样一条消息出去。
		return 0
	}
	st := loadAlertState()
	events := reconcile(st, cur, now, alertCooldown)
	saveAlertState(st)
	if len(events) == 0 {
		return 0
	}
	subject, body := alertMessage(events)
	deliverAlert(conf, subject, body)
	return len(events)
}

// deliverAlert 把消息往每个开了的渠道各发一份。一个渠道挂了不影响别的。
func deliverAlert(conf alertConf, subject, body string) {
	if hook := conf.Webhook; hook != "" {
		if err := postWebhook(hook, subject+"\n\n"+body); err != nil {
			log.Printf("[alert] 推送到 webhook 失败: %v", err)
		}
	}
	if c := conf.Mail; c.ready() {
		if err := sendMailConf(c, subject, body); err != nil {
			log.Printf("[alert] 邮件发送失败: %v", err)
		}
	}
}

// startAlertLoop 后台常驻。启动后先等一分钟，让服务和数据都稳定下来。
func startAlertLoop() {
	safeGo("告警常驻循环", func() {
		timer := time.NewTimer(alertBootDelay)
		defer timer.Stop()
		for {
			<-timer.C
			// 单轮检查出意外只跳过这一轮，不能让整个告警循环停摆
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("本轮告警检查 panic，已跳过等下一轮：%v", r)
					}
				}()
				n := runAlertRound(time.Now())
				if n > 0 {
					log.Printf("[alert] 本轮发出 %d 条通知", n)
				}
			}()
			timer.Reset(alertTick)
		}
	})
}

// ---------- 配置读取 ----------

func alertEnabled() bool {
	if db == nil {
		return true
	}
	return db.getSetting("alert_enabled") != "0"
}

func alertDiskWarnPct() int {
	if db == nil {
		return alertDiskWarn
	}
	if v, err := strconv.Atoi(strings.TrimSpace(db.getSetting("alert_disk_percent"))); err == nil && v >= 50 && v <= 99 {
		return v
	}
	return alertDiskWarn
}

func alertCertWarnDays() int {
	if db == nil {
		return alertCertWarn
	}
	if v, err := strconv.Atoi(strings.TrimSpace(db.getSetting("alert_cert_days"))); err == nil && v >= 1 && v <= 90 {
		return v
	}
	return alertCertWarn
}

// ---------- 免打扰时段 ----------
//
// 半夜磁盘满了照样往群里发，手机一响人就醒了，第二天还上班。
// 这里只管"自动发"：时段内只更新面板上的红黄条，不往外发、也不记"已通知"。
// 记了就等于把这批问题吞掉，过了时段也不会补发——所以宁可不记。

const alertQuietKey = "alert_quiet"

// parseQuiet 认 "23:00-07:00"。全角冒号、波浪号、"到"、"至" 都当分隔符，
// 用户手打这几种最多。起点等于终点直接判无效（分不出是要静音还是全天开着）。
func parseQuiet(s string) (start, end int, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, false
	}
	s = strings.ReplaceAll(s, "：", ":")
	s = strings.NewReplacer("~", "-", "～", "-", "至", "-", "到", "-", "—", "-", "–", "-").Replace(s)
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	a, okA := parseClock(parts[0])
	b, okB := parseClock(parts[1])
	if !okA || !okB || a == b {
		return 0, 0, false
	}
	return a, b, true
}

// parseClock "7:00" / "07:00" / "7" 都认，返回当天第几分钟。
func parseClock(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	hPart, mPart := s, "0"
	if i := strings.Index(s, ":"); i >= 0 {
		hPart, mPart = s[:i], s[i+1:]
	}
	h, err := strconv.Atoi(strings.TrimSpace(hPart))
	if err != nil || h < 0 || h > 23 {
		return 0, false
	}
	m, err := strconv.Atoi(strings.TrimSpace(mPart))
	if err != nil || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// quietContains 分钟数在不在区间里。起点比终点大就是跨零点（23:00-07:00）。
func quietContains(start, end, min int) bool {
	if start < end {
		return min >= start && min < end
	}
	return min >= start || min < end
}

func clockText(min int) string {
	return fmt.Sprintf("%02d:%02d", min/60, min%60)
}

// alertQuietSetting 原样读设置（handler 里用；后台线程请用 alertSnapshot 里那份）。
func alertQuietSetting() string {
	if db == nil {
		return ""
	}
	return strings.TrimSpace(db.getSetting(alertQuietKey))
}

// alertQuietText 页面显示用：配上就回 "23:00-07:00"，没配回空串。
func alertQuietText() (text string, nowIn bool) {
	st, en, ok := parseQuiet(alertQuietSetting())
	if !ok {
		return "", false
	}
	n := time.Now()
	return clockText(st) + "-" + clockText(en), quietContains(st, en, n.Hour()*60+n.Minute())
}

func alertWebhook() string {
	if db == nil {
		return ""
	}
	return strings.TrimSpace(db.getSetting("alert_webhook"))
}

// ---------- Webhook ----------
//
// 国内用得多的是三个机器人，报文格式各不相同。按地址认，认不出就发一个通用 JSON，
// 自己写的接什么都行。

func webhookBody(url, text string) ([]byte, string) {
	switch {
	case strings.Contains(url, "open.feishu.cn"), strings.Contains(url, "open.larksuite.com"):
		return mustJSON(map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": text},
		}), "application/json"
	case strings.Contains(url, "oapi.dingtalk.com"):
		return mustJSON(map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": text},
		}), "application/json"
	case strings.Contains(url, "qyapi.weixin.qq.com"):
		return mustJSON(map[string]any{
			"msgtype": "text",
			"text":    map[string]any{"content": text},
		}), "application/json"
	}
	return mustJSON(map[string]any{"text": text, "subject": brandName() + "告警"}), "application/json"
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func postWebhook(hook, text string) error {
	if !strings.HasPrefix(hook, "https://") && !strings.HasPrefix(hook, "http://") {
		return fmt.Errorf("地址必须以 http:// 或 https:// 开头")
	}
	body, ct := webhookBody(hook, text)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(hook, ct, bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 只读前 4KB 回话：机器人一般会回 {"code":0}，出问题时这段就是原因
	back, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("对方返回 %d：%s", resp.StatusCode, clipText(string(back), 200))
	}
	// 飞书/钉钉/企微的坑：HTTP 200 但 body 里 code 不是 0，其实是失败
	var r struct {
		Code    *int   `json:"code"`
		ErrCode *int   `json:"errcode"`
		Msg     string `json:"msg"`
		ErrMsg  string `json:"errmsg"`
	}
	if json.Unmarshal(back, &r) == nil {
		if r.Code != nil && *r.Code != 0 {
			return fmt.Errorf("对方拒收（code=%d）：%s", *r.Code, clipText(firstNonEmpty(r.Msg, string(back)), 200))
		}
		if r.ErrCode != nil && *r.ErrCode != 0 {
			return fmt.Errorf("对方拒收（errcode=%d）：%s", *r.ErrCode, clipText(firstNonEmpty(r.ErrMsg, string(back)), 200))
		}
	}
	return nil
}

func firstNonEmpty(items ...string) string {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// ---------- 邮件 ----------

type mailConf struct {
	Server string
	Port   int
	User   string
	Pass   string
	From   string
	To     string
	Mode   string // ssl / starttls / plain
}

func loadMailConf() mailConf {
	if db == nil {
		return mailConf{}
	}
	c := mailConf{
		Server: strings.TrimSpace(db.getSetting("alert_mail_server")),
		User:   strings.TrimSpace(db.getSetting("alert_mail_user")),
		Pass:   db.getSetting("alert_mail_pass"),
		From:   strings.TrimSpace(db.getSetting("alert_mail_from")),
		To:     strings.TrimSpace(db.getSetting("alert_mail_to")),
		Mode:   strings.ToLower(strings.TrimSpace(db.getSetting("alert_mail_mode"))),
	}
	if p, err := strconv.Atoi(strings.TrimSpace(db.getSetting("alert_mail_port"))); err == nil {
		c.Port = p
	}
	// 连服务器都没填，就不要猜端口和加密方式：页面上会显示成"已经配成 25 端口不加密"，
	// 让人以为填好了，其实一封信也发不出去。
	if c.Server == "" {
		return c
	}
	if c.Port == 0 {
		if c.Mode == "ssl" {
			c.Port = 465
		} else if c.Mode == "starttls" {
			c.Port = 587
		} else {
			c.Port = 25
		}
	}
	// 没写模式就按端口猜，省得用户还要懂这个
	if c.Mode == "" {
		switch c.Port {
		case 465:
			c.Mode = "ssl"
		case 587:
			c.Mode = "starttls"
		default:
			c.Mode = "plain"
		}
	}
	if c.From == "" {
		c.From = c.User
	}
	return c
}

func (c mailConf) ready() bool {
	return c.Server != "" && c.To != "" && c.From != ""
}

// 只允许 ASCII 的邮件地址；带逗号/分号/换行的直接拒，防止拿它往报文里注入头。
func validMailbox(s string) bool {
	if s == "" || len(s) > 254 {
		return false
	}
	if strings.ContainsAny(s, "\r\n,;<>\" \\") {
		return false
	}
	at := strings.Index(s, "@")
	return at > 0 && at < len(s)-1 && strings.Contains(s[at+1:], ".")
}

func sendMailConf(c mailConf, subject, body string) error {
	if !c.ready() {
		return fmt.Errorf("邮件配置不全")
	}
	return sendMailTo(c, c.To, subject, body)
}

// sendMailTo 发一封给指定收件人。告警发管理员、到期提醒发客户，都走这一条，
// 免得两套发信代码各错各的。
func sendMailTo(c mailConf, to, subject, body string) error {
	if c.Server == "" || c.From == "" {
		return fmt.Errorf("邮件配置不全")
	}
	if !validMailbox(to) {
		return fmt.Errorf("收件地址不像个邮箱：%s", to)
	}
	if !validMailbox(c.From) {
		return fmt.Errorf("发件地址不像个邮箱：%s", c.From)
	}
	addr := net.JoinHostPort(c.Server, strconv.Itoa(c.Port))
	msg := buildMail(c.From, to, subject, body)

	var conn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tlsCfg := &tls.Config{ServerName: c.Server, MinVersion: tls.VersionTLS12}
	if c.Mode == "ssl" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("连不上邮件服务器 %s：%w", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	client, err := smtp.NewClient(conn, c.Server)
	if err != nil {
		return fmt.Errorf("跟邮件服务器打招呼失败：%w", err)
	}
	defer client.Close()

	if c.Mode != "ssl" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("加密通道没建起来：%w", err)
			}
		} else if c.User != "" {
			// 明文还带密码 = 把密码白送给路上每一个人。宁可不发。
			return fmt.Errorf("这台服务器不支持加密（STARTTLS），填了账号密码就不能这么发。请改用 465 或 587 端口")
		}
	}
	if c.User != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return fmt.Errorf("邮件服务器不支持密码登录，请检查账号是否需要「授权码」而不是登录密码")
		}
		if err := client.Auth(smtp.PlainAuth("", c.User, c.Pass, c.Server)); err != nil {
			return fmt.Errorf("账号密码没通过：%w（很多国内邮箱要用「授权码」，不是登录密码）", err)
		}
	}
	if err := client.Mail("<" + c.From + ">"); err != nil {
		return fmt.Errorf("发件人被拒：%w", err)
	}
	if err := client.Rcpt("<" + to + ">"); err != nil {
		return fmt.Errorf("收件人被拒：%w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("开始发正文失败：%w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("正文没发完：%w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("收尾失败：%w", err)
	}
	return client.Quit()
}

// buildMail 手拼报文。中文标题必须编码，不然一堆邮箱会显示成乱码。
func buildMail(from, to, subject, body string) []byte {
	var b bytes.Buffer
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + encodeHeader(subject) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return b.Bytes()
}

func encodeHeader(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

// ---------- HTTP 接口 ----------

func alertCheckedAt(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Format("2006-01-02 15:04:05")
}

func apiAlerts(w http.ResponseWriter, r *http.Request) {
	// 只读缓存，绝不在这里现场扫描：扫描要连每个站点，站点多的时候能把页面
	// 拖到十几秒。缓存是空的就老实说"还在查"，前端自己去触发一次。
	items, at := currentAlerts()
	overall := stOK
	for _, it := range items {
		if it.Level == stError {
			overall = stError
			break
		}
		if it.Level == stWarn {
			overall = stWarn
		}
	}
	c := loadMailConf()
	// 令牌调用（AI、脚本）只给"有没有配"，不给具体地址：
	// 飞书/钉钉机器人的地址里就带着能往群里发东西的钥匙。
	quietText, quietIn := alertQuietText()
	byToken := strings.HasPrefix(sessionOf(r).Username, "api:")
	hook, srv, usr, to := alertWebhook(), c.Server, c.User, c.To
	if byToken {
		hook, srv, usr, to = "", "", "", ""
	}
	okJSON(w, map[string]any{
		"items":         items,
		"overall":       overall,
		"checked_at":    alertCheckedAt(at),
		"enabled":       alertEnabled(),
		"disk_percent":  alertDiskWarnPct(),
		"cert_days":     alertCertWarnDays(),
		"webhook_on":    alertWebhook() != "",
		"webhook":       hook,
		"mail_on":       c.ready(),
		"mail_server":   srv,
		"mail_port":     c.Port,
		"mail_user":     usr,
		"mail_pass_set": c.Pass != "",
		"mail_mode":     c.Mode,
		"mail_to":       to,
		"mail_from":     c.From,
		"quiet":         quietText,
		"quiet_in":      quietIn,
	}, "")
}

func apiAlertsSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	// 跟面板设置一个道理：一次可能带一大堆字段，以前边验边写，
	// 中间第 4 项不合格就 return，前 3 项已经进台账——用户看到"保存失败"，
	// 刷新却发现一半生效了，不知道该信哪一句。现在先全部验完攒进 writes，
	// 有一项不过就整体拒绝、一个字节不动，全过才一次性落库。
	writes := map[string]string{}
	if v, ok := m["enabled"]; ok {
		if b, ok := v.(bool); ok {
			if b {
				writes["alert_enabled"] = "1"
			} else {
				writes["alert_enabled"] = "0"
			}
		}
	}
	if v := strings.TrimSpace(strVal(m, "disk_percent")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 50 || n > 99 {
			failJSON(w, "磁盘提醒线要在 50 到 99 之间；这一次什么都没改", 1)
			return
		}
		writes["alert_disk_percent"] = strconv.Itoa(n)
	}
	if v := strings.TrimSpace(strVal(m, "cert_days")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			failJSON(w, "证书提前提醒天数要在 1 到 90 之间；这一次什么都没改", 1)
			return
		}
		writes["alert_cert_days"] = strconv.Itoa(n)
	}
	if _, ok := m["quiet"]; ok {
		q := strings.TrimSpace(strVal(m, "quiet"))
		if q == "" {
			writes[alertQuietKey] = ""
		} else {
			st, en, ok := parseQuiet(q)
			if !ok {
				failJSON(w, "免打扰时段要写成「23:00-07:00」这样，起点和终点不能一样；不分免打扰就留空；这一次什么都没改", 1)
				return
			}
			// 存回规范样子：7:0 这种草稿也归一成 07:00
			writes[alertQuietKey] = clockText(st) + "-" + clockText(en)
		}
	}
	if _, ok := m["webhook"]; ok {
		hook := strings.TrimSpace(strVal(m, "webhook"))
		if hook != "" && !strings.HasPrefix(hook, "https://") && !strings.HasPrefix(hook, "http://") {
			failJSON(w, "webhook 地址要以 http:// 或 https:// 开头（从机器人设置里复制那个完整网址）；这一次什么都没改", 1)
			return
		}
		writes["alert_webhook"] = hook
	}
	// 邮件：传了字段才改，空字符串表示"清空"，密码留空表示"不改"
	for _, k := range []string{"alert_mail_server", "alert_mail_user", "alert_mail_to", "alert_mail_from"} {
		short := strings.TrimPrefix(k, "alert_mail_")
		if _, ok := m[short]; ok {
			writes[k] = strings.TrimSpace(strVal(m, short))
		}
	}
	if _, ok := m["mail_port"]; ok {
		p := strings.TrimSpace(strVal(m, "mail_port"))
		if p != "" {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				failJSON(w, "邮件端口不对；这一次什么都没改", 1)
				return
			}
		}
		writes["alert_mail_port"] = p
	}
	if _, ok := m["mail_mode"]; ok {
		mode := strings.ToLower(strings.TrimSpace(strVal(m, "mail_mode")))
		switch mode {
		case "", "ssl", "starttls", "plain":
			writes["alert_mail_mode"] = mode
		default:
			failJSON(w, "加密方式只有三种：SSL、STARTTLS、不加密；这一次什么都没改", 1)
			return
		}
	}
	if v, ok := m["mail_pass"]; ok {
		if s, _ := v.(string); s != "" {
			writes["alert_mail_pass"] = s
		}
	}
	if b, _ := m["mail_pass_clear"].(bool); b {
		writes["alert_mail_pass"] = ""
	}
	// 校验都过了，这里才开始动台账
	for k, v := range writes {
		db.setSetting(k, v)
	}
	db.logOp(sessionOf(r).Username, "修改告警设置", "")
	okJSON(w, nil, "告警设置已保存")
}

func apiAlertsTest(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	which := strings.TrimSpace(strVal(m, "channel"))
	subject := brandName() + "：这是一条测试通知"
	body := "收到这条，说明告警通道是通的。\n\n以后服务器出事（磁盘快满、证书要过期、网站打不开），就会用这个通道告诉你。\n\n（这条是你在面板上点「发测试」触发的，不是真出事）"
	switch which {
	case "webhook":
		hook := alertWebhook()
		if hook == "" {
			failJSON(w, "还没填 webhook 地址", 1)
			return
		}
		if err := postWebhook(hook, subject+"\n\n"+body); err != nil {
			failJSON(w, "没发出去："+err.Error(), 1)
			return
		}
		okJSON(w, nil, "测试消息发出去了，去群里看看有没有")
	case "mail":
		c := loadMailConf()
		if !c.ready() {
			failJSON(w, "邮件还没配全（服务器、收件人必填）", 1)
			return
		}
		if err := sendMailConf(c, subject, body); err != nil {
			failJSON(w, "没发出去："+err.Error(), 1)
			return
		}
		okJSON(w, nil, "测试邮件发出去了，去收件箱看看（可能进垃圾箱）")
	case "all", "":
		var errs []string
		if hook := alertWebhook(); hook != "" {
			if err := postWebhook(hook, subject+"\n\n"+body); err != nil {
				errs = append(errs, "webhook："+err.Error())
			}
		}
		if c := loadMailConf(); c.ready() {
			if err := sendMailConf(c, subject, body); err != nil {
				errs = append(errs, "邮件："+err.Error())
			}
		}
		if len(errs) > 0 {
			failJSON(w, "有的没发出去："+strings.Join(errs, "；"), 1)
			return
		}
		okJSON(w, nil, "测试消息发出去了")
	default:
		failJSON(w, "不知道要测哪个通道", 1)
	}
}

func apiAlertsScan(w http.ResponseWriter, r *http.Request) {
	n := runAlertRoundForce(time.Now(), true)
	items, at := currentAlerts()
	msg := "查完了"
	if _, in := alertQuietText(); in {
		if n > 0 {
			msg = "查完了。现在虽然在免打扰时段里，这次是你亲手点的，照样发出来了"
		} else {
			msg = "查完了。现在是免打扰时段，自动那一轮不会往外发，面板上照样能看到红黄条"
		}
	}
	okJSON(w, map[string]any{
		"items": items, "checked_at": alertCheckedAt(at), "notified": n,
	}, msg)
}
