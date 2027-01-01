package panel

import (
	"strings"
	"testing"
	"time"
)

// ===== 原 firewall_halfway_test.go =====
// firewalld 的永久规则加成功了、reload 却失败：必须把永久配置里那条抹掉，
// 否则它会在下次重载或重启时自己冒出来——用户以为失败，其实埋了颗雷。
func TestFwApplyFirewalldReloadFailCleansPermanent(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "" }

	var cmds []string
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := bin + " " + strings.Join(args, " ")
		cmds = append(cmds, line)
		if strings.Contains(line, "--reload") {
			return "", &fakeErr{"reload 卡住了"}
		}
		return "", nil
	}

	// 强制走 firewalld 分支：替换探测结果
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindFirewalld, Active: true} }

	_, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("reload 失败却报了成功")
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "--remove-rich-rule") {
		t.Fatalf("reload 失败后没把永久规则撤掉，命令只有：\n%s", joined)
	}
	if !strings.Contains(err.Error(), "永久配置") {
		t.Fatalf("错误提示没说明白，用户不知道发生了什么：%v", err)
	}
}

// 下发失败时，要把系统里还剩什么说清楚，而不是甩一句 exit status 1。
func TestFwApplyFailureReportsLeftover(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	// 模拟：端口 9950 系统里还在，9951 不在（回滚只撤掉了一部分）
	fwProbe = func(cmd string) string {
		if strings.Contains(cmd, "9950") {
			return "rc=0"
		}
		return "rc=1"
	}
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "9951") {
			return "", &fakeErr{"系统说不行"}
		}
		return "", nil
	}

	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	_, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("该失败却成功了")
	}
	msg := err.Error()
	if !strings.Contains(msg, "9950") {
		t.Fatalf("没告诉用户系统里还剩 9950 没撤掉：%v", err)
	}
	if !strings.Contains(msg, "核对一下") {
		t.Fatalf("没给下一步怎么办：%v", err)
	}
}

// 全部撤干净的时候，别吓唬人，要说"没留东西"。
func TestFwApplyFailureAllClean(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "rc=1" } // 系统里一条都没有
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		if strings.Contains(strings.Join(args, " "), "9951") && strings.Contains(strings.Join(args, " "), "-I") {
			return "", &fakeErr{"系统说不行"}
		}
		return "", nil
	}
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	_, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("该失败却成功了")
	}
	if !strings.Contains(err.Error(), "没留东西") {
		t.Fatalf("撤干净了还说有残留：%v", err)
	}
}

type fakeErr struct{ s string }

func (f *fakeErr) Error() string { return f.s }

// 撤到一半失败：要把"还剩哪几个没撤掉"说出来。
func TestFwRevokePartialFailureReportsLeft(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string {
		if strings.Contains(cmd, "9951") {
			return "rc=0" // 9951 还赖在系统里
		}
		return "rc=1"
	}
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "-D") && strings.Contains(line, "9951") {
			return "", &fakeErr{"系统说删不动"}
		}
		return "", nil
	}
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	err := fwRevoke(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("撤不掉却报了成功")
	}
	if !strings.Contains(err.Error(), "9951") {
		t.Fatalf("没说清哪个没撤掉：%v", err)
	}
}

// 撤干净了就把话说满，别让人白紧张。
func TestFwRevokeFailureButAllGone(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "rc=1" }
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		if strings.Contains(strings.Join(args, " "), "9951") {
			return "", &fakeErr{"系统说删不动"}
		}
		return "", nil
	}
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	err := fwRevoke(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("该报错的还是得报")
	}
	if !strings.Contains(err.Error(), "已经都撤掉了") {
		t.Fatalf("明明撤干净了还说没撤：%v", err)
	}
}

// ===== 原 firewall_stale_test.go =====
func TestFwStale(t *testing.T) {
	const cur = "boot-now"
	cases := []struct {
		name string
		r    FirewallRule
		want bool
	}{
		{"iptables 写的、开机标识变了", FirewallRule{Applied: 1, Backend: fwKindIptables, BootID: "boot-old"}, true},
		{"iptables 写的、同一个开机", FirewallRule{Applied: 1, Backend: fwKindIptables, BootID: cur}, false},
		{"firewalld 写的是永久规则，重启还在", FirewallRule{Applied: 1, Backend: fwKindFirewalld, BootID: "boot-old"}, false},
		{"ufw 同理", FirewallRule{Applied: 1, Backend: fwKindUFW, BootID: "boot-old"}, false},
		{"没下发过", FirewallRule{Applied: 0, Backend: fwKindIptables, BootID: "boot-old"}, false},
		{"老数据没记开机标识，不瞎判", FirewallRule{Applied: 1, Backend: fwKindIptables, BootID: ""}, false},
		{"读不到当前开机标识时也不瞎判", FirewallRule{Applied: 1, Backend: fwKindIptables, BootID: "boot-old"}, false},
	}
	for _, c := range cases {
		curBoot := cur
		if c.name == "读不到当前开机标识时也不瞎判" {
			curBoot = ""
		}
		if got := fwStale(c.r, curBoot); got != c.want {
			t.Errorf("%s: fwStale=%v 应为 %v", c.name, got, c.want)
		}
	}
}

