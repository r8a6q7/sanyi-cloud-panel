package panel

import (
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 firewall_apply_test.go =====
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

// ---------- 用假执行器跑真正的下发/撤回 ----------
// 这几支原来覆盖率是 0：真机上只有 iptables，firewalld / ufw 根本跑不到。
// 把执行器换成假的以后，命令序列、顺序、失败回滚、幂等都能验。

type fakeExec struct {
	calls []string
	// 按 bin+参数 里的关键字返回错误，模拟某一步失败
	failOn  string
	failErr error
	delay   time.Duration
}

func (f *fakeExec) install(t *testing.T) {
	t.Helper()
	oldExec, oldProbe := fwExec, fwProbe
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := bin + " " + strings.Join(args, " ")
		f.calls = append(f.calls, line)
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		if f.failOn != "" && strings.Contains(line, f.failOn) {
			return "", f.failErr
		}
		return "", nil
	}
	fwProbe = func(cmd string) string { return "" }
	t.Cleanup(func() { fwExec, fwProbe = oldExec, oldProbe })
}

func (f *fakeExec) reset() { f.calls = nil }

func (f *fakeExec) contains(sub string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func (f *fakeExec) count(sub string) int {
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

// 强行指定"这台机器用哪个后端"，绕开真实探测
func forceBackend(t *testing.T, kind string) {
	t.Helper()
	old := fwProbe
	fwProbe = func(cmd string) string {
		switch kind {
		case fwKindFirewalld:
			if strings.Contains(cmd, "is-active") {
				return "active"
			}
			if strings.Contains(cmd, "--state") {
				return "running"
			}
			if strings.Contains(cmd, "firewall-cmd") {
				return "/usr/bin/firewall-cmd"
			}
		case fwKindUFW:
			if strings.Contains(cmd, "ufw status") {
				return "Status: active"
			}
			if strings.Contains(cmd, "ufw") {
				return "/usr/sbin/ufw"
			}
		case fwKindIptables:
			if strings.Contains(cmd, "iptables") {
				return "/usr/sbin/iptables"
			}
		}
		return ""
	}
	t.Cleanup(func() { fwProbe = old })
}

func TestDetectFirewallBranches(t *testing.T) {
	cases := []struct {
		name  string
		probe func(string) string
		want  string
	}{
		{"firewalld 真在跑", func(c string) string {
			switch {
			case strings.Contains(c, "command -v firewall-cmd"):
				return "/usr/bin/firewall-cmd"
			case strings.Contains(c, "is-active"):
				return "active"
			case strings.Contains(c, "--state"):
				return "running"
			}
			return ""
		}, fwKindFirewalld},
		{"装了 firewalld 但没启动，ufw 也没开，退 iptables", func(c string) string {
			switch {
			case strings.Contains(c, "command -v firewall-cmd"):
				return "/usr/bin/firewall-cmd"
			case strings.Contains(c, "command -v iptables"):
				return "/usr/sbin/iptables"
			}
			return ""
		}, fwKindIptables},
		{"ufw 真的是 active", func(c string) string {
			switch {
			case strings.Contains(c, "command -v ufw"):
				return "/usr/sbin/ufw"
			case strings.Contains(c, "ufw status"):
				return "Status: active"
			}
			return ""
		}, fwKindUFW},
		{"ufw 装了但是 inactive", func(c string) string {
			switch {
			case strings.Contains(c, "command -v ufw"):
				return "/usr/sbin/ufw"
			case strings.Contains(c, "ufw status"):
				return "Status: inactive"
			case strings.Contains(c, "command -v iptables"):
				return "/usr/sbin/iptables"
			}
			return ""
		}, fwKindIptables},
		{"只有 iptables", func(c string) string {
			if strings.Contains(c, "command -v iptables") {
				return "/usr/sbin/iptables"
			}
			return ""
		}, fwKindIptables},
		{"什么都没有", func(c string) string { return "" }, fwKindNone},
	}
	old := fwProbe
	defer func() { fwProbe = old }()
	for _, c := range cases {
		fwProbe = c.probe
		be := detectFirewall()
		if be.Kind != c.want {
			t.Errorf("%s：识别成 %q，期望 %q（说明：%s）", c.name, be.Kind, c.want, be.Note)
		}
		if be.Note == "" {
			t.Errorf("%s：说明不能空着", c.name)
		}
		if c.want == fwKindNone && be.Active {
			t.Errorf("%s：没有后端不能标成可用", c.name)
		}
	}
}

func TestFwApplyCmdSequences(t *testing.T) {
	fe := &fakeExec{}
	fe.install(t)
	rule := FirewallRule{Action: "allow", Protocol: "tcp", Port: "80,443", Source: "0.0.0.0/0"}

	forceBackend(t, fwKindIptables)
	kind, err := fwApply(rule)
	if err != nil {
		t.Fatalf("iptables 下发失败：%v", err)
	}
	// 台账里记的后端要就是刚刚真正用的那套，不是事后重新探测的
	if kind != fwKindIptables {
		t.Errorf("返回的后端应是 %q，实际 %q", fwKindIptables, kind)
	}
	if fe.count("iptables -I INPUT") != 2 {
		t.Errorf("两个端口应当插两条，实际：%v", fe.calls)
	}
	if !fe.contains("--dport 80") || !fe.contains("--dport 443") {
		t.Errorf("两个端口都要下到，实际：%v", fe.calls)
	}

	// firewalld：每个端口一条永久规则，最后只 reload 一次
	fe.reset()
	forceBackend(t, fwKindFirewalld)
	if _, err := fwApply(rule); err != nil {
		t.Fatalf("firewalld 下发失败：%v", err)
	}
	if fe.count("--add-rich-rule") != 2 {
		t.Errorf("两个端口应当加两条 rich rule，实际：%v", fe.calls)
	}
	if fe.count("--reload") != 1 {
		t.Errorf("reload 只该跑一次，实际：%v", fe.calls)
	}
	if fe.calls[len(fe.calls)-1] != "firewall-cmd --reload" {
		t.Errorf("reload 必须是最后一步，实际：%v", fe.calls)
	}

	// ufw：每个端口一条 allow
	fe.reset()
	forceBackend(t, fwKindUFW)
	if _, err := fwApply(rule); err != nil {
		t.Fatalf("ufw 下发失败：%v", err)
	}
	if fe.count("ufw allow from any") != 2 {
		t.Errorf("ufw 两个端口应当放行两次，实际：%v", fe.calls)
	}
}

func TestFwApplyFailureRollsBack(t *testing.T) {
	fe := &fakeExec{}
	fe.install(t)
	forceBackend(t, fwKindIptables)
	// 第二个端口失败
	fe.failOn = "--dport 443"
	fe.failErr = errors.New("iptables 报错：boom")

	_, err := fwApply(FirewallRule{Action: "allow", Protocol: "tcp", Port: "80,443", Source: "0.0.0.0/0"})
	if err == nil {
		t.Fatal("应当报错")
	}
	// 80 必须先插、失败后必须被删掉，不能留半截
	if !fe.contains("-I INPUT") || !fe.contains("-D INPUT") {
		t.Errorf("已经生效的 80 端口必须被回滚，实际：%v", fe.calls)
	}
	if fe.contains("-D INPUT -s 0.0.0.0/0 -p tcp --dport 443") {
		t.Errorf("没插成功的 443 不该去删，实际：%v", fe.calls)
	}
}

// firewalld 里已经有这条规则时不能报错，否则用户点两次「生效」就永远失败。
func TestFwApplyTreatsAlreadyEnabledAsOK(t *testing.T) {
	fe := &fakeExec{}
	fe.install(t)
	forceBackend(t, fwKindFirewalld)
	fe.failOn = "--add-rich-rule"
	fe.failErr = errors.New(`firewall-cmd 报错：Error: ALREADY_ENABLED: rule family="ipv4" ...`)

	if _, err := fwApply(FirewallRule{Action: "allow", Protocol: "tcp", Port: "80", Source: "0.0.0.0/0"}); err != nil {
		t.Fatalf("已经存在应当算成功，实际报错：%v", err)
	}
	if !fe.contains("--reload") {
		t.Errorf("即使规则已存在，也该 reload 一次让状态一致，实际：%v", fe.calls)
	}
}

func TestFwRevokeCmdSequences(t *testing.T) {
	fe := &fakeExec{}
	fe.install(t)
	rule := FirewallRule{Action: "allow", Protocol: "tcp", Port: "80,443", Source: "0.0.0.0/0"}

	forceBackend(t, fwKindIptables)
	if err := fwRevoke(rule); err != nil {
		t.Fatalf("iptables 撤回失败：%v", err)
	}
	if fe.count("iptables -D INPUT") != 2 {
		t.Errorf("两个端口都要删，实际：%v", fe.calls)
	}

	fe.reset()
	forceBackend(t, fwKindFirewalld)
	if err := fwRevoke(rule); err != nil {
		t.Fatalf("firewalld 撤回失败：%v", err)
	}
	if fe.count("--remove-rich-rule") != 2 || fe.count("--reload") != 1 {
		t.Errorf("firewalld 撤回应当删两条再 reload 一次，实际：%v", fe.calls)
	}

	fe.reset()
	forceBackend(t, fwKindUFW)
	if err := fwRevoke(rule); err != nil {
		t.Fatalf("ufw 撤回失败：%v", err)
	}
	if fe.count("ufw delete allow") != 2 {
		t.Errorf("ufw 撤回应当是 delete + 原参数，实际：%v", fe.calls)
	}
}

// 系统里本来就没有这条规则时，撤回也算成功——否则手工删过一次就永远撤不掉。
func TestFwRevokeIdempotent(t *testing.T) {
	cases := []struct {
		kind string
		msg  string
	}{
		{fwKindFirewalld, "firewall-cmd 报错：Warning: NOT_ENABLED: rule ..."},
		{fwKindUFW, "ufw 报错：Could not delete non-existent rule"},
		{fwKindIptables, "iptables 报错：Bad rule (does a matching rule exist in that chain?)."},
	}
	for _, c := range cases {
		fe := &fakeExec{}
		fe.install(t)
		forceBackend(t, c.kind)
		fe.failOn = "80"
		fe.failErr = errors.New(c.msg)
		if err := fwRevoke(FirewallRule{Action: "allow", Protocol: "tcp", Port: "80", Source: "0.0.0.0/0"}); err != nil {
			t.Errorf("%s：本来就没有这条规则，撤回应当算成功，实际报错：%v", c.kind, err)
		}
	}
}

// 真正的错（不是"本来就没有"）必须报出来，不能吞掉。
func TestFwRevokeReportsRealErrors(t *testing.T) {
	fe := &fakeExec{}
	fe.install(t)
	forceBackend(t, fwKindIptables)
	fe.failOn = "iptables -D"
	fe.failErr = errors.New("iptables 报错：Permission denied")

	if err := fwRevoke(FirewallRule{Action: "allow", Protocol: "tcp", Port: "80", Source: "0.0.0.0/0"}); err == nil {
		t.Fatal("权限错误必须报出来，不能被当成撤回成功")
	}
}

// 超时必须停手并回滚，不能无限期占着面板的写锁。
func TestFwApplyRespectsBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("这条要等真实时间")
	}
	fe := &fakeExec{delay: 30 * time.Millisecond}
	fe.install(t)
	forceBackend(t, fwKindIptables)
	// 拿一条本该瞬间完成的规则不行，得让总预算先耗尽：临时把预算改小
	old := fwTotalBudget
	fwTotalBudget = 50 * time.Millisecond
	defer func() { fwTotalBudget = old }()

	_, err := fwApply(FirewallRule{Action: "allow", Protocol: "tcp", Port: "1,2,3,4,5", Source: "0.0.0.0/0"})
	if err == nil {
		t.Fatal("超预算应当停下并报错")
	}
	if !strings.Contains(err.Error(), "太慢") {
		t.Errorf("要说清是响应太慢，实际：%v", err)
	}
	if !fe.contains("-D INPUT") {
		t.Errorf("停手前要把已经打进去的撤回来，实际：%v", fe.calls)
	}
}

