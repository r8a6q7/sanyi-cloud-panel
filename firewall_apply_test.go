package main

import (
	"errors"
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

func TestFwSource(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "0.0.0.0/0", true},
		{"*", "0.0.0.0/0", true},
		{"any", "0.0.0.0/0", true},
		{"0.0.0.0/0", "0.0.0.0/0", true},
		{"1.2.3.4", "1.2.3.4", true}, // 单个 IP 原样保留，三种后端都认裸地址
		{"10.0.0.0/8", "10.0.0.0/8", true},
		{"192.168.1.0/24", "192.168.1.0/24", true},
		{"::1", "", false},               // IPv6 暂不支持，要明确拒绝
		{"2001:db8::/32", "", false},     // 同上
		{"abc", "", false},               // 乱填
		{"1.2.3.4/99", "", false},        // 掩码不合法
		{"1.2.3.4; rm -rf /", "", false}, // 注入
	}
	for _, c := range cases {
		got, why := fwSource(c.in)
		if c.wantOK {
			if why != "" || got != c.want {
				t.Errorf("fwSource(%q) = %q, %q; 期望 %q", c.in, got, why, c.want)
			}
		} else if why == "" {
			t.Errorf("fwSource(%q) 应当被拒，却给出 %q", c.in, got)
		}
	}
	// 拒绝理由必须是人话
	if _, why := fwSource("::1"); !strings.Contains(why, "IPv4") {
		t.Errorf("IPv6 的拒绝理由要提到 IPv4，实际：%s", why)
	}
}

// 这个测试是整套功能的安全底线：这些规则一旦执行，人就被锁在门外了。
func TestFwRuleDangerBlocksLockout(t *testing.T) {
	const panel = 8888

	cases := []struct {
		name    string
		rule    FirewallRule
		wantMsg bool
	}{
		{"拒绝 22 且对全网红", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "0.0.0.0/0"}, true},
		{"拒绝 22 来源留空", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: ""}, true},
		{"拒绝 22 来源写星号", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "*"}, true},
		{"拒绝 22 加面板端口一起", FirewallRule{Action: "deny", Protocol: "tcp", Port: "80,22", Source: "0.0.0.0/0"}, true},
		{"拒绝面板端口", FirewallRule{Action: "deny", Protocol: "tcp", Port: "8888", Source: "0.0.0.0/0"}, true},
		// 下面两条是补上的漏洞用例：字符串比较时 "022" != "22"、"08888" != "8888"，
		// 但 iptables 和 firewalld 都按数字解析，照样会把人锁在门外。
		{"写成 022 也要拦", FirewallRule{Action: "deny", Protocol: "tcp", Port: "022", Source: "0.0.0.0/0"}, true},
		{"写成 08888 也要拦", FirewallRule{Action: "deny", Protocol: "tcp", Port: "08888", Source: "0.0.0.0/0"}, true},
		{"22 前面带空格也要拦", FirewallRule{Action: "deny", Protocol: "tcp", Port: " 22 ", Source: "0.0.0.0/0"}, true},
		{"拒绝 22 但只封某个 IP（安全）", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "1.2.3.4/32"}, false},
		{"放行 22 不拦（安全）", FirewallRule{Action: "allow", Protocol: "tcp", Port: "22", Source: "0.0.0.0/0"}, false},
		{"拒绝 80 全网红（安全）", FirewallRule{Action: "deny", Protocol: "tcp", Port: "80", Source: "0.0.0.0/0"}, false},
		{"来源乱填也要拦下来说清", FirewallRule{Action: "deny", Protocol: "tcp", Port: "22", Source: "abc"}, true},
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
}

func TestFwBuildArgs(t *testing.T) {
	rule := FirewallRule{Action: "allow", Protocol: "TCP", Port: "80", Source: "0.0.0.0/0"}
	deny := FirewallRule{Action: "deny", Protocol: "tcp", Port: "3306", Source: "10.0.0.5"}

	// firewalld：永久规则 + reload 才生效
	bin, args, rbin, rargs, err := fwBuildArgs(fwKindFirewalld, rule, "80")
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

	_, args, _, _, _ = fwBuildArgs(fwKindFirewalld, deny, "3306")
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "drop") {
		t.Errorf("拒绝类规则应当写成 drop：%v", args)
	}
	// 单个 IP 原样用，不补 /32
	if !strings.Contains(joined, `source address="10.0.0.5"`) {
		t.Errorf("firewalld 的单个 IP 应当原样带上：%s", joined)
	}

	// ufw：全网来源要写成 any，否则 ufw 不认 0.0.0.0/0
	bin, args, _, rargs, _ = fwBuildArgs(fwKindUFW, rule, "80")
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

	_, args, _, _, _ = fwBuildArgs(fwKindUFW, deny, "3306")
	if !strings.Contains(strings.Join(args, " "), "deny from 10.0.0.5") {
		t.Errorf("ufw 拒绝命令不对：%v", args)
	}

	// iptables：插在 INPUT 最前面，撤回用 -D
	bin, args, _, rargs, _ = fwBuildArgs(fwKindIptables, rule, "80")
	joined = strings.Join(args, " ")
	if bin != "iptables" || !strings.Contains(joined, "-I INPUT") || !strings.Contains(joined, "-j ACCEPT") {
		t.Errorf("iptables 放行命令不对：%s %s", bin, joined)
	}
	if !strings.Contains(joined, "-s 0.0.0.0/0") {
		t.Errorf("iptables 全网来源要写 0.0.0.0/0：%s", joined)
	}
	if !strings.Contains(strings.Join(rargs, " "), "-D INPUT") {
		t.Errorf("iptables 撤回命令不对：%v", rargs)
	}
	_, args, _, _, _ = fwBuildArgs(fwKindIptables, deny, "3306")
	if !strings.Contains(strings.Join(args, " "), "-j DROP") {
		t.Errorf("iptables 拒绝应当写 DROP：%v", args)
	}

	// 未知后端要报错，不能瞎跑命令
	if _, _, _, _, err := fwBuildArgs(fwKindNone, rule, "80"); err == nil {
		t.Error("没有后端时应当报错")
	}
	// 非法协议要报错
	if _, _, _, _, err := fwBuildArgs(fwKindUFW, FirewallRule{Action: "allow", Protocol: "icmp", Source: ""}, "80"); err == nil {
		t.Error("icmp 协议应当被拒")
	}
	// 非法来源要报错，不能把 "abc" 拼进命令里
	if _, _, _, _, err := fwBuildArgs(fwKindIptables, FirewallRule{Action: "allow", Protocol: "tcp", Source: "abc"}, "80"); err == nil {
		t.Error("来源乱填时应当报错")
	}
}

