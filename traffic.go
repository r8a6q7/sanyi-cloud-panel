package main

// 流量账：面板自己数「这个月往外发了多少」。
//
// 为什么不去云厂商问：流量包是账号里的商品，机器上没有任何文件写着它，
// 要读只能拿 API 密钥去查——那等于把云账号钥匙交给面板。所以口径定死：
// 上限让人填一次（upload_flow_gb），用量自己数，一个密钥都不碰。
//
// 数的是「出流量」：从服务器发到别人电脑/手机的那些字节。云主机按这个计费，
// 进来的不算钱，所以只听网卡的 tx，不听 rx。
//
// 只算默认路由那张网卡的：lo、docker 网桥、veth 都是机器内部的搬运，
// 算进来纯属吓人（docker 拉个镜像能报出几十 G"流量"）。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	trafficFileName = "traffic.json"
	trafficEvery    = 60 * time.Second
	// 一次最多往后读这么多日志。剩下的下一分钟接着读，不能让一个疯站把面板卡住。
	trafficLogChunk = 8 << 20
	// 本月不满这么多天，不给月底预估——3 天的数乘 30 是忽悠人。
	trafficEstimateMinDays = 3.0
)

// siteTraffic 一个站的日志进度和本月发出量。
// Offset 跨月保留（日志文件是连续的），Bytes 每月清零。
type siteTraffic struct {
	Offset int64 `json:"offset"`
	Bytes  int64 `json:"bytes"`
}

// trafficState 就是那本账，整本落在 DataDir/traffic.json 里。
type trafficState struct {
	Month    string                  `json:"month"`     // 2026-12
	TotalOut int64                   `json:"total_out"` // 本月出流量（字节）
	LastTx   int64                   `json:"last_tx"`   // 上次读到的网卡累计 tx
	LastAt   int64                   `json:"last_at"`   // 上次采样时间（unix 秒）
	DayBytes map[string]int64        `json:"day_bytes"` // 本月每天的量
	Sites    map[string]*siteTraffic `json:"sites"`
}

var (
	trafficMu  sync.Mutex
	trafficCur *trafficState
)

// trafficPath 账本文件。DataDir 可能被测试改来改去，所以每次现算。
func trafficPath() string { return filepath.Join(DataDir, trafficFileName) }

// newTrafficState 一本空账。
func newTrafficState(month string) *trafficState {
	return &trafficState{
		Month:    month,
		DayBytes: map[string]int64{},
		Sites:    map[string]*siteTraffic{},
	}
}

// loadTrafficLocked 读账本，读不出来就当新账开一本（不能因为账本坏了让面板起不来）。
// 调用方必须已经拿着 trafficMu。
func loadTrafficLocked(month string) *trafficState {
	if trafficCur != nil && trafficCur.Month == month {
		return trafficCur
	}
	st := newTrafficState(month)
	if raw, err := os.ReadFile(trafficPath()); err == nil && len(raw) > 0 {
		var got trafficState
		if json.Unmarshal(raw, &got) == nil {
			if got.DayBytes == nil {
				got.DayBytes = map[string]int64{}
			}
			if got.Sites == nil {
				got.Sites = map[string]*siteTraffic{}
			}
			st = &got
		}
	}
	st.rollMonthLocked(month)
	trafficCur = st
	return st
}

// rollMonthLocked 跨月清零。网卡计数器本身不清（它是开机的累计值），
// 只清我们自己的账；日志 offset 也保留，不然 1 号那天要把整本日志重读一遍。
func (st *trafficState) rollMonthLocked(month string) {
	if st.Month == month {
		return
	}
	st.Month = month
	st.TotalOut = 0
	st.DayBytes = map[string]int64{}
	for _, s := range st.Sites {
		s.Bytes = 0
	}
}

// saveTrafficLocked 落盘。写失败不抛给调用方：账本轮丢一点，总比让面板崩了强。
func saveTrafficLocked(st *trafficState) {
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		return
	}
	_ = atomicWritePlain(trafficPath(), raw, 0o600)
}

