package panel

// 流量账的测试。这几处最容易出错，也最容易没人发现：
//   1) 网卡计数被当成"从零开始"——开机以来几十 G 全算进这个月，页面直接吓人
//   2) 日志读了两遍——同一段算了两次，分账越跑越离谱
//   3) 半行被算进去——日志正写着，读了半截，下一轮又从这半截开头重读，重复记
//   4) 跨月不清零——12 月的量和 1 月的叠在一起

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var errFake = errors.New("读不到")

func TestParseNetDev(t *testing.T) {
	text := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000       10    0    0    0     0          0         0     1000       10    0    0    0     0       0          0
  eth0: 500000     400    0    0    0     0          0         0   900000     300    0    0    0     0       0          0
docker0: 123        2    0    0    0     0          0         0      456       2    0    0    0     0       0          0
`
	got := parseNetDev(text)
	if got["lo"] != 1000 || got["eth0"] != 900000 || got["docker0"] != 456 {
		t.Fatalf("解析不对：%+v", got)
	}
	// 缺字段的行不能崩、不能进结果
	if _, ok := parseNetDev("eth0: 1 2 3\n")["eth0"]; ok {
		t.Fatal("字段不全的行不该被采用")
	}
	if len(parseNetDev("")) != 0 {
		t.Fatal("空输入应该是空结果")
	}
}

func TestTrafficInternalIface(t *testing.T) {
	for _, n := range []string{"lo", "docker0", "br-abc", "veth123", "virbr0", "tun0", "cni0"} {
		if !trafficInternalIface(n) {
			t.Errorf("%s 应该算内部网卡", n)
		}
	}
	for _, n := range []string{"eth0", "ens3", "enp1s0", "wlan0"} {
		if trafficInternalIface(n) {
			t.Errorf("%s 是对外网卡，不该被排除", n)
		}
	}
}

func TestParseAccessBytes(t *testing.T) {
	cases := []struct {
		line string
		want int64
	}{
		{`1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a.png HTTP/1.1" 200 12345 "-" "curl/8.0"`, 12345},
		{`1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET / HTTP/1.1" 304 0 "-" "Mozilla/5.0"`, 0},
		{`1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /x HTTP/1.1" 200 - "-" "curl"`, 0},
		{`1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a b c HTTP/1.1" 200 987 "-" "x"`, 987}, // request 里带空格
		{`garbage line without quotes`, 0},
		{``, 0},
		{`"GET / HTTP/1.1" 200`, 0}, // 后面缺字节字段
	}
	for _, c := range cases {
		if got := parseAccessBytes([]byte(c.line)); got != c.want {
			t.Errorf("%q：算出 %d，应该 %d", c.line, got, c.want)
		}
	}
}

// 网卡差值：首次只记基线不留历史账；正常涨；重启归零不当成负流量
func TestTrafficTickDelta(t *testing.T) {
	old := trafficOutBytes
	defer func() { trafficOutBytes = old }()

	var seq []int64
	trafficOutBytes = func() (int64, string, error) {
		v := seq[0]
		seq = seq[1:]
		return v, "eth0", nil
	}
	seq = []int64{1000, 1500, 200, 400} // 首次、+500、重启、+200
	st := newTrafficState("2026-12")
	nowT := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)

	trafficTickLocked(st, nil, nowT) // 首次：只记基线
	if st.TotalOut != 0 {
		t.Fatalf("第一次不该记账，实际 %d", st.TotalOut)
	}
	trafficTickLocked(st, nil, nowT) // +500
	trafficTickLocked(st, nil, nowT) // 重启，计数变小：不记
	trafficTickLocked(st, nil, nowT) // +200
	if st.TotalOut != 700 {
		t.Fatalf("应该有 700，实际 %d", st.TotalOut)
	}
	if st.DayBytes["2026-12-18"] != 700 {
		t.Fatalf("按天的账不对：%+v", st.DayBytes)
	}
	if st.LastTx != 400 {
		t.Fatalf("基线没跟上：%d", st.LastTx)
	}
}

// 跨月：总量、按天的账、分站字节都要清；日志进度和网卡基线保留
func TestTrafficMonthRoll(t *testing.T) {
	st := &trafficState{
		Month:    "2026-11",
		TotalOut: 999,
		LastTx:   123456,
		DayBytes: map[string]int64{"2026-11-30": 999},
		Sites:    map[string]*siteTraffic{"a": {Offset: 4096, Bytes: 777}},
	}
	st.rollMonthLocked("2026-12")
	if st.TotalOut != 0 || len(st.DayBytes) != 0 {
		t.Fatalf("总量和按天的账没清：%+v", st)
	}
	if st.Sites["a"].Bytes != 0 {
		t.Fatalf("分站字节没清：%+v", st.Sites["a"])
	}
	if st.Sites["a"].Offset != 4096 {
		t.Fatal("日志进度不该清——清了 1 号要把整本日志重读一遍")
	}
	if st.LastTx != 123456 {
		t.Fatal("网卡基线不该清——网卡计数器本身是连续累加的")
	}
}

