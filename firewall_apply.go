package main

// 防火墙真实下发。
//
// 这里最容易出的事故不是"规则没生效"，是"规则太生效了"——一条 deny 22 打下去，
// 用户当场掉线，面板也进不去，只能去云控制台 VNC 救。
//
// 所以这个文件的第一原则不是功能，是**别把人锁在门外**：
//   - 拒绝类规则如果覆盖面包含 22 或面板端口，直接不执行，说清原因
//   - 三套后端（firewalld / ufw / iptables）各写各的命令，不混用
//   - 每条规则都能撤回，撤回按规则本身重新算命令，不依赖上次存下的字符串

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	fwKindFirewalld = "firewalld"
	fwKindUFW       = "ufw"
	fwKindIptables  = "iptables"
	fwKindNone      = "none"

	fwOpTimeout = 30 * time.Second
)

type fwBackend struct {
	Kind   string `json:"kind"`
	Active bool   `json:"active"`
	Note   string `json:"note"`
}

// detectFirewall 老实识别这台机器现在靠哪套在干活。
// 老代码只看"命令存不存在"就报"运行中"，那是假的：firewalld 装着没开也算运行中。
func detectFirewall() fwBackend {
	hasFirewalld := runCmd("command -v firewall-cmd") != ""
	if hasFirewalld {
		if strings.TrimSpace(runCmd("systemctl is-active firewalld 2>/dev/null")) == "active" &&
			strings.TrimSpace(runCmd("firewall-cmd --state 2>/dev/null")) == "running" {
			return fwBackend{Kind: fwKindFirewalld, Active: true, Note: "用 firewalld 下发，永久生效，重启也在"}
		}
	}
	hasUFW := runCmd("command -v ufw") != ""
	if hasUFW {
		first := runCmd("ufw status 2>/dev/null | head -1")
		if strings.Contains(first, "Status: active") {
			return fwBackend{Kind: fwKindUFW, Active: true, Note: "用 ufw 下发，立即生效"}
		}
	}
	if hasFirewalld || hasUFW {
		// 装了但没开。这时候直写 iptables 是能生效的（没人管这张表），
		// 但要说清楚：重启以后就没了，而且用户可能以为开着的防火墙在管。
		if runCmd("command -v iptables") != "" {
			return fwBackend{Kind: fwKindIptables, Active: true,
				Note: "firewalld/ufw 装了但没在跑，改成直接写 iptables：立即生效，但重启后会丢"}
		}
		return fwBackend{Kind: fwKindNone, Active: false, Note: "装了防火墙工具但都没启用，下发不了，只能登记"}
	}
	if runCmd("command -v iptables") != "" {
		return fwBackend{Kind: fwKindIptables, Active: true,
			Note: "这台机器没开 firewalld/ufw，直接写 iptables：立即生效，但重启后会丢"}
	}
	return fwBackend{Kind: fwKindNone, Active: false, Note: "这台机器没检测到防火墙工具，只能登记，下发不了"}
}

// fwPorts 把 "80,443" 拆开并校验。故意不支持端口段：
// 段写错一个字符就可能把 22 包进去，而收益（少写几条）小得可怜。
func fwPorts(port string) ([]string, string) {
	var out []string
	for _, seg := range strings.Split(port, ",") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		n, err := strconv.Atoi(seg)
		if err != nil || n < 1 || n > 65535 {
			return nil, "端口只能填数字，多个用逗号分开，比如 80,443（不支持 8000-9000 这种段）"
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		return nil, "端口没填"
	}
	if len(out) > 10 {
		return nil, "一次最多 10 个端口，多了拆成几条登记"
	}
	return out, ""
}

// fwRuleDanger 这单规则执行完会不会把用户自己关在外面。返回空字符串表示安全。
func fwRuleDanger(rule FirewallRule, panelPort string) string {
	if rule.Action != "deny" {
		return ""
	}
	src := strings.TrimSpace(rule.Source)
	if src != "" && src != "0.0.0.0/0" && src != "::/0" && src != "*" {
		return "" // 只封某个来源，不会连自己一起封死
	}
	for _, p := range strings.Split(rule.Port, ",") {
		p = strings.TrimSpace(p)
		if p == "22" {
			return "这条会把 22 端口（SSH 远程登录）对整个互联网关掉。执行完你就连不上服务器了，只能去云控制台救——所以面板不执行它"
		}
		if p == panelPort {
			return "这条会把面板自己的 " + panelPort + " 端口关掉。执行完这个页面就打不开了——所以面板不执行它"
		}
	}
	return ""
}

