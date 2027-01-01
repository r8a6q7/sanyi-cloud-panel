package panel

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// iptables 规则的"开机还在"。
// 这一块最怕的不是没生效，是**骗人**：页面说已生效、系统里其实没有。
// 所以测试盯三件事：只补自己的规则、危险规则一条都不补、补回来的才算数。

func fwPersistEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldData := DataDir
	DataDir = dir
	t.Cleanup(func() { DataDir = oldData })
	// 台账文件也跟着挪：不然几个测试共用一个 store.json，互相串味
	oldPath := DBPath
	DBPath = filepath.Join(dir, "store.json")
	t.Cleanup(func() { DBPath = oldPath })

	oldUnit := fwUnitPath
	fwUnitPath = filepath.Join(dir, "test.service")
	t.Cleanup(func() { fwUnitPath = oldUnit })

	oldSysd := fwSystemdReady
	fwSystemdReady = func() bool { return true }
	t.Cleanup(func() { fwSystemdReady = oldSysd })

	oldCtl := fwSystemctl
	fwSystemctl = func(args ...string) (string, int, error) { return "", 0, nil }
	t.Cleanup(func() { fwSystemctl = oldCtl })
	return dir
}

// 服务文件里必须带上数据目录和端口：开机那一刻没人给它传环境变量。
func TestFwPersistUnitCarriesEnvAndCommand(t *testing.T) {
	dir := fwPersistEnv(t)
	s, err := fwPersistUnit()
	if err != nil {
		t.Fatalf("生成服务文件失败：%v", err)
	}
	for _, want := range []string{
		"SANYI_DATA_DIR=" + dir,
		"SANYI_PANEL_PORT=",
		"restore-firewall",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("服务文件里缺 %q：\n%s", want, s)
		}
	}
}

// 装上就要真落文件、并且 enable 过一次；关掉要删文件、并且 disable 过一次。
func TestFwPersistInstallAndUninstall(t *testing.T) {
	fwPersistEnv(t)
	var calls []string
	fwSystemctl = func(args ...string) (string, int, error) {
		calls = append(calls, strings.Join(args, " "))
		return "", 0, nil
	}

	if err := fwPersistInstall(); err != nil {
		t.Fatalf("装不上：%v", err)
	}
	if _, err := os.Stat(fwUnitPath); err != nil {
		t.Fatalf("服务文件没落盘：%v", err)
	}
	if !strings.Contains(strings.Join(calls, "|"), "enable "+fwUnitName) {
		t.Errorf("没设开机启动：%v", calls)
	}

	if err := fwPersistUninstall(); err != nil {
		t.Fatalf("关不掉：%v", err)
	}
	if _, err := os.Stat(fwUnitPath); !os.IsNotExist(err) {
		t.Error("关掉以后服务文件还在")
	}
	if !strings.Contains(strings.Join(calls, "|"), "disable --now "+fwUnitName) {
		t.Errorf("没停掉服务：%v", calls)
	}
}

// 没有 systemd 的机器（容器）要当面拒绝，不许假装装上了。
func TestFwPersistRefusesWithoutSystemd(t *testing.T) {
	fwPersistEnv(t)
	fwSystemdReady = func() bool { return false }
	err := fwPersistInstall()
	if err == nil {
		t.Fatal("没有 systemd 却装上了")
	}
	if !strings.Contains(err.Error(), "systemd") {
		t.Errorf("得说清是 systemd 的事：%v", err)
	}
	if _, statErr := os.Stat(fwUnitPath); !os.IsNotExist(statErr) {
		t.Error("都拒绝了还写文件")
	}
}