// 日志增量：读两遍不能重复；追加后只算新的
func TestTrafficReadLogIncremental(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.log")
	line := `1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a HTTP/1.1" 200 1000 "-" "x"` + "\n"
	if err := os.WriteFile(path, []byte(line+line), 0o644); err != nil {
		t.Fatal(err)
	}
	var prev *siteTraffic
	got, off, ok := trafficReadLog(path, prev)
	if !ok || got != 2000 {
		t.Fatalf("第一遍应该读到 2000，实际 %d ok=%v", got, ok)
	}
	prev = &siteTraffic{Offset: off}
	got2, off2, ok2 := trafficReadLog(path, prev)
	if !ok2 || got2 != 0 || off2 != off {
		t.Fatalf("没新增却读出了东西：%d off=%d", got2, off2)
	}
	// 追加一行
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString(line)
	_ = f.Close()
	prev = &siteTraffic{Offset: off2}
	got3, _, _ := trafficReadLog(path, prev)
	if got3 != 1000 {
		t.Fatalf("追加一行该算 1000，实际 %d", got3)
	}
}

// 日志轮转：新文件比记下的位置短，要能从头读
func TestTrafficReadLogRotate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.log")
	line := `1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a HTTP/1.1" 200 5000 "-" "x"` + "\n"
	if err := os.WriteFile(path, []byte(line+line+line), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := &siteTraffic{Offset: 100000, Bytes: 1} // 假装记了个很大的位置
	got, off, ok := trafficReadLog(path, prev)
	if !ok || got != 15000 {
		t.Fatalf("轮转后该从头读满 15000，实际 %d ok=%v", got, ok)
	}
	if off != int64(len(line)*3) {
		t.Fatalf("offset 应该停在全行末尾 %d，实际 %d", len(line)*3, off)
	}
}

// 半行不能算，也不能让 offset 越过它
func TestTrafficReadLogHalfLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.log")
	full := `1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a HTTP/1.1" 200 1000 "-" "x"` + "\n"
	half := `1.2.3.4 - - [18/Dec/2026:10:00:01 +0800] "GET /b HTTP/1.1" 200 700 "-" "x"`
	if err := os.WriteFile(path, []byte(full+half), 0o644); err != nil {
		t.Fatal(err)
	}
	got, off, ok := trafficReadLog(path, nil)
	if !ok || got != 1000 {
		t.Fatalf("只该算完整那行 1000，实际 %d ok=%v", got, ok)
	}
	if off != int64(len(full)) {
		t.Fatalf("offset 该停在完整行末尾 %d，实际 %d", len(full), off)
	}
	// 日志把半行写完了，下一轮要能接着算
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("\n")
	_ = f.Close()
	got2, off2, _ := trafficReadLog(path, &siteTraffic{Offset: off})
	if got2 != 700 {
		t.Fatalf("补齐之后该算 700，实际 %d", got2)
	}
	if off2 != int64(len(full)+len(half)+1) {
		t.Fatalf("offset 没走到文件尾：%d", off2)
	}
}

func TestTrafficEstimate(t *testing.T) {
	const gb = int64(1) << 30
	// 18 号 12 点 = 过了 17.5 天，本月 31 天
	nowT := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	est, ok := trafficEstimateGB(gb, nowT)
	if !ok {
		t.Fatal("18 号应该给预估")
	}
	want := 1.0 / 17.5 * 31
	if est < want-0.05 || est > want+0.05 {
		t.Fatalf("预估 %.2f，应该约 %.2f", est, want)
	}
	// 2 号：不满 3 天，不给数
	if _, ok := trafficEstimateGB(gb, time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)); ok {
		t.Fatal("月初两天不该给月底预估（3 天乘 30 是忽悠人）")
	}
	// 2 月天数要对
	days := trafficDaysInMonth(time.Date(2026, 2, 5, 0, 0, 0, 0, time.Local))
	if days != 28 {
		t.Fatalf("2026 年 2 月该是 28 天，算成 %d", days)
	}
}

