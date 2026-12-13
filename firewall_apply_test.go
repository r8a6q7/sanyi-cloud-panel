package main

import (
	"strings"
	"testing"
)

func TestFwPorts(t *testing.T) {
	cases := []struct {
		in     string
		wantN  int
		wantOK bool
	}{
		{"80", 1, true},
		{"80,443", 2, true},
		{" 80 , 443 ", 2, true},
		{"22", 1, true},
		{"65535", 1, true},
		{"", 0, false},
		{"0", 0, false},
		{"65536", 0, false},
		{"8000-9000", 0, false}, // 故意不支持端口段
		{"80;rm -rf /", 0, false},
		{"80 443", 0, false},
		{"1,2,3,4,5,6,7,8,9,10,11", 0, false},
		{"1,2,3,4,5,6,7,8,9,10", 10, true},
	}
	for _, c := range cases {
		got, why := fwPorts(c.in)
		if c.wantOK {
			if why != "" || len(got) != c.wantN {
				t.Errorf("fwPorts(%q) = %v, %q; 期望 %d 个端口", c.in, got, why, c.wantN)
			}
		} else if why == "" {
			t.Errorf("fwPorts(%q) 应当被拒，却通过了", c.in)
		}
	}
}

// 这个测试是整套功能的安全底线：这些规则一旦执行，人就被锁在门外了。
func TestFwRuleDangerBlocksLockout(t *testing.T) {
	const panel = "8888"
	denyAll := FirewallRule{Action: "deny", Protocol: "tcp", Source: "0.0.0.0/0"}

	cases := []struct {
		name    string
		rule    FirewallRule
		wantMsg bool
	}{
		{"拒绝 22 且对全网红", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "0.0.0.0/0"}, true},
		{"拒绝 22 来源留空", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: ""}, true},
		{"拒绝 22 加面板端口一起", FirewallRule{Action: "deny", Protocol: "tcp", Port: "80,22", Source: "0.0.0.0/0"}, true},
		{"拒绝面板端口", FirewallRule{Action: "deny", Protocol: "tcp", Port: panel, Source: "0.0.0.0/0"}, true},
		{"拒绝面板端口 IPv6 全网", FirewallRule{Action: "deny", Protocol: "tcp", Port: panel, Source: "::/0"}, true},
		{"拒绝 22 但只封某个 IP（安全）", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "1.2.3.4/32"}, false},
		{"放行 22 不拦（安全）", FirewallRule{Action: "allow", Protocol: "tcp", Port: "22", Source: "0.0.0.0/0"}, false},
		{"拒绝 80 全网红（安全）", FirewallRule{Action: "deny", Protocol: "tcp", Port: "80", Source: "0.0.0.0/0"}, false},
	}
	for _, c := range cases {
		msg := fwRuleDanger(c.rule, panel)
		if c.wantMsg && msg == "" {
			t.Errorf("%s：应当被拦下，实际放过了", c.name)
		}
		if !c.wantMsg && msg != "" {
			t.Errorf("%s：不该拦，实际拦了（%s）", c.name, msg)
		}
	}
	// 兜底：拦截理由必须是人话，不能是英文报错
	if msg := fwRuleDanger(FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "0.0.0.0/0"}, panel); !strings.Contains(msg, "连不上") {
		t.Errorf("拦截理由要说清后果，实际是：%s", msg)
	}
	_ = denyAll
}

func TestFwBuildArgs(t *testing.T) {
	rule := FirewallRule{Action: "allow", Protocol: "TCP", Port: "80", Source: "0.0.0.0/0"}
	deny := FirewallRule{Action: "deny", Protocol: "tcp", Port: "3306", Source: "10.0.0.5"}

	// firewalld：永久规则 + reload 才生效
	bin, args, rbin, rargs, err := fwBuildArgs(fwKindFirewalld, rule, "80", "8888")
	if err != nil || bin != "firewall-cmd" {
		t.Fatalf("firewalld 下发命令不对：%v %v", bin, err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--permanent") || !strings.Contains(joined, "accept") ||
		!strings.Contains(joined, `port="80"`) || !strings.Contains(joined, `protocol="tcp"`) {
		t.Errorf("firewalld 放行命令不对：%s", joined)
	}
	if rbin != "firewall-cmd" || !strings.Contains(strings.Join(rargs, " "), "--remove-rich-rule") {
		t.Errorf("firewalld 撤回命令不对：%s %s", rbin, strings.Join(rargs, " "))
	}

	_, args, _, _, _ = fwBuildArgs(fwKindFirewalld, deny, "3306", "8888")
	if !strings.Contains(strings.Join(args, " "), "drop") {
		t.Errorf("拒绝类规则应当写成 drop：%v", args)
	}

	// ufw：全网来源要写成 any，否则 ufw 不认 0.0.0.0/0
	bin, args, _, rargs, _ = fwBuildArgs(fwKindUFW, rule, "80", "8888")
	if bin != "ufw" {
		t.Fatalf("ufw 二进制不对：%s", bin)
	}
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "allow from any to any port 80 proto tcp") {
		t.Errorf("ufw 放行命令不对：%s", joined)
	}
	if strings.Join(rargs, " ") != "delete "+joined {
		t.Errorf("ufw 撤回应当是 delete 前缀，实际：%s", strings.Join(rargs, " "))
	}

	_, args, _, _, _ = fwBuildArgs(fwKindUFW, deny, "3306", "8888")
	if !strings.Contains(strings.Join(args, " "), "deny from 10.0.0.5") {
		t.Errorf("ufw 拒绝命令不对：%v", args)
	}

	// iptables：插在 INPUT 最前面，撤回用 -D
	bin, args, _, rargs, _ = fwBuildArgs(fwKindIptables, rule, "80", "8888")
	joined = strings.Join(args, " ")
	if bin != "iptables" || !strings.Contains(joined, "-I INPUT") || !strings.Contains(joined, "-j ACCEPT") {
		t.Errorf("iptables 放行命令不对：%s %s", bin, joined)
	}
	if !strings.Contains(strings.Join(rargs, " "), "-D INPUT") {
		t.Errorf("iptables 撤回命令不对：%v", rargs)
	}
	_, args, _, _, _ = fwBuildArgs(fwKindIptables, deny, "3306", "8888")
	if !strings.Contains(strings.Join(args, " "), "-j DROP") {
		t.Errorf("iptables 拒绝应当写 DROP：%v", args)
	}

	// 未知后端要报错，不能瞎跑命令
	if _, _, _, _, err := fwBuildArgs(fwKindNone, rule, "80", "8888"); err == nil {
		t.Error("没有后端时应当报错")
	}
	// 非法协议要报错
	if _, _, _, _, err := fwBuildArgs(fwKindUFW, FirewallRule{Action: "allow", Protocol: "icmp", Source: ""}, "80", "8888"); err == nil {
		t.Error("icmp 协议应当被拒")
	}
}

// detectFirewall 只做识别，不能有任何副作用；且结果必须是四种之一。
func TestDetectFirewallReturnsKnownKind(t *testing.T) {
	be := detectFirewall()
	switch be.Kind {
	case fwKindFirewalld, fwKindUFW, fwKindIptables, fwKindNone:
	default:
		t.Fatalf("detectFirewall 返回了未知类型：%q", be.Kind)
	}
	if be.Note == "" {
		t.Error("必须给人话说明，不能空着")
	}
	if be.Kind == fwKindNone && be.Active {
		t.Error("没有后端时不能标成可用")
	}
}