// 开机补的那一次：只补"台账里记着、当初真用 iptables 下发过"的规则。
// 22 端口那种自保规则一条都不能补——这跟面板里点「生效」是同一道闸。
func TestRestoreFirewallOnlyReappliesOwnRules(t *testing.T) {
	fwPersistEnv(t)
	oldDetect := fwDetect
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }
	t.Cleanup(func() { fwDetect = oldDetect })

	oldDb := db
	db = loadStore()
	db.Rules = []FirewallRule{
		// 该补：确实用 iptables 生效着的
		{ID: 1, Protocol: "tcp", Port: "3306", Source: "1.2.3.4", Action: "allow", Applied: 1, Backend: fwKindIptables},
		// 不该补：只是登记过，没下发成功
		{ID: 2, Protocol: "tcp", Port: "5432", Source: "0.0.0.0/0", Action: "allow", Applied: 0},
		// 不该补：当初是用 ufw 下发的，它本来就落盘
		{ID: 3, Protocol: "tcp", Port: "6379", Source: "1.2.3.4", Action: "allow", Applied: 1, Backend: fwKindUFW},
		// 不该补：会把 22 端口对所有人关掉，这跟点「生效」一样必须拦死
		{ID: 4, Protocol: "tcp", Port: "22", Source: "0.0.0.0/0", Action: "deny", Applied: 1, Backend: fwKindIptables},
	}
	t.Cleanup(func() { db = oldDb })

	var ran [][]string
	oldExec := fwExec
	fwExec = func(bin string, args []string, _ time.Duration) (string, error) {
		ran = append(ran, append([]string{bin}, args...))
		return "", nil
	}
	t.Cleanup(func() { fwExec = oldExec })
	// 系统里现在没有这些规则（-C 一律 rc=1）
	oldProbe := fwProbe
	fwProbe = func(string) string { return "rc=1" }
	t.Cleanup(func() { fwProbe = oldProbe })

	rep := restoreFirewallRules(db)
	if rep.Skipped != "" {
		t.Fatalf("不该跳过：%s", rep.Skipped)
	}
	writeFirewallRestore(rep)

	var inserted []string
	for _, c := range ran {
		if len(c) > 1 && c[1] == "-I" {
			inserted = append(inserted, strings.Join(c, " "))
		}
	}
	if len(inserted) != 1 {
		t.Fatalf("应该只补 1 号那一条，实际补了 %d 条：%v", len(inserted), inserted)
	}
	if !strings.Contains(inserted[0], "--dport 3306") {
		t.Errorf("补错规则了：%s", inserted[0])
	}

	rep, err := readFirewallRestore()
	if err != nil {
		t.Fatalf("结果文件没写：%v", err)
	}
	if len(rep.OKIDs) != 1 || rep.OKIDs[0] != 1 {
		t.Errorf("结果文件里该只有 1 号，实际 %v", rep.OKIDs)
	}
}

// 系统里已经有的规则不能再插一遍：iptables 的 -I 不查重，插两遍就是两条，
// 台账只有一条，撤回只删得掉一条。这条盯的就是"开机跑两遍也不出事"。
func TestRestoreFirewallIsIdempotent(t *testing.T) {
	fwPersistEnv(t)
	oldDetect := fwDetect
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }
	t.Cleanup(func() { fwDetect = oldDetect })

	oldDb := db
	db = loadStore()
	db.Rules = []FirewallRule{
		{ID: 1, Protocol: "tcp", Port: "3306", Source: "1.2.3.4", Action: "allow", Applied: 1, Backend: fwKindIptables},
	}
	t.Cleanup(func() { db = oldDb })

	var inserts int
	oldExec := fwExec
	fwExec = func(bin string, args []string, _ time.Duration) (string, error) {
		if len(args) > 0 && args[0] == "-I" {
			inserts++
		}
		return "", nil
	}
	t.Cleanup(func() { fwExec = oldExec })
	oldProbe := fwProbe
	fwProbe = func(string) string { return "rc=0" } // 系统里已经有了
	t.Cleanup(func() { fwProbe = oldProbe })

	restoreFirewallRules(db)
	if inserts != 0 {
		t.Errorf("系统里已经有了还插了一遍，插了 %d 次", inserts)
	}
	rep := restoreFirewallRules(db)
	writeFirewallRestore(rep)
	if len(rep.OKIDs) != 1 {
		t.Errorf("已在系统里的这条也该算补成功：%+v", rep)
	}
}

// 结果文件里"哪几条成了"要如实写：面板启动时只认这份名单。
func TestFirewallRestoreMarkerRoundTrip(t *testing.T) {
	fwPersistEnv(t)
	rep := fwRestoreReport{BootID: "boot-x", At: "2026-12-20 10:00:00", OKIDs: []int{1, 3}}
	writeFirewallRestore(rep)
	got, err := readFirewallRestore()
	if err != nil {
		t.Fatalf("读不回来：%v", err)
	}
	if got.BootID != "boot-x" || len(got.OKIDs) != 2 || got.OKIDs[1] != 3 {
		t.Fatalf("写进去的和读出来的不一样：%+v", got)
	}
	b, _ := os.ReadFile(fwMarkerPath())
	if strings.Contains(string(b), "0o600") {
		t.Error("结果文件不该带这种字面量")
	}
}

// 面板启动时读结果文件：同一轮开机、且名单里有它，才把开机标识对齐。
// 另一轮开机的旧结果一律不算数——否则重启后仍然会骗自己"规则还在"。
func TestFwPersistApplyMarker(t *testing.T) {
	fwPersistEnv(t)
	cur := bootID()
	if cur == "" {
		t.Skip("这台机器读不到 boot_id，跳过")
	}
	old := db
	// 用真台账：编号计数器、日志队列都得是初始化过的，跟生产一个样子
	db = loadStore()
	db.setSetting(fwPersistKey, "1")
	db.Rules = []FirewallRule{
		{ID: 1, Backend: fwKindIptables, Applied: 1, BootID: "老的一轮"},
		{ID: 2, Backend: fwKindIptables, Applied: 1, BootID: "老的一轮"},
	}
	t.Cleanup(func() { db = old })

	// 只补回了 1 号
	writeFirewallRestore(fwRestoreReport{BootID: cur, At: "2026-12-20 10:00:00", OKIDs: []int{1}})
	fwPersistApplyMarker()
	if db.Rules[0].BootID != cur {
		t.Errorf("补回来的 1 号没对齐开机标识，页面会误报『重启后丢了』：%q", db.Rules[0].BootID)
	}
	if db.Rules[1].BootID == cur {
		t.Error("2 号根本没补回来，却也被标成「这一轮」了")
	}

	// 换一轮开机的旧结果：一个字都不能改
	db.Rules[0].BootID = "老的一轮"
	writeFirewallRestore(fwRestoreReport{BootID: "上一轮开机", OKIDs: []int{1}})
	fwPersistApplyMarker()
	if db.Rules[0].BootID != "老的一轮" {
		t.Error("拿上一轮开机的旧结果改了台账")
	}
}