func TestFwCheckOneReadsExitCode(t *testing.T) {
	old := fwProbe
	defer func() { fwProbe = old }()
	rule := FirewallRule{Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow"}

	for _, c := range []struct{ out, want string }{
		{"rc=0", "ok"},
		{"rc=1", "missing"},
		{"iptables: Permission denied\nrc=4", "unknown"},
		{"", "unknown"},
	} {
		out := c.out
		fwProbe = func(cmd string) string { return out }
		if got := fwCheckOne(rule, "9950"); got != c.want {
			t.Errorf("系统回 %q 时应判为 %s，实际 %s", c.out, c.want, got)
		}
	}
}

func TestFwCheckOneBuildsCheckNotInsert(t *testing.T) {
	old := fwProbe
	defer func() { fwProbe = old }()
	var seen string
	fwProbe = func(cmd string) string { seen = cmd; return "rc=0" }
	fwCheckOne(FirewallRule{Protocol: "tcp", Port: "9950", Source: "10.0.0.0/8", Action: "deny"}, "9950")
	// 核对必须是 -C，不能又把规则插一遍
	if !containsAll(seen, "iptables -C INPUT", "--dport 9950", "-j DROP", "-s 10.0.0.0/8") {
		t.Fatalf("核对命令不对：%s", seen)
	}
	if strings.Contains(seen, "-I INPUT") {
		t.Fatalf("核对不该带 -I，否则又插一条：%s", seen)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}

// 系统里已经有了的那条，不能再插一遍——否则一撤一回就翻倍。
func TestFwApplySkipsAlreadyPresent(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "rc=0" } // 系统里已经有了
	var calls []string
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		calls = append(calls, bin+" "+strings.Join(args, " "))
		return "", nil
	}
	if _, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow"}); err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("系统里已经有了还去插：%v", calls)
	}
}

// 系统里没有的，照旧要插。
func TestFwApplyInsertsWhenAbsent(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "rc=1" } // 系统里没有
	var calls int
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) { calls++; return "", nil }
	if _, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow"}); err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if calls == 0 {
		t.Fatal("系统里没有却什么都没做")
	}
}

// ===== 原 firewall_conflict_test.go =====

func TestFwSrcOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
		why  string
	}{
		{"0.0.0.0/0", "1.2.3.4", true, "全网跟任何地址都重叠"},
		{"1.2.3.4", "1.2.3.4", true, "同一个地址"},
		{"1.2.3.4", "1.2.3.0/24", true, "/24 把 .4 包在里面"},
		{"1.2.3.0/24", "1.2.3.4", true, "反过来也得认"},
		{"1.2.3.4", "5.6.7.8", false, "两个不相干的地址"},
		{"10.0.0.0/8", "10.1.0.0/16", true, "大网段套小网段"},
		{"10.0.0.0/8", "11.0.0.0/8", false, "相邻但不相交"},
		{"1.2.3.4", "garbage", false, "看不懂的写法一律当不重叠"},
	}
	for _, c := range cases {
		if got := fwSrcOverlap(c.a, c.b); got != c.want {
			t.Errorf("fwSrcOverlap(%q,%q)=%v 应为 %v（%s）", c.a, c.b, got, c.want, c.why)
		}
	}
}

func TestFwPortOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"80", "80", true},
		{"80,443", "443,8080", true},
		{"80", "81", false},
		{"80,443", "22,21", false},
		{"80, 443", "443", true},
	}
	for _, c := range cases {
		if got := fwPortOverlap(c.a, c.b); got != c.want {
			t.Errorf("fwPortOverlap(%q,%q)=%v 应为 %v", c.a, c.b, got, c.want)
		}
	}
}

func TestFwConflictsFindsCoveredRule(t *testing.T) {
	rules := []FirewallRule{
		{ID: 1, Protocol: "tcp", Port: "9950", Source: "0.0.0.0/0", Action: "deny", Applied: 1},
		{ID: 2, Protocol: "tcp", Port: "9950", Source: "127.0.0.1", Action: "allow", Applied: 0},
	}
	// 新下发的这条放行 127.0.0.1，会把老的"全网拦住"盖住，必须提醒
	fresh := FirewallRule{ID: 2, Protocol: "tcp", Port: "9950", Source: "127.0.0.1", Action: "allow"}
	cs := fwConflicts(rules, fresh, 2)
	if len(cs) != 1 || cs[0].ID != 1 {
		t.Fatalf("应该只挑出 id=1 那条拦住它的规则，实际 %+v", cs)
	}
}

func TestFwConflictsIgnoresIrrelevant(t *testing.T) {
	base := FirewallRule{ID: 9, Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow"}
	others := []FirewallRule{
		{ID: 1, Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "deny", Applied: 0},  // 没生效
		{ID: 2, Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow", Applied: 1}, // 动作一样
		{ID: 3, Protocol: "udp", Port: "9950", Source: "1.2.3.4", Action: "deny", Applied: 1},  // 协议不同
		{ID: 4, Protocol: "tcp", Port: "9951", Source: "1.2.3.4", Action: "deny", Applied: 1},  // 端口不同
		{ID: 5, Protocol: "tcp", Port: "9950", Source: "5.6.7.8", Action: "deny", Applied: 1},  // 来源不相交
		{ID: 9, Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "deny", Applied: 1},  // 就是自己
	}
	if cs := fwConflicts(others, base, 9); len(cs) != 0 {
		t.Fatalf("这些都不该算冲突，实际挑出 %+v", cs)
	}
}