// trafficInternalIface 内部网卡：这些接口上的字节是机器自己搬来搬去，不算对外流量。
func trafficInternalIface(name string) bool {
	if name == "lo" {
		return true
	}
	for _, p := range []string{"docker", "br-", "veth", "virbr", "tun", "tap", "kube", "cni"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// parseNetDev 从 /proc/net/dev 的文本里取每张网卡的 tx 字节。
// 格式：`eth0: 123 456 789 0 0 0 0 0 111 222 333 0 0 0 0 0`
// 冒号前是名字，冒号后第 1 个数是 rx 字节，第 9 个是 tx 字节（都在冒号后数）。
func parseNetDev(text string) map[string]int64 {
	out := map[string]int64{}
	for _, line := range strings.Split(text, "\n") {
		i := strings.Index(line, ":")
		if i <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:i])
		if name == "" {
			continue
		}
		f := strings.Fields(line[i+1:])
		if len(f) < 9 {
			continue
		}
		tx, err := strconv.ParseInt(f[8], 10, 64)
		if err != nil || tx < 0 {
			continue
		}
		out[name] = tx
	}
	return out
}

// defaultRouteIface 默认路由走哪张网卡。读不到就返回空串，由调用方退回"合计"。
func defaultRouteIface() string {
	raw, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n")[1:] {
		f := strings.Fields(line)
		// Iface Destination Gateway Flags ...
		// 默认路由：Destination 全 0，Flags 里带 RTF_UP(0x1) 和 RTF_GATEWAY(0x2)
		if len(f) < 4 || f[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseInt(f[3], 16, 32)
		if err != nil || flags&0x2 == 0 {
			continue
		}
		return f[0]
	}
	return ""
}

// outBytesNow 机器开机以来从默认网卡发出去的总字节。
// 读不到默认路由就退回"所有对外网卡求和"，再读不到就报错（调用方跳过这一轮）。
func outBytesNow() (int64, string, error) {
	raw, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, "", err
	}
	byIface := parseNetDev(string(raw))
	if len(byIface) == 0 {
		return 0, "", fmt.Errorf("网卡计数读不出来")
	}
	if name := defaultRouteIface(); name != "" {
		if v, ok := byIface[name]; ok {
			return v, name, nil
		}
	}
	var sum int64
	for name, v := range byIface {
		if trafficInternalIface(name) {
			continue
		}
		sum += v
	}
	if sum == 0 {
		return 0, "", fmt.Errorf("没有可用的对外网卡")
	}
	return sum, "", nil
}

// 网卡读数抽成变量：测试要能喂一串假数字，真机照旧读 /proc/net/dev。
var trafficOutBytes = outBytesNow

// trafficTickLocked 采一次样：网卡差值 + 各站日志增量，都记进账本。
// 调用方必须已经拿着 trafficMu。
func trafficTickLocked(st *trafficState, sites []string, nowT time.Time) {
	// 1) 网卡差值
	if tx, _, err := trafficOutBytes(); err == nil {
		switch {
		case st.LastAt == 0 || st.LastTx == 0:
			// 第一次：只记基线。不记的话，开机以来的累计全算进这个月。
			st.LastTx = tx
		case tx < st.LastTx:
			// 计数器变小了 = 重启过（或换了网卡）。只更新基线，不记差值。
			st.LastTx = tx
		default:
			delta := tx - st.LastTx
			if delta > 0 {
				st.TotalOut += delta
				day := nowT.Format("2006-01-02")
				st.DayBytes[day] += delta
			}
			st.LastTx = tx
		}
		st.LastAt = nowT.Unix()
	}

	// 2) 各站日志增量
	for _, name := range sites {
		if !safeToken(name) {
			continue
		}
		path, err := siteLogFile(name, "access")
		if err != nil {
			continue
		}
		// 第一次见到这个站：只记当前文件位置，不统计。
		// 不然第一次启用就把日志里几个月的量全算成"这个月跑了多少"，
		// 一开页面就是几十 G，人家以为面板坏了。
		if st.Sites[name] == nil {
			if fi, serr := os.Stat(path); serr == nil && !fi.IsDir() {
				st.Sites[name] = &siteTraffic{Offset: fi.Size()}
			}
			continue
		}
		n, newOffset, ok := trafficReadLog(path, st.Sites[name])
		if !ok {
			continue
		}
		if st.Sites[name] == nil {
			st.Sites[name] = &siteTraffic{}
		}
		st.Sites[name].Offset = newOffset
		st.Sites[name].Bytes += n
	}
}

// trafficDaysElapsed 本月已经过了多少天（带小数）。18 号中午 = 17.5。
func trafficDaysElapsed(nowT time.Time) float64 {
	d := float64(nowT.Day() - 1)
	d += float64(nowT.Hour())/24 + float64(nowT.Minute())/1440
	return d
}

