package panel

import "testing"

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