// 下发和撤回必须是同一组命令参数，否则撤不干净。
func TestFwApplyRevokeArgsMirror(t *testing.T) {
	rules := []FirewallRule{
		{Action: "allow", Protocol: "tcp", Port: "80", Source: "0.0.0.0/0"},
		{Action: "deny", Protocol: "udp", Port: "53", Source: "1.2.3.4"},
		{Action: "allow", Protocol: "tcp", Port: "443", Source: "10.1.0.0/16"},
	}
	for _, kind := range []string{fwKindFirewalld, fwKindUFW, fwKindIptables} {
		for _, rl := range rules {
			_, aargs, _, rargs, err := fwBuildArgs(kind, rl, rl.Port)
			if err != nil {
				t.Fatalf("%s/%s 生成命令失败：%v", kind, rl.Port, err)
			}
			if kind == fwKindFirewalld {
				// firewalld 一加一删，规则串必须完全一样
				a := strings.TrimPrefix(strings.Join(aargs, " "), "--permanent --add-rich-rule=")
				r := strings.TrimPrefix(strings.Join(rargs, " "), "--permanent --remove-rich-rule=")
				if a != r {
					t.Errorf("firewalld 下发与撤回的规则串不一致：\n下发 %s\n撤回 %s", a, r)
				}
				continue
			}
			if kind == fwKindUFW {
				// ufw 撤回 = delete + 同参数
				if strings.Join(rargs, " ") != "delete "+strings.Join(aargs, " ") {
					t.Errorf("ufw 下发与撤回不镜像：%v / %v", aargs, rargs)
				}
				continue
			}
			// iptables：只有 -I / -D 一位之差
			ai := strings.Join(aargs, " ")
			ri := strings.Join(rargs, " ")
			if strings.Replace(ai, "-I INPUT", "-D INPUT", 1) != ri {
				t.Errorf("iptables 下发与撤回不镜像：\n%s\n%s", ai, ri)
			}
		}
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

// firewalld 的报错措辞很好认，但认错一次就是"点多少次都失败"或者"撤不掉"。
func TestFwErrClassification(t *testing.T) {
	cases := []struct {
		msg             string
		exists, missing bool
	}{
		{"firewall-cmd 报错：Error: ALREADY_ENABLED: rule family=\"ipv4\" ...", true, false},
		{"firewall-cmd 报错：Warning: NOT_ENABLED: rule family=\"ipv4\" ...", false, true},
		{"iptables 报错：Bad rule (does a matching rule exist in that chain?).", false, true},
		{"ufw 报错：Could not delete non-existent rule", false, true},
		{"iptables 报错：No chain/target/match by that name.", false, true},
		{"firewall-cmd 报错：Error: INVALID_RULE: bad action", false, false},
		{"执行 iptables 没成功：context deadline exceeded", false, false},
	}
	for _, c := range cases {
		err := errors.New(c.msg)
		if got := fwErrSaysExists(err); got != c.exists {
			t.Errorf("fwErrSaysExists(%q) = %v，期望 %v", c.msg, got, c.exists)
		}
		if got := fwErrSaysMissing(err); got != c.missing {
			t.Errorf("fwErrSaysMissing(%q) = %v，期望 %v", c.msg, got, c.missing)
		}
	}
	if fwErrSaysExists(nil) || fwErrSaysMissing(nil) {
		t.Error("nil 错误不该被判成任何一类")
	}
}

func TestClipRunes(t *testing.T) {
	if got := clipRunes("  放行 80  ", 200); got != "放行 80" {
		t.Errorf("不该改内容，只去首尾空格，实际 %q", got)
	}
	if got := clipRunes("", 10); got != "" {
		t.Errorf("空串应当还是空串，实际 %q", got)
	}
	// 中文按字符截，不能截成半个字
	got := clipRunes(strings.Repeat("放", 300), 200)
	if n := len([]rune(got)); n != 201 { // 200 个字符 + 省略号
		t.Errorf("截断后应当是 200 个字符加省略号，实际 %d 个字符", n)
	}
	if !strings.HasSuffix(got, "…") {
		t.Error("截断了要留个省略号，让人知道后面还有")
	}
}