// fwBuildArgs 按后端算出"下发"和"撤回"各要跑什么。两条命令都由规则本身推导，
// 不缓存上次执行的字符串，改了规则也能正确撤回。
func fwBuildArgs(kind string, rule FirewallRule, port, panelPort string) (applyBin string, applyArgs []string, revokeBin string, revokeArgs []string, err error) {
	proto := strings.ToLower(rule.Protocol)
	if proto != "tcp" && proto != "udp" {
		return "", nil, "", nil, fmt.Errorf("协议只支持 tcp 或 udp")
	}
	src := strings.TrimSpace(rule.Source)
	if src == "" {
		src = "0.0.0.0/0"
	}
	allow := rule.Action != "deny"

	switch kind {
	case fwKindFirewalld:
		verdict := "accept"
		if !allow {
			verdict = "drop"
		}
		rich := fmt.Sprintf(`rule family="ipv4" source address="%s" port port="%s" protocol="%s" %s`, src, port, proto, verdict)
		return "firewall-cmd", []string{"--permanent", "--add-rich-rule=" + rich},
			"firewall-cmd", []string{"--permanent", "--remove-rich-rule=" + rich}, nil

	case fwKindUFW:
		verb := "allow"
		if !allow {
			verb = "deny"
		}
		// ufw 的 from 不接受 0.0.0.0/0 当"任意"，写成 any
		from := src
		if src == "0.0.0.0/0" || src == "::/0" || src == "*" {
			from = "any"
		}
		args := []string{verb, "from", from, "to", "any", "port", port, "proto", proto}
		return "ufw", args, "ufw", append([]string{"delete"}, args...), nil

	case fwKindIptables:
		target := "ACCEPT"
		if !allow {
			target = "DROP"
		}
		args := []string{"-I", "INPUT", "-s", src, "-p", proto, "--dport", port, "-j", target}
		rev := []string{"-D", "INPUT", "-s", src, "-p", proto, "--dport", port, "-j", target}
		return "iptables", args, "iptables", rev, nil
	}
	return "", nil, "", nil, fmt.Errorf("这台机器没有可用的防火墙后端，下发不了")
}

// fwRun 跑一条防火墙命令。code != 0 时报中文原因，把原始输出带上，别让人猜。
func fwRun(bin string, args []string) (string, error) {
	out, code, err := runRoot(bin, args, fwOpTimeout)
	if err != nil {
		return out, fmt.Errorf("执行 %s 没成功：%s", bin, firstLine(out))
	}
	if code != 0 {
		return out, fmt.Errorf("%s 报错：%s", bin, firstLine(out))
	}
	return out, nil
}

// fwApply 把单条规则真的打到系统上。成功后调用方负责标记 applied。
func fwApply(rule FirewallRule) error {
	be := detectFirewall()
	if be.Kind == fwKindNone {
		return fmt.Errorf("%s", be.Note)
	}
	ports, why := fwPorts(rule.Port)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	if d := fwRuleDanger(rule, itoa(Port)); d != "" {
		return fmt.Errorf("%s", d)
	}
	for _, p := range ports {
		bin, args, _, _, err := fwBuildArgs(be.Kind, rule, p, itoa(Port))
		if err != nil {
			return err
		}
		if _, err := fwRun(bin, args); err != nil {
			// 一条规则带多个端口时，前面的已经打进去了。
			// 不能留下"台账说没生效、系统里其实生效了"的半截状态，
			// 否则用户以后既看不到也撤不掉。回滚已经成功的端口。
			fwRollback(be.Kind, rule, ports, p)
			return err
		}
	}
	if be.Kind == fwKindFirewalld {
		// --permanent 只写配置，不 reload 不生效
		if _, err := fwRun("firewall-cmd", []string{"--reload"}); err != nil {
			return err
		}
	}
	return nil
}

