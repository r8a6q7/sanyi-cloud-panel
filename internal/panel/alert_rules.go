package panel

import (
	"sort"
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
	out = append(out, alertUnrecordedDirs()...)
	out = append(out, alertBackupUnreadable()...)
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