// 汇总：没填流量包不算百分比；填了才算；分站按大小排
func TestTrafficSummary(t *testing.T) {
	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = oldDB }()

	oldCur := trafficCur
	defer func() { trafficCur = oldCur }()

	month := time.Now().Format("2006-01")
	trafficCur = trafficState2(month, 2<<30, map[string]*siteTraffic{
		"big":  {Bytes: 3 << 29}, // 1.5G
		"mid":  {Bytes: 1 << 29}, // 0.5G
		"idle": {Bytes: 0},
	})

	got := trafficSummary()
	if _, has := got["percent"]; has {
		t.Fatal("没填流量包就不该给百分比（没分母别硬算）")
	}
	if got["limit_gb"].(int) != -1 {
		t.Fatalf("没填时 limit_gb 该是 -1：%v", got["limit_gb"])
	}
	sites := got["sites"].([]map[string]any)
	if len(sites) != 2 || sites[0]["name"] != "big" {
		t.Fatalf("分站该按大小排且去掉 0 的：%+v", sites)
	}

	// 填 4G 上限：2G 用量 = 50%
	db.Settings[setUploadFlowGB] = "4"
	got = trafficSummary()
	if got["limit_gb"].(int) != 4 {
		t.Fatalf("上限该是 4：%v", got["limit_gb"])
	}
	if pc := got["percent"].(float64); pc < 49.9 || pc > 50.1 {
		t.Fatalf("2G/4G 该是 50%%，算出 %.1f", pc)
	}

	// 填 0 = 不限：不提百分比
	db.Settings[setUploadFlowGB] = "0"
	if _, has := trafficSummary()["percent"]; has {
		t.Fatal("不限流量时不该算百分比")
	}
}

// 小工具：造一本指定月份的账
func trafficState2(month string, total int64, sites map[string]*siteTraffic) *trafficState {
	st := newTrafficState(month)
	st.TotalOut = total
	st.Sites = sites
	return st
}

// 第一次启用：历史日志不能算成"这个月的量"，只记当前位置
func TestTrafficFirstSightSkipsHistory(t *testing.T) {
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = oldRoot }()

	oldOut := trafficOutBytes
	trafficOutBytes = func() (int64, string, error) { return 0, "", errFake }
	defer func() { trafficOutBytes = oldOut }()

	dir := siteLogDirPath()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a HTTP/1.1" 200 8888 "-" "x"` + "\n"
	hist := line + line + line
	path := filepath.Join(dir, "mysite.log")
	if err := os.WriteFile(path, []byte(hist), 0o644); err != nil {
		t.Fatal(err)
	}

	st := newTrafficState("2026-12")
	nowT := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	trafficTickLocked(st, []string{"mysite"}, nowT)
	if st.Sites["mysite"] == nil {
		t.Fatal("首次该把位置记下来")
	}
	if st.Sites["mysite"].Bytes != 0 {
		t.Fatalf("首次不该统计历史日志，实际 %d", st.Sites["mysite"].Bytes)
	}
	if st.Sites["mysite"].Offset != int64(len(hist)) {
		t.Fatalf("位置该停在文件尾 %d，实际 %d", len(hist), st.Sites["mysite"].Offset)
	}

	// 之后新写一行，才该算
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString(line)
	_ = f.Close()
	trafficTickLocked(st, []string{"mysite"}, nowT)
	if st.Sites["mysite"].Bytes != 8888 {
		t.Fatalf("新写的一行该算 8888，实际 %d", st.Sites["mysite"].Bytes)
	}
}

// 账本里网卡基线是 0（文件丢过、被清过）：当首次处理，不能把开机以来的量全算上
func TestTrafficZeroBaselineIsFirstSight(t *testing.T) {
	oldOut := trafficOutBytes
	trafficOutBytes = func() (int64, string, error) { return 99999999, "eth0", nil }
	defer func() { trafficOutBytes = oldOut }()

	st := newTrafficState("2026-12")
	st.LastAt = time.Now().Unix() // 有采样时间，但基线是 0
	trafficTickLocked(st, nil, time.Now())
	if st.TotalOut != 0 {
		t.Fatalf("基线为 0 时不该记账，实际 %d", st.TotalOut)
	}
	if st.LastTx != 99999999 {
		t.Fatalf("基线该更新，实际 %d", st.LastTx)
	}
}

// 分站占比的分母必须是"网站合计"，不能拿整机总账：
// 总账里含系统更新、备份外传，还可能有钱没进网站；拿它做分母会算出 37000% 这种鬼数。
func TestTrafficSitePercentUsesSiteSum(t *testing.T) {
	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = oldDB }()
	oldCur := trafficCur
	defer func() { trafficCur = oldCur }()

	month := time.Now().Format("2006-01")
	// 网站发了 60MB，整机总账只有 200KB（全走内网访问）
	trafficCur = trafficState2(month, 200*1024, map[string]*siteTraffic{
		"demo1": {Bytes: 60 << 20},
		"real2": {Bytes: 20 << 20},
	})
	got := trafficSummary()
	sites := got["sites"].([]map[string]any)
	if sites[0]["name"] != "demo1" {
		t.Fatalf("排序不对：%+v", sites)
	}
	if pc := sites[0]["percent"].(float64); pc < 74.9 || pc > 75.1 {
		t.Fatalf("60/(60+20) 该是 75%%，算出 %.1f", pc)
	}
	if got["sites_total"].(int64) != 80<<20 {
		t.Fatalf("网站合计不对：%v", got["sites_total"])
	}
}