// fwRollback 把已经成功打进去的端口撤回来，best-effort，不再往上冒错。
func fwRollback(kind string, rule FirewallRule, ports []string, failedAt string) {
	for _, p := range ports {
		if p == failedAt {
			return // 到失败那个就停，后面的本来就没打进去
		}
		_, _, bin, args, err := fwBuildArgs(kind, rule, p, itoa(Port))
		if err != nil {
			continue
		}
		fwRun(bin, args)
	}
	if kind == fwKindFirewalld {
		fwRun("firewall-cmd", []string{"--reload"})
	}
}

// fwRevoke 撤回单条规则。规则本来就不在系统里，也算撤回成功（要幂等，
// 否则用户手工删过一次以后就永远撤不掉了）。
func fwRevoke(rule FirewallRule) error {
	be := detectFirewall()
	if be.Kind == fwKindNone {
		return fmt.Errorf("%s", be.Note)
	}
	ports, why := fwPorts(rule.Port)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	var lastErr error
	for _, p := range ports {
		_, _, bin, args, err := fwBuildArgs(be.Kind, rule, p, itoa(Port))
		if err != nil {
			return err
		}
		if _, err := fwRun(bin, args); err != nil {
			out := strings.ToLower(err.Error())
			if strings.Contains(out, "no rule") || strings.Contains(out, "not exist") ||
				strings.Contains(out, "could not find") || strings.Contains(out, "bad rule") {
				continue // 系统里本来就没有，当撤回成功
			}
			lastErr = err
		}
	}
	if be.Kind == fwKindFirewalld {
		if _, err := fwRun("firewall-cmd", []string{"--reload"}); err != nil && lastErr == nil {
			lastErr = err
		}
	}
	return lastErr
}

// ---------- HTTP ----------

func apiFirewallStatus(w http.ResponseWriter, r *http.Request) {
	be := detectFirewall()
	applied := 0
	for _, ru := range db.Rules {
		if ru.Applied == 1 {
			applied++
		}
	}
	okJSON(w, map[string]any{
		"backend": be, "applied_count": applied, "total": len(db.Rules),
		"panel_port": Port,
	}, "ok")
}

// apiFirewallApply 下发一条规则。走系统操作闸门：这是改系统防火墙，不是记账。
func apiFirewallApply(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	idx := -1
	for i := range db.Rules {
		if db.Rules[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "规则不存在，刷新看看", 1)
		return
	}
	rule := db.Rules[idx]
	// 自保检查放在闸门之前：这种规则连确认都不给点，说清楚为什么不执行
	if d := fwRuleDanger(rule, itoa(Port)); d != "" {
		failJSON(w, d, 1)
		return
	}
	if !sysGuardGate(w, r, fmt.Sprintf("把这台机器的防火墙改成：%s %s %s/%s（来源 %s）",
		map[bool]string{true: "放行", false: "拒绝"}[rule.Action != "deny"],
		rule.Port, rule.Protocol, rule.Direction, rule.Source)) {
		return
	}
	if err := fwApply(rule); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.mu.Lock()
	db.Rules[idx].Applied = 1
	db.Rules[idx].Backend = detectFirewall().Kind
	db.Rules[idx].AppliedAt = now()
	db.mu.Unlock()
	db.save()
	db.logOp(sessionOf(r).Username, "防火墙规则生效", fmt.Sprintf("%s/%s 来源 %s", rule.Port, rule.Protocol, rule.Source))
	okJSON(w, nil, "规则已经在系统防火墙上生效了")
}

func apiFirewallRevoke(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	idx := -1
	for i := range db.Rules {
		if db.Rules[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "规则不存在，刷新看看", 1)
		return
	}
	rule := db.Rules[idx]
	if rule.Applied != 1 {
		failJSON(w, "这条还没下发过，不用撤回", 1)
		return
	}
	if !sysGuardGate(w, r, fmt.Sprintf("从系统防火墙里撤回 %s/%s（来源 %s）", rule.Port, rule.Protocol, rule.Source)) {
		return
	}
	if err := fwRevoke(rule); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.mu.Lock()
	db.Rules[idx].Applied = 0
	db.Rules[idx].AppliedAt = ""
	db.mu.Unlock()
	db.save()
	db.logOp(sessionOf(r).Username, "防火墙规则撤回", fmt.Sprintf("%s/%s 来源 %s", rule.Port, rule.Protocol, rule.Source))
	okJSON(w, nil, "已从系统防火墙撤回，规则还留在台账里")
}