// trafficDaysInMonth 本月多少天。
func trafficDaysInMonth(nowT time.Time) int {
	return time.Date(nowT.Year(), nowT.Month()+1, 0, 0, 0, 0, 0, nowT.Location()).Day()
}

// trafficEstimateGB 照这个速度月底大概多少 G。本月不满 3 天返回 false。
func trafficEstimateGB(totalOut int64, nowT time.Time) (float64, bool) {
	days := trafficDaysElapsed(nowT)
	if days < trafficEstimateMinDays {
		return 0, false
	}
	perDay := float64(totalOut) / days
	est := perDay * float64(trafficDaysInMonth(nowT))
	return est / (1 << 30), true
}

// startTrafficLoop 流量账常驻：启动 30 秒后第一轮，之后每分钟一轮。
// 每轮很便宜（读两个小文件 + 日志增量），所以敢跑这么勤，页面上的数不会太旧。
func startTrafficLoop() {
	safeGo("流量统计", func() {
		time.Sleep(30 * time.Second)
		runTrafficRound(time.Now())
		t := time.NewTicker(trafficEvery)
		defer t.Stop()
		for range t.C {
			runTrafficRound(time.Now())
		}
	})
}

// runTrafficRound 一轮：取站点名（拿短锁），再进流量锁里做 IO。
// 顺序不能反：反了就成了"拿着流量锁去等 storeMu"，备份那边一慢这边就卡。
func runTrafficRound(nowT time.Time) {
	var names []string
	if db != nil {
		storeMu.RLock()
		for _, s := range db.Sites {
			names = append(names, s.Name)
		}
		storeMu.RUnlock()
	}
	trafficMu.Lock()
	defer trafficMu.Unlock()
	st := loadTrafficLocked(nowT.Format("2006-01"))
	trafficTickLocked(st, names, nowT)
	saveTrafficLocked(st)
}

// trafficSummary 给页面用的一份数。自己拿锁，给后台任务和测试用。
func trafficSummary() map[string]any {
	storeMu.RLock()
	defer storeMu.RUnlock()
	return trafficSummaryLocked()
}

// trafficSummaryLocked 同上，但不碰全局锁：调用方必须已经持有 storeMu
// （读锁即可）。REST 的 GET 请求由 storeGuard 统一持读锁，handler 必须走这个版本
// ——在那里再 RLock 是同一把锁重入，碰上写请求排队就卡死。
func trafficSummaryLocked() map[string]any {
	nowT := time.Now()
	trafficMu.Lock()
	st := loadTrafficLocked(nowT.Format("2006-01"))
	total := st.TotalOut
	month := st.Month
	perSite := map[string]int64{}
	for k, v := range st.Sites {
		if v != nil && v.Bytes > 0 {
			perSite[k] = v.Bytes
		}
	}
	trafficMu.Unlock()

	out := map[string]any{
		"month":     month,
		"days":      nowT.Day(),
		"total_out": total,
	}
	if est, ok := trafficEstimateGB(total, nowT); ok {
		out["estimate_gb"] = round1(est)
		out["ready"] = true
	} else {
		out["ready"] = false
	}

	// 上限：管理员填过的月流量。没填（-1）或填 0（不限）都不算百分比。
	limitGB := -1
	if db != nil {
		limitGB = intValOf(db.Settings[setUploadFlowGB])
	}
	if limitGB == 0 {
		limitGB = -1
	}
	out["limit_gb"] = limitGB
	if limitGB > 0 {
		pc := float64(total) / (float64(limitGB) * float64(1<<30)) * 100
		out["percent"] = round1(pc)
	}

	// 分站的占比必须用"网站合计"当分母，不能拿整机总账当分母：
	// 总账含系统更新、备份外传，日志只算网站，两个口径不同。
	// 拿总账做分母会算出 37000% 这种鬼数字（本机自己访问网站时尤其离谱）。
	var siteSum int64
	for _, b := range perSite {
		siteSum += b
	}
	list := make([]map[string]any, 0, len(perSite))
	for name, b := range perSite {
		item := map[string]any{"name": name, "bytes": b}
		if siteSum > 0 {
			item["percent"] = round1(float64(b) / float64(siteSum) * 100)
		}
		list = append(list, item)
	}
	out["sites_total"] = siteSum
	sort.Slice(list, func(i, j int) bool {
		return list[i]["bytes"].(int64) > list[j]["bytes"].(int64)
	})
	if len(list) > 5 {
		list = list[:5]
	}
	out["sites"] = list
	return out
}