// fwExplain 是用户真正看到的那句话，逐种情况验。
func TestFwExplainMessages(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		code    int
		err     error
		wantNil bool
		mustHas []string
		mustNot []string
	}{
		{name: "一切正常", out: "", code: 0, err: nil, wantNil: true},
		{
			name: "系统有话说", out: `Error: ALREADY_ENABLED: rule family="ipv4"`, code: 1,
			err: errors.New("exit status 1"), mustHas: []string{"ALREADY_ENABLED"},
		},
		{
			name: "系统一声不吭只给退出码", out: "", code: 2, err: errors.New("exit status 2"),
			mustHas: []string{"退出码 2", "没给任何提示"},
		},
		{
			name: "卡住超时", out: "", code: -1, err: errors.New("执行超时"),
			mustHas: []string{"超时"}, mustNot: []string{"-1"},
		},
		{
			name: "命令压根跑不起来", out: "", code: -1, err: errors.New("fork/exec /usr/sbin/iptables: no such file or directory"),
			mustHas: []string{"no such file"},
		},
		{
			name: "有退出码却没有错误对象", out: "", code: 5, err: nil,
			mustHas: []string{"5"},
		},
	}
	for _, c := range cases {
		err := fwExplain("iptables", c.out, c.code, c.err)
		if c.wantNil {
			if err != nil {
				t.Errorf("%s：不该报错，实际 %v", c.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s：必须报错", c.name)
			continue
		}
		msg := err.Error()
		for _, w := range c.mustHas {
			if !strings.Contains(msg, w) {
				t.Errorf("%s：要含 %q，实际 %q", c.name, w, msg)
			}
		}
		for _, w := range c.mustNot {
			if strings.Contains(msg, w) {
				t.Errorf("%s：不该含 %q，实际 %q", c.name, w, msg)
			}
		}
		if strings.HasSuffix(strings.TrimSpace(msg), "：") {
			t.Errorf("%s：冒号后面不能空着，实际 %q", c.name, msg)
		}
	}
}

// 真去 spawn 一次，确认拼装和实际进程对得上（非 root 环境跳过）
func TestFwExecRealEndToEnd(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("非 root 会走 sudo，跳过")
	}
	if _, err := fwExecReal("/bin/true", nil, fwOpTimeout); err != nil {
		t.Errorf("正常执行不该报错：%v", err)
	}
	_, err := fwExecReal("/bin/sh", []string{"-c", "echo 'Error: ALREADY_ENABLED: x' >&2; exit 1"}, fwOpTimeout)
	if err == nil || !strings.Contains(err.Error(), "ALREADY_ENABLED") {
		t.Errorf("要带上系统原话，实际：%v", err)
	}
	_, err = fwExecReal("/bin/sleep", []string{"5"}, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Errorf("超时要报超时，实际：%v", err)
	}
}

