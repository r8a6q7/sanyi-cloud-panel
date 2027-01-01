package panel

import (
	"strings"
	"testing"
	"time"
)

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