// 接口：OFF 的时候如实说"能不能开"，这台机器不支持就得给理由，别回一个空成功。
func TestAPIFirewallPersistGetReportsState(t *testing.T) {
	testSite(t)
	fwPersistEnv(t)
	oldDetect := fwDetect
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindUFW, Active: true} }
	t.Cleanup(func() { fwDetect = oldDetect })

	w := httptest.NewRecorder()
	apiFirewallPersistGet(w, testReq("GET", "/api/firewall/persist", ""))
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Can   bool   `json:"can"`
			Note  string `json:"note"`
			Unit  string `json:"unit"`
			Backe string `json:"backend"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的 JSON 读不动：%v（%s）", err, w.Body.String())
	}
	if resp.Code != 0 {
		t.Fatalf("code=%d %s", resp.Code, w.Body.String())
	}
	if resp.Data.Can {
		t.Error("ufw 的机器本来就落盘，不该说「能开」")
	}
	if !strings.Contains(resp.Data.Note, "重启还在") {
		t.Errorf("得说清为什么不用开：%q", resp.Data.Note)
	}
	if resp.Data.Unit != fwUnitName {
		t.Errorf("服务名不对：%q", resp.Data.Unit)
	}
}

// 不支持的时候点了开：必须拒绝，而且不能留下服务文件。
func TestAPIFirewallPersistSetRefusesWhenUnsupported(t *testing.T) {
	testSite(t)
	fwPersistEnv(t)
	fwSystemdReady = func() bool { return false }
	oldDetect := fwDetect
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }
	t.Cleanup(func() { fwDetect = oldDetect })

	w := httptest.NewRecorder()
	apiFirewallPersistSet(w, testReq("POST", "/api/firewall/persist", `{"enable":true}`))
	var resp struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Code == 0 {
		t.Fatalf("没有 systemd 还说开成功了：%s", w.Body.String())
	}
	if _, err := os.Stat(fwUnitPath); !os.IsNotExist(err) {
		t.Error("拒绝了还写服务文件")
	}
}

// 真机踩过的坑：开机时补规则的服务和面板并行起来，面板先起、结果文件还没落盘，
// 对账就对不上，页面把刚补回来的规则报成"重启后丢了"。所以后台要盯一会儿。
func TestFwWatchMarkerWaitsForLateFile(t *testing.T) {
	fwPersistEnv(t)
	cur := bootID()
	if cur == "" {
		t.Skip("这台机器读不到 boot_id，跳过")
	}
	old := db
	db = loadStore()
	db.Rules = []FirewallRule{{ID: 1, Backend: fwKindIptables, Applied: 1, BootID: "老的一轮"}}
	t.Cleanup(func() { db = old })

	// 结果文件晚 80 毫秒才出现，模拟"面板先起来、补回服务后写完"
	go func() {
		time.Sleep(80 * time.Millisecond)
		writeFirewallRestore(fwRestoreReport{BootID: cur, At: "2026-12-20 10:00:00", OKIDs: []int{1}})
	}()
	got := fwWatchMarkerFor(3*time.Second, 20*time.Millisecond)
	if got != 1 {
		t.Errorf("晚到的结果文件没对上账，实际对了 %d 次", got)
	}
	if db.Rules[0].BootID != cur {
		t.Errorf("晚到的结果文件没把开机标识对齐：%q", db.Rules[0].BootID)
	}
}

// 反过来：一直没等到结果文件，也不能乱改台账（宁可页面提示"重启后丢了"，也不能骗）。
func TestFwWatchMarkerGivesUpQuietly(t *testing.T) {
	fwPersistEnv(t)
	old := db
	db = loadStore()
	db.Rules = []FirewallRule{{ID: 1, Backend: fwKindIptables, Applied: 1, BootID: "老的一轮"}}
	t.Cleanup(func() { db = old })

	got := fwWatchMarkerFor(80*time.Millisecond, 20*time.Millisecond)
	if got != 0 {
		t.Errorf("没好结果却对账了 %d 次", got)
	}
	if db.Rules[0].BootID != "老的一轮" {
		t.Error("没等到结果文件，台账却被改了")
	}
}