// ---------- 第四轮：输入边界 ----------

// 用户写 1.2.3.4/24，iptables 实际执行的是 1.2.3.0/24。
// 台账要是原样存 1.2.3.4/24，看着像只挡了一个地址，其实整个网段都被框进去了。
func TestFwSourceNormalizesCIDR(t *testing.T) {
	cases := map[string]string{
		"1.2.3.4/24":      "1.2.3.0/24",
		"1.2.3.0/24":      "1.2.3.0/24",
		"1.2.3.4/32":      "1.2.3.4/32",
		"10.1.2.3/8":      "10.0.0.0/8",
		"192.168.5.77/16": "192.168.0.0/16",
		"1.2.3.4":         "1.2.3.4", // 裸地址保持原样，不补 /32
		"0.0.0.0/0":       "0.0.0.0/0",
	}
	for in, want := range cases {
		got, why := fwSource(in)
		if why != "" {
			t.Errorf("%q 不该被拒：%s", in, why)
			continue
		}
		if got != want {
			t.Errorf("%q 规范成 %q，期望 %q", in, got, want)
		}
	}
}

// 只认 0.0.0.0/0 是不够的：半个互联网的网段一样能把自己锁死。
func TestFwSourceBroad(t *testing.T) {
	old := fwLocalIPs
	fwLocalIPs = func() []net.IP { return []net.IP{net.ParseIP("10.0.0.5").To4()} }
	defer func() { fwLocalIPs = old }()

	broad := []string{"0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1", "10.0.0.0/8", "10.0.0.0/24", "0.0.0.0/7", "11.0.0.0/8"}
	narrow := []string{"1.2.3.0/24", "192.168.1.0/24", "1.2.3.4", "8.8.8.8/32", "172.16.0.0/16"}
	for _, s := range broad {
		if !fwSourceBroad(s) {
			t.Errorf("%q 应当算宽泛（会圈进服务器自己）", s)
		}
	}
	for _, s := range narrow {
		if fwSourceBroad(s) {
			t.Errorf("%q 不该算宽泛", s)
		}
	}
}

// 第二道保险不能只挡 0.0.0.0/0。
func TestFwRuleDangerCoversBroadRanges(t *testing.T) {
	old := fwLocalIPs
	fwLocalIPs = func() []net.IP { return []net.IP{net.ParseIP("10.0.0.5").To4()} }
	defer func() { fwLocalIPs = old }()

	blocked := []FirewallRule{
		{Action: "deny", Port: "22", Source: "0.0.0.0/0"},
		{Action: "deny", Port: "22", Source: "0.0.0.0/1"},
		{Action: "deny", Port: "22", Source: "128.0.0.0/1"},
		{Action: "deny", Port: "22", Source: "10.0.0.0/8"},
		{Action: "deny", Port: "8888", Source: "0.0.0.0/1"},
		{Action: "deny", Port: "80,8888", Source: "0.0.0.0/0"},
	}
	for _, r := range blocked {
		if fwRuleDanger(r, 8888) == "" {
			t.Errorf("deny %s from %s 会把人锁在外面，应当拦下", r.Port, r.Source)
		}
	}
	allowed := []FirewallRule{
		{Action: "deny", Port: "22", Source: "1.2.3.0/24"}, // 小网段，不含自己
		{Action: "deny", Port: "80", Source: "0.0.0.0/0"},  // 不是 22 也不是面板端口
		{Action: "allow", Port: "22", Source: "0.0.0.0/0"}, // 放行不会锁死
		{Action: "deny", Port: "22", Source: "1.2.3.4"},    // 单个地址
	}
	for _, r := range allowed {
		if d := fwRuleDanger(r, 8888); d != "" {
			t.Errorf("%s %s from %s 不该被拦，却报了：%s", r.Action, r.Port, r.Source, d)
		}
	}
}

// 填 80,80 只该插一条，不该插两条一模一样的。
func TestFwPortsDedup(t *testing.T) {
	got, why := fwPorts("80,80,443,080")
	if why != "" {
		t.Fatalf("不该被拒：%s", why)
	}
	if len(got) != 2 || got[0] != "80" || got[1] != "443" {
		t.Errorf("应当只剩 80 和 443，实际 %v", got)
	}
}

// ===== 原 firewall_persist_test.go =====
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
