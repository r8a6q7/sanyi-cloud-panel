package panel

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ===== 原 firewall_apply.go =====
const (
	fwKindFirewalld = "firewalld"
	fwKindUFW       = "ufw"
	fwKindIptables  = "iptables"
	fwKindNone      = "none"

	// 单条防火墙命令的超时。正常毫秒级，12 秒足够；万一系统卡住也不能没完没了。
	fwOpTimeout = 12 * time.Second
	// 一次撤回用多久算超时。
	fwUndoTimeout = 5 * time.Second

	// 规则条数上限。每多一条就多一次系统调用、页面多渲染一行，
	// 不封顶的话台账和页面都能被拖垮。
	maxFwRules = 200
)

// fwTotalBudget 一次下发/撤回的总预算。
// 这些操作是在面板的全局写锁里跑的：真卡住的话整站都会连着没响应，
// 所以必须有个硬上限，超了就停手、并且把已经打进去的撤回来。
// 用 var 而不是 const，是为了测试能把它调小来真验一次超时回滚。
var fwTotalBudget = 40 * time.Second

// clipRunes 按字符数截断，避免把中文截成半个；超了就在末尾加个省略号。
func clipRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

type fwBackend struct {
	Kind   string `json:"kind"`
	Active bool   `json:"active"`
	Note   string `json:"note"`
}

// detectFirewall 老实识别这台机器现在靠哪套在干活。
// 老代码只看"命令存不存在"就报"运行中"，那是假的：firewalld 装着没开也算运行中。
// fwDetect 是"这台机器到底用哪套防火墙"的入口。抽成变量只为测试能钉住某一支，
// 生产里就是 detectFirewall 本身。
var fwDetect = detectFirewall

func detectFirewall() fwBackend {
	hasFirewalld := fwProbe("command -v firewall-cmd") != ""
	if hasFirewalld {
		if strings.TrimSpace(fwProbe("systemctl is-active firewalld 2>/dev/null")) == "active" &&
			strings.TrimSpace(fwProbe("firewall-cmd --state 2>/dev/null")) == "running" {
			return fwBackend{Kind: fwKindFirewalld, Active: true, Note: "用 firewalld 下发，永久生效，重启也在"}
		}
	}
	hasUFW := fwProbe("command -v ufw") != ""
	if hasUFW {
		first := fwProbe("ufw status 2>/dev/null | head -1")
		if strings.Contains(first, "Status: active") {
			return fwBackend{Kind: fwKindUFW, Active: true, Note: "用 ufw 下发，立即生效"}
		}
	}
	if hasFirewalld || hasUFW {
		// 装了但没开。这时候直写 iptables 是能生效的（没人管这张表），
		// 但要说清楚：重启以后就没了，而且用户可能以为开着的防火墙在管。
		if fwProbe("command -v iptables") != "" {
			return fwBackend{Kind: fwKindIptables, Active: true,
				Note: "firewalld/ufw 装了但没在跑，改成直接写 iptables：立即生效，但重启后会丢"}
		}
		return fwBackend{Kind: fwKindNone, Active: false, Note: "装了防火墙工具但都没启用，下发不了，只能登记"}
	}
	if fwProbe("command -v iptables") != "" {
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
		// 存规范形式：填 "022" 也存成 "22"，否则台账里看着像另一个端口
		v := strconv.Itoa(n)
		// 填 "80,80" 只留一份：不去重的话系统里会插两条一模一样的规则，
		// 台账里也显示成 "80,80"，看着像两个端口。
		dup := false
		for _, e := range out {
			if e == v {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, "端口没填"
	}
	if len(out) > 10 {
		return nil, "一次最多 10 个端口，多了拆成几条登记"
	}
	return out, ""
}

// fwSource 把用户填的来源规范化，顺手挡住写进去也跑不通的写法。
// 返回（规范值，为什么不行）。
func fwSource(src string) (string, string) {
	s := strings.TrimSpace(src)
	if s == "" || s == "*" || s == "any" || s == "all" {
		return "0.0.0.0/0", ""
	}
	if strings.Contains(s, ":") {
		return "", "来源只支持 IPv4。这台机器上 firewalld 和 iptables 对 IPv6 的处理不一致，写进去容易只生效一半，先不做"
	}
	// 单个 IP 原样留着，不补 /32：firewalld 的 source address、iptables 的 -s
	// 都认裸地址，而 ufw 最标准的写法也是裸地址，补了反而多一层不确定。
	if ip := net.ParseIP(s); ip != nil {
		return s, ""
	}
	if _, ipnet, err := net.ParseCIDR(s); err == nil {
		// 存网段的起始地址，不存用户随手写的那个 IP。
		// 用户写 1.2.3.4/24，iptables 实际执行的是 1.2.3.0/24——
		// 台账却写着 1.2.3.4/24，看着像只动了那一个地址，其实整个网段都被框进去了。
		// 填 deny 的时候这就是"本想挡一个 IP，结果挡了一个网段"。
		return ipnet.String(), ""
	}
	return "", "来源得是 IPv4 地址（像 1.2.3.4）或网段（像 10.0.0.0/8）。全部都放就填 0.0.0.0/0"
}

// bootID 内核这次开机的唯一标识，重启一次就换一个。
func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// fwCheckOne 问系统：这条规则（这一个端口）现在到底在不在。
// 只认 iptables 的 -C，它是精确比对；firewalld / ufw 没有等价的单条查询，返回 unknown。
func fwCheckOne(rule FirewallRule, port string) string {
	_, args, _, _, err := fwBuildArgs(fwKindIptables, rule, port)
	if err != nil || len(args) < 3 {
		return "unknown"
	}
	// args 是 ["-I","INPUT","-s",src,...]，核对时把前两段换成 "-C INPUT"
	cmd := "iptables -C INPUT " + strings.Join(args[2:], " ") + "; echo rc=$?"
	out := fwProbe(cmd)
	switch {
	case strings.Contains(out, "rc=0"):
		return "ok"
	case strings.Contains(out, "rc=1"):
		return "missing"
	}
	return "unknown"
}

// fwStale 台账上写着"已生效"，但系统里其实已经没了。
//
// 现在能确定的只有一种：当初是用 iptables 写进去的，中途重启过——iptables 只写内存，
// 一重启全清空。firewalld 和 ufw 写的是永久规则，重启还在，不算。
// 老数据没记 boot_id 的一律不判（宁可不说，也别瞎报警）。
func fwStale(r FirewallRule, cur string) bool {
	if r.Applied != 1 || r.BootID == "" || cur == "" || r.Backend != fwKindIptables {
		return false
	}
	return r.BootID != cur
}

// fwSrcNet 把台账里的来源写法统一成网段，裸地址按 /32 算。
func fwSrcNet(s string) *net.IPNet {
	if ip := net.ParseIP(s); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return &net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)}
		}
		return nil
	}
	if _, n, err := net.ParseCIDR(s); err == nil {
		return n
	}
	return nil
}

// fwSrcOverlap 两个来源范围有没有交集。裸地址按 /32 比。
func fwSrcOverlap(a, b string) bool {
	if a == b {
		return true
	}
	na, nb := fwSrcNet(a), fwSrcNet(b)
	if na == nil || nb == nil {
		return false
	}
	return na.Contains(nb.IP) || nb.Contains(na.IP)
}

// fwPortOverlap 两份端口清单（"80,443" 这种）有没有共同端口。
func fwPortOverlap(a, b string) bool {
	set := map[string]bool{}
	for _, p := range strings.Split(a, ",") {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	for _, p := range strings.Split(b, ",") {
		if set[strings.TrimSpace(p)] {
			return true
		}
	}
	return false
}

// fwConflicts 挑出"同一个端口、动作相反、来源还重叠、并且已经生效"的老规则。
//
// 为什么要单独挑：系统里是后生效的排最前面（iptables 插链首）。新下发一条会
// 盖住老的，可页面上老的那条还显示"已生效"——用户要是不懂这层，就会以为
// "我明明留了一条拦住它的"，结果门是开着的。
func fwConflicts(rules []FirewallRule, rule FirewallRule, selfID int) []FirewallRule {
	var out []FirewallRule
	for _, o := range rules {
		if o.ID == selfID || o.Applied != 1 {
			continue
		}
		if o.Protocol != rule.Protocol || o.Action == rule.Action {
			continue
		}
		if !fwPortOverlap(o.Port, rule.Port) || !fwSrcOverlap(o.Source, rule.Source) {
			continue
		}
		out = append(out, o)
	}
	return out
}

// fwConflictWord 把"被盖住的那条"说成人话，接在操作结果后面。
func fwConflictWord(o FirewallRule) string {
	act := map[string]string{"deny": "拦住", "allow": "放行"}[o.Action]
	return "另外提醒一句：你已经有一条「" + act + " " + o.Port + "/" + o.Protocol +
		"，来源 " + o.Source + "」在生效着。系统里是后下的排前面，所以这两条一起看，算数的是新这条。"
}

// fwRuleDanger 这单规则执行完会不会把用户自己关在外面。返回空字符串表示安全。
func fwRuleDanger(rule FirewallRule, panelPort int) string {
	if rule.Action != "deny" {
		return ""
	}
	src, why := fwSource(rule.Source)
	if why != "" {
		return why
	}
	if !fwSourceBroad(src) {
		return "" // 只封某个小范围来源，基本不会连自己一起封死
	}
	// 必须按数字比，不能比字符串：填 "022" 或 "08888" 也是同一个端口，
	// 字符串比不出相等，但 iptables 照样会把它当成 22 / 8888 执行。
	for _, p := range strings.Split(rule.Port, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			continue
		}
		if n == 22 {
			return "这条会把 22 端口（SSH 远程登录）" + fwScopeWord(src) + "关掉。执行完你就连不上服务器了，只能去云控制台救——所以面板不执行它"
		}
		if n == panelPort {
			return "这条会把面板自己的 " + strconv.Itoa(panelPort) + " 端口" + fwScopeWord(src) + "关掉。执行完这个页面就打不开了——所以面板不执行它"
		}
	}
	return ""
}

// fwScopeWord 说清这条规则到底封了多大一片——写 0.0.0.0/0 和写 10.0.0.0/8
// 都算"会锁死自己"，但原因一个是全覆盖、一个是范围太大，
// 所以这里只说"多半会把你自己也圈进去"，不能硬说网段里就有本机地址。
func fwScopeWord(src string) string {
	if src == "0.0.0.0/0" {
		return "对整个互联网"
	}
	return "对 " + src + " 这一片（范围太大，多半会把你自己也圈进去）"
}

// fwLocalIPs 本机的 IPv4 地址（不含回环）。抽成变量，测试能换。
var fwLocalIPs = localIPv4s

func localIPv4s() []net.IP {
	var out []net.IP
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
			out = append(out, ip4)
		}
	}
	return out
}

// fwSourceBroad 这个来源是不是"宽到很可能把服务器自己也框进去"。
//
// 只认 0.0.0.0/0 是不够的：0.0.0.0/1、128.0.0.0/1 各占半个互联网，
// 10.0.0.0/8 是内网常见段，这些配上 deny 22 或面板端口照样能把自己锁在外面，
// 而原来的判断全放过去了——两道保险等于只有一道。
//
// 所以：网段前缀 ≤ 8（覆盖至少 1/256 个互联网），或者网段里含有本机地址，都算宽。
func fwSourceBroad(src string) bool {
	if src == "0.0.0.0/0" {
		return true
	}
	_, ipnet, err := net.ParseCIDR(src)
	if err != nil {
		return false // 裸 IP，就一个地址
	}
	if ones, bits := ipnet.Mask.Size(); bits == 32 && ones <= 8 {
		return true
	}
	for _, ip := range fwLocalIPs() {
		if ipnet.Contains(ip) {
			return true
		}
	}
	return false
}

// fwBuildArgs 按后端算出"下发"和"撤回"各要跑什么。两条命令都由规则本身推导，
// 不缓存上次执行的字符串，改了规则也能正确撤回。
func fwBuildArgs(kind string, rule FirewallRule, port string) (applyBin string, applyArgs []string, revokeBin string, revokeArgs []string, err error) {
	proto := strings.ToLower(rule.Protocol)
	if proto != "tcp" && proto != "udp" {
		return "", nil, "", nil, fmt.Errorf("协议只支持 tcp 或 udp")
	}
	src, why := fwSource(rule.Source)
	if why != "" {
		return "", nil, "", nil, fmt.Errorf("%s", why)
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
		if src == "0.0.0.0/0" {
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
// fwExec / fwProbe 是"真正去动系统"的两个出口，抽成变量只为一件事：
// 让单元测试能换掉它们。firewalld 和 ufw 这两支在一台只有 iptables 的机器上
// 永远跑不到，不换掉执行器就只能靠肉眼读代码——那不算验证过。
var (
	fwExec  = fwExecReal
	fwProbe = runCmd
)

func fwRun(bin string, args []string) (string, error) {
	return fwExec(bin, args, fwOpTimeout)
}

func fwExecReal(bin string, args []string, timeout time.Duration) (string, error) {
	out, code, err := runRoot(bin, args, timeout)
	return out, fwExplain(bin, out, code, err)
}

// fwExplain 把"命令没成"翻译成用户能看懂的一句话。
// 单独拎出来是为了能测——原来的写法必须真的 spawn 一个进程，
// 跑测试的环境不是 root 就永远测不到，等于这句话没人验过。
// 超时的时候输出经常是空的，这时候得把"为什么"说清楚，
// 否则用户只看到"没成功："后面一片空白。
func fwExplain(bin, out string, code int, err error) error {
	if err == nil && code == 0 {
		return nil
	}
	reason := firstLine(out)
	switch {
	case reason != "":
		// 系统有话说就以它为准
	case err != nil && strings.Contains(err.Error(), "超时"):
		reason = "命令卡住超时了"
	case err != nil && code > 0 && strings.Contains(err.Error(), "exit status"):
		// Go 给的 "exit status 2" 是英文，换成中文更好懂
		reason = "退出码 " + strconv.Itoa(code) + "，系统没给任何提示"
	case err != nil:
		reason = err.Error()
	case code != 0:
		reason = "退出码 " + strconv.Itoa(code)
	default:
		reason = "没有输出，退出码 0 但命令异常"
	}
	if err != nil {
		return fmt.Errorf("执行 %s 没成功：%s", bin, reason)
	}
	return fmt.Errorf("%s 报错：%s", bin, reason)
}

// fwErrSaysExists 这条规则在系统里本来就有一模一样的。
// firewalld 重复添加会报 ALREADY_ENABLED 且退出码非 0——不认这个的话，
// 用户点两次「生效」以后就永远失败，而且因为台账没标生效、撤回按钮都不出现。
func fwErrSaysExists(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "already_enabled") || strings.Contains(m, "already enabled")
}

// fwErrSaysMissing 系统里本来就没有这条规则，撤回时算已经撤掉了。
// 各家措辞不一样，全列上：
//
//	firewalld  -> Warning: NOT_ENABLED: ...
//	ufw        -> Could not delete non-existent rule
//	iptables   -> Bad rule (does a matching rule exist in that chain?)
func fwErrSaysMissing(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	for _, s := range []string{
		"not_enabled", "not enabled", "no rule", "not exist", "nonexistent",
		"could not find", "could not delete", "bad rule", "does a matching rule exist",
		"no chain",
	} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// fwApply 把单条规则真的打到系统上，并返回实际用的后端。
// 返回后端是为了让台账记的是"真的下发时用的那套"，而不是事后重新探测一遍——
// 探测要多跑三条系统命令，而且机器上刚好有变动的话会记成另一套。
func fwApply(rule FirewallRule) (string, error) {
	be := fwDetect()
	if be.Kind == fwKindNone {
		return "", fmt.Errorf("%s", be.Note)
	}
	ports, why := fwPorts(rule.Port)
	if why != "" {
		return "", fmt.Errorf("%s", why)
	}
	if d := fwRuleDanger(rule, Port); d != "" {
		return "", fmt.Errorf("%s", d)
	}
	start := time.Now()
	for _, p := range ports {
		if time.Since(start) > fwTotalBudget {
			fwRollback(be.Kind, rule, ports, p)
			return "", fmt.Errorf("防火墙命令响应太慢，%d 个端口跑了 %s 还没完。已经停下并撤回了前面生效的部分，过一会儿再试", len(ports), fwTotalBudget)
		}
		// iptables 的 -I 不查重：同一条插两次，系统里就是两条，撤回只删得掉一条，
		// 剩下那条既显示"未生效"、实际还在拦着。插之前先问一句：已经有了就别插。
		// （不是多余的谨慎：面板认定"重启后丢了"只是按开机标识推的，系统里未必真没了。）
		if be.Kind == fwKindIptables && fwCheckOne(rule, p) == "ok" {
			continue
		}
		bin, args, _, _, err := fwBuildArgs(be.Kind, rule, p)
		if err != nil {
			return "", err
		}
		if _, err := fwRun(bin, args); err != nil {
			// firewalld 里已经有这条一模一样的永久规则：说明之前下发过，
			// 当作成功，别再报错把人卡在"点多少次都失败"的状态里。
			if be.Kind == fwKindFirewalld && fwErrSaysExists(err) {
				continue
			}
			// 一条规则带多个端口时，前面的已经打进去了。
			// 不能留下"台账说没生效、系统里其实生效了"的半截状态，
			// 否则用户以后既看不到也撤不掉。回滚已经成功的端口。
			fwRollback(be.Kind, rule, ports, p)
			// 回滚是"尽力而为"，回滚自己也可能失败。与其让用户猜门到底开没开，
			// 不如问一句系统，把剩下的原样报出来。
			left := fwLeftover(be.Kind, rule, ports)
			if len(left) > 0 {
				return "", fmt.Errorf("%v。已经试着把打进去的部分撤回来，但系统里还剩 %s 这几条没撤掉——点上面的「核对一下」能看到，也可以再点一次「撤回」", err, strings.Join(left, "、"))
			}
			return "", fmt.Errorf("%v。打进去的部分已经撤回来了，系统里没留东西，可以放心重试", err)
		}
	}
	if be.Kind == fwKindFirewalld {
		// --permanent 只写配置，不 reload 不生效
		if _, err := fwRun("firewall-cmd", []string{"--reload"}); err != nil {
			// 这一步失败最阴：永久配置里已经有这条了，只是运行时还没加载。
			// 面板会告诉用户"没成功"，可下一次谁 reload、或者机器一重启，
			// 它自己就冒出来了——一条用户以为不存在、也从来撤不掉的规则。
			// 所以必须立刻把刚写进永久配置的那部分抹掉。
			fwRollback(be.Kind, rule, ports, "")
			return "", fmt.Errorf("规则已经写进永久配置了，但让防火墙重新加载时失败：%v。刚写进去的部分已经撤掉，这次算没生效", err)
		}
	}
	return be.Kind, nil
}

// fwLeftover 数一数：这次下发实际上在系统里留下了哪些端口。
// 只有 iptables 能逐条问得清楚，别的后端老实说"不知道"，返回空。
func fwLeftover(kind string, rule FirewallRule, ports []string) []string {
	if kind != fwKindIptables {
		return nil
	}
	var left []string
	for _, p := range ports {
		if fwCheckOne(rule, p) == "ok" {
			left = append(left, p)
		}
	}
	return left
}

// fwRollback 把已经成功打进去的端口撤回来，best-effort，不再往上冒错。
func fwRollback(kind string, rule FirewallRule, ports []string, failedAt string) {
	for _, p := range ports {
		if p == failedAt {
			return // 到失败那个就停，后面的本来就没打进去
		}
		_, _, bin, args, err := fwBuildArgs(kind, rule, p)
		if err != nil {
			continue
		}
		fwExec(bin, args, fwUndoTimeout)
	}
	if kind == fwKindFirewalld {
		fwExec("firewall-cmd", []string{"--reload"}, fwUndoTimeout)
	}
}

// fwRevoke 撤回单条规则。规则本来就不在系统里，也算撤回成功（要幂等，
// 否则用户手工删过一次以后就永远撤不掉了）。
func fwRevoke(rule FirewallRule) error {
	be := fwDetect()
	if be.Kind == fwKindNone {
		return fmt.Errorf("%s", be.Note)
	}
	ports, why := fwPorts(rule.Port)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	var lastErr error
	start := time.Now()
	for _, p := range ports {
		if time.Since(start) > fwTotalBudget {
			if lastErr == nil {
				lastErr = fmt.Errorf("防火墙命令响应太慢，撤到一半先停下了。刷新看看还有没有标着「已生效」的，再点一次撤回")
			}
			break
		}
		_, _, bin, args, err := fwBuildArgs(be.Kind, rule, p)
		if err != nil {
			return err
		}
		if _, err := fwRun(bin, args); err != nil {
			if fwErrSaysMissing(err) {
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
	if lastErr == nil {
		return nil
	}
	// 撤到一半出岔子，最想知道的是"现在门到底还关着几条"。
	// 与其让用户自己数，不如问一句系统。问不到就老实说问不到。
	if be.Kind == fwKindIptables {
		if left := fwLeftover(be.Kind, rule, ports); len(left) > 0 {
			return fmt.Errorf("%v。系统里这几条还在：%s，再点一次「撤回」试试", lastErr, strings.Join(left, "、"))
		}
		return fmt.Errorf("%v。实际上已经都撤掉了，刷新一下页面看看", lastErr)
	}
	return fmt.Errorf("%v。这套防火墙没法逐条确认撤干净没有，去系统里看一眼更保险", lastErr)
}

// ---------- HTTP ----------

// apiFirewallVerify 拿系统里的实际情况，跟台账逐条对一遍。
//
// 台账是"当时下发成功"的记账，不是实时状态：手工清过、重启过，它都不知道。
// 这个接口就是让人随时能问一句"你写的那些，现在还在吗"。
func apiFirewallVerify(w http.ResponseWriter, r *http.Request) {
	be := detectFirewall()
	if be.Kind != fwKindIptables {
		failJSON(w, "这套防火墙（"+be.Kind+"）没提供逐个查询的办法，核对不了。看「系统里」那一列的重启提示就行", 1)
		return
	}
	checked, missing := 0, []map[string]any{}
	for _, rule := range db.Rules {
		if rule.Applied != 1 {
			continue
		}
		ports, why := fwPorts(rule.Port)
		if why != "" {
			continue
		}
		bad := false
		for _, p := range ports {
			checked++
			if fwCheckOne(rule, p) != "ok" {
				bad = true
			}
		}
		if bad {
			missing = append(missing, map[string]any{
				"id": rule.ID, "port": rule.Port, "protocol": rule.Protocol,
				"source": rule.Source, "action": rule.Action,
			})
		}
	}
	db.logOp(sessionOf(r).Username, "核对防火墙", fmt.Sprintf("查了 %d 条，缺 %d 条", checked, len(missing)))
	okJSON(w, map[string]any{"checked": checked, "missing": missing}, "核对完了")
}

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
	// 重启后丢了的那条不算"已经生效"：不然用户看到提示、想重新下发也被挡住，
	// 只能先去点一次撤回再点生效，绕一圈。
	if rule.Applied == 1 && !fwStale(rule, bootID()) {
		// 不挡这一下的话，手快点两次、或者网络慢前端重试一次，iptables 就会插进
		// 两条一模一样的规则（-I 不查重），而台账只有一条——撤回时只删掉一条，
		// 系统里永远剩一条既显示"未生效"、实际还在拦着的规则。
		failJSON(w, "这条已经显示生效了，不用重复下发。要是你手工把系统里的删了，先点「撤回」再点「生效」", 1)
		return
	}
	// 自保检查放在闸门之前：这种规则连确认都不给点，说清楚为什么不执行
	if d := fwRuleDanger(rule, Port); d != "" {
		failJSON(w, d, 1)
		return
	}
	if !sysGuardGate(w, r, fmt.Sprintf("把这台机器的防火墙改成：%s %s %s/%s（来源 %s）",
		map[bool]string{true: "放行", false: "拒绝"}[rule.Action != "deny"],
		rule.Port, rule.Protocol, rule.Direction, rule.Source)) {
		return
	}
	kind, err := fwApply(rule)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 先判断再写，不在临界区里早退——临界区里 return 一次就会把锁漏掉，
	// 而 db.mu 是普通互斥锁，漏一次整块面板（连令牌认证都过不去）就永久卡死。
	db.mu.Lock()
	found := idx < len(db.Rules) && db.Rules[idx].ID == id
	if found {
		db.Rules[idx].Applied = 1
		db.Rules[idx].Backend = kind
		db.Rules[idx].AppliedAt = now()
		db.Rules[idx].BootID = bootID()
	}
	db.mu.Unlock()
	if !found {
		failJSON(w, "规则刚被改动过，刷新看看", 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "防火墙规则生效", fmt.Sprintf("%s/%s 来源 %s", rule.Port, rule.Protocol, rule.Source))
	msg := "规则已经在系统防火墙上生效了"
	if cs := fwConflicts(db.Rules, rule, id); len(cs) > 0 {
		msg += "。" + fwConflictWord(cs[0])
	}
	okJSON(w, nil, msg)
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
	if idx < len(db.Rules) && db.Rules[idx].ID == id {
		db.Rules[idx].Applied = 0
		db.Rules[idx].AppliedAt = ""
		db.Rules[idx].Backend = ""
	}
	db.mu.Unlock()
	db.save()
	db.logOp(sessionOf(r).Username, "防火墙规则撤回", fmt.Sprintf("%s/%s 来源 %s", rule.Port, rule.Protocol, rule.Source))
	msg := "已从系统防火墙撤回，规则还留在台账里"
	// 撤回之后，同一端口上要是还剩一条反动作的老规则，行为会当场翻过来：
	// 用户刚点了"撤回放行"，一刷新发现连不上了，会当成面板出毛病。
	if cs := fwConflicts(db.Rules, rule, id); len(cs) > 0 {
		msg += "。不过要留神：同一端口上还有一条「" +
			map[string]string{"deny": "拦住", "allow": "放行"}[cs[0].Action] + " " +
			cs[0].Port + "/" + cs[0].Protocol + "，来源 " + cs[0].Source + "」在生效着，现在算数的是它。"
	}
	okJSON(w, nil, msg)
}

// ===== 原 firewall_persist.go =====
const (
	// 开关（存在设置表里，跟着台账走）
	fwPersistKey = "fw_persist"

	// 自己的开机服务。名字带 sanyi 前缀，写清楚只干这一件事
	fwUnitName = "sanyi-firewall-restore.service"

	// 开机恢复完了写一份结果，面板启动时读它，才知道"这几条是真的补回来了"，
	// 而不是拿着旧的开机标识继续骗自己。
	fwRestoreMarker = "firewall-restore.json"
)

// fwRestoreReport 开机那一次恢复的结果。只有同一轮开机写下的才算数。
type fwRestoreReport struct {
	BootID  string   `json:"boot_id"`
	At      string   `json:"at"`
	OKIDs   []int    `json:"ok_ids"`
	Failed  []string `json:"failed,omitempty"`
	Skipped string   `json:"skipped,omitempty"`
}

// fwUnitPath 服务文件放在哪。做成变量只为让测试能指到临时目录——
// 真去写 /etc/systemd/system 那是拿测试机当试验田。
var fwUnitPath = "/etc/systemd/system/" + fwUnitName

// fwSystemctl 调 systemctl 的出口，测试换掉它就不用真去动本机的服务管理。
var fwSystemctl = func(args ...string) (string, int, error) {
	return runRoot("systemctl", args, fwOpTimeout)
}

func fwMarkerPath() string { return filepath.Join(DataDir, fwRestoreMarker) }

// fwPersistEnabled 用户有没有打开"开机补回来"。
func fwPersistEnabled() bool {
	return strings.TrimSpace(db.getSetting(fwPersistKey)) == "1"
}

// fwSystemdReady 这台机器能不能用 systemd 服务。
// 判据是 /run/systemd/system 这个目录：systemctl 命令在容器里也常装着，
// 但那个目录只有 systemd 真当 1 号进程时才存在——只看命令会得出相反的结论。
func fwSystemdReadyReal() bool {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	_, err := exec.LookPath("systemctl")
	return err == nil
}

// fwSystemdReady 这台机器有没有 systemd。抽成变量，测试能钉住"有/没有"两条路。
var fwSystemdReady = fwSystemdReadyReal

// fwPersistUnit 生成服务文件内容。数据目录和端口写死进去：
// 开机那一刻没有任何人给它传环境变量，只能自己带着。
func fwPersistUnit() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("找不到面板自己的程序路径：%v", err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return "", fmt.Errorf("面板程序路径不对：%v", err)
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=三亿控云面板：开机把面板记着的 iptables 规则补回来\n")
	// 网络起来之后再补，避免跟系统自己的防火墙脚本抢着改同一张表
	b.WriteString("After=network.target\n")
	b.WriteString("ConditionPathExists=" + filepath.Join(DataDir, "store.json") + "\n")
	b.WriteString("\n[Service]\n")
	b.WriteString("Type=oneshot\n")
	b.WriteString("Environment=\"SANYI_DATA_DIR=" + DataDir + "\"\n")
	b.WriteString("Environment=\"SANYI_PANEL_PORT=" + strconv.Itoa(Port) + "\"\n")
	b.WriteString("ExecStart=\"" + exe + "\" restore-firewall\n")
	// 这条失败不该让整台机器起不来，也不该一直重试：恢复不上就算了，
	// 页面上"重启后丢了"照常提示，用户点一下就能补。
	b.WriteString("SuccessExitStatus=0\n")
	b.WriteString("\n[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String(), nil
}

// fwPersistInstall 写服务文件并设成开机启动。**不立刻启动**：
// 规则现在就在系统里，再跑一遍是多余的（虽然 fwApply 会查重，但没必要）。
func fwPersistInstall() error {
	if !fwSystemdReady() {
		return fmt.Errorf("这台机器没有在跑 systemd（比如是容器里），做不了开机自动恢复。规则照样能下发，只是重启后要手动补一下")
	}
	content, err := fwPersistUnit()
	if err != nil {
		return err
	}
	if err := os.WriteFile(fwUnitPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("写服务文件没成功：%v", err)
	}
	if out, code, err := fwSystemctl("daemon-reload"); err != nil || code != 0 {
		return fmt.Errorf("systemctl daemon-reload 没成功：%s", firstLine(out+errText(err)))
	}
	if out, code, err := fwSystemctl("enable", fwUnitName); err != nil || code != 0 {
		return fmt.Errorf("systemctl enable 没成功：%s", firstLine(out+errText(err)))
	}
	return nil
}

// fwPersistUninstall 关掉并删掉服务文件。删掉之后开机不再恢复，规则还是现在这样。
func fwPersistUninstall() error {
	if !fwSystemdReady() {
		return nil
	}
	// disable --now：万一正在跑也一起停掉；报错不致命，下面照样删文件
	fwSystemctl("disable", "--now", fwUnitName)
	if err := os.Remove(fwUnitPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删服务文件没成功：%v", err)
	}
	fwSystemctl("daemon-reload")
	_ = os.Remove(fwMarkerPath())
	return nil
}

// fwPersistState 页面上那一格要显示的全部信息。
func fwPersistState() map[string]any {
	be := fwDetect()
	unitThere := false
	if _, err := os.Stat(fwUnitPath); err == nil {
		unitThere = true
	}
	note := ""
	switch {
	case be.Kind == fwKindFirewalld || be.Kind == fwKindUFW:
		note = "这台机器用的是 " + be.Kind + "，它的规则本来就存在硬盘上，重启还在，这一项不用开"
	case be.Kind == fwKindNone:
		note = "这台机器没有可用的防火墙后端，规则只能登记，这一项没有意义"
	case !fwSystemdReady():
		note = "这台机器没有在跑 systemd（容器里很常见），做不了开机自动恢复；规则能下发，但重启后要手动补"
	}
	return map[string]any{
		"enabled": fwPersistEnabled(),
		// can：这台机器开不开得起来（后端是 iptables 且 systemd 在）
		"can":       be.Kind == fwKindIptables && fwSystemdReady(),
		"installed": unitThere,
		"unit":      fwUnitName,
		"backend":   be.Kind,
		"systemd":   fwSystemdReady(),
		"note":      note,
	}
}

// fwPersistApplyMarker 面板启动时读开机那一次的恢复结果。
//
// 为什么非要这一步：规则是"另一次开机"下发时记的 boot_id，重启后对不上，
// 页面就会报"重启后丢了"——可它明明刚被补回来。只有恢复服务亲口说"这几条成了"，
// 才敢把开机标识改成这一轮的。
func fwPersistApplyMarker() bool {
	rep, err := readFirewallRestore()
	if err != nil {
		return false
	}
	return fwPersistApplyMarkerRep(rep)
}

// fwPersistApplyMarkerRep 拿一份已经读出来的结果文件去对账。拆出来是为了让"盯文件"
// 那段能直接喂数据，不用为测一个循环去造假文件。
func fwPersistApplyMarkerRep(rep fwRestoreReport) bool {
	if len(rep.OKIDs) == 0 {
		return false
	}
	cur := bootID()
	if cur == "" || rep.BootID != cur {
		return false // 不是这一轮开机写的，不算数
	}
	ok := map[int]bool{}
	for _, id := range rep.OKIDs {
		ok[id] = true
	}
	changed := 0
	for i := range db.Rules {
		r := &db.Rules[i]
		if r.Backend != fwKindIptables || !ok[r.ID] || r.BootID == rep.BootID {
			continue
		}
		r.BootID = rep.BootID
		r.AppliedAt = rep.At
		changed++
	}
	if changed > 0 {
		db.save()
		db.logOp("开机", "防火墙规则自动补回", fmt.Sprintf("%d 条（%s）", changed, rep.At))
		return true
	}
	return false
}

// 开机后盯结果文件盯多久、隔多久看一眼。抽成变量只为测试能调到毫秒级。
var (
	fwMarkerWatchWindow = 90 * time.Second
	fwMarkerStep        = 2 * time.Second
)

// fwPersistWatchMarker 面板起来后，在后台盯一会儿开机结果文件。
//
// 为什么非要盯：开机那一刻，补规则的服务和面板自己是**并行**起来的，谁先谁后
// systemd 不管。面板先起来、结果文件还没写出来，就对不上账，页面照样把刚补回来
// 的规则报成"重启后丢了"——这是自己造的谎，必须堵。
// 真机踩过一次：重启后 iptables 里规则明明回来了，台账里的开机标识还是上一轮的。
func fwPersistWatchMarker() int {
	return fwWatchMarkerFor(fwMarkerWatchWindow, fwMarkerStep)
}

// fwWatchMarkerFor 盯 window 那么久、每 step 看一眼；等到"这一轮开机"的结果文件
// 就对一次账然后收工，返回对了几次（正常是 1，一直没等到就是 0）。
func fwWatchMarkerFor(window, step time.Duration) int {
	applied := 0
	deadline := time.Now().Add(window)
	for {
		rep, err := readFirewallRestore()
		if err == nil && rep.BootID != "" && rep.BootID == bootID() {
			if fwPersistApplyMarkerRep(rep) {
				applied++
			}
			return applied
		}
		if time.Now().After(deadline) {
			return applied
		}
		time.Sleep(step)
	}
}

func readFirewallRestore() (fwRestoreReport, error) {
	var rep fwRestoreReport
	b, err := os.ReadFile(fwMarkerPath())
	if err != nil {
		return rep, err
	}
	err = json.Unmarshal(b, &rep)
	return rep, err
}

func writeFirewallRestore(rep fwRestoreReport) {
	b, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return
	}
	_ = os.WriteFile(fwMarkerPath(), b, 0o600)
}

// runFirewallRestore 是 `sanyi-panel restore-firewall` 的实现。
// 只做一件事：把台账读出来，交给下面那段纯逻辑，写完结果就退。
func runFirewallRestore() int {
	db = loadStore()
	rep := restoreFirewallRules(db)
	writeFirewallRestore(rep)
	if len(rep.OKIDs) > 0 || len(rep.Failed) > 0 {
		fmt.Fprintf(os.Stdout, "补回 %d 条，失败 %d 条\n", len(rep.OKIDs), len(rep.Failed))
	}
	return 0
}

// restoreFirewallRules 真正补规则的那段。抽出来是为了能被测试直接喂一份台账，
// 不用去碰真的 store.json。
//
// 三条自我约束：
//   - 只认 backend=iptables 的规则；firewalld/ufw 的规则本来就落盘，不碰。
//   - 每条都要过 fwApply 里的自保检查（22 / 面板端口 + 大面积来源，一律不执行）。
//   - 一条失败不影响别的，最后把成没成如实写进结果文件。
func restoreFirewallRules(s *Store) fwRestoreReport {
	rep := fwRestoreReport{BootID: bootID(), At: time.Now().Format("2006-01-02 15:04:05")}
	be := fwDetect()
	if be.Kind != fwKindIptables {
		rep.Skipped = "这台机器用的是 " + be.Kind + "，规则本来就存在硬盘上，不用补"
		return rep
	}
	if s == nil {
		rep.Skipped = "台账没读出来，先不补"
		return rep
	}
	for _, r := range s.Rules {
		if r.Applied != 1 || r.Backend != fwKindIptables {
			continue
		}
		if _, err := fwApply(r); err != nil {
			rep.Failed = append(rep.Failed, strconv.Itoa(r.ID)+"："+clipRunes(err.Error(), 120))
			continue
		}
		rep.OKIDs = append(rep.OKIDs, r.ID)
	}
	return rep
}

// errText 把 error 变成日志里能看的一句话（nil 时给空串）。
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---------- 两个接口 ----------

// apiFirewallPersistGet 只读：这块现在什么状态。
func apiFirewallPersistGet(w http.ResponseWriter, r *http.Request) {
	okJSON(w, fwPersistState(), "ok")
}

// apiFirewallPersistSet 开/关"开机补回来"。
// 走系统操作闸门：这是往 /etc/systemd/system 里写服务、改开机启动项，算动系统。
func apiFirewallPersistSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enable bool `json:"enable"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	st := fwPersistState()
	if req.Enable {
		if !sysGuardGate(w, r, "装一个开机自动补 iptables 规则的服务") {
			return
		}
		if st["can"] != true {
			msg := strVal(st, "note")
			if msg == "" {
				msg = "这台机器现在开不了这一项"
			}
			failJSON(w, msg, 1)
			return
		}
		if err := fwPersistInstall(); err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		db.setSetting(fwPersistKey, "1")
		db.logOp(userNameOf(r), "打开防火墙开机自动补回", fwUnitName+"（现有规则会在下次开机后自动补回来）")
	} else {
		if !sysGuardGate(w, r, "关掉并删掉开机自动补 iptables 规则的服务") {
			return
		}
		if err := fwPersistUninstall(); err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		db.setSetting(fwPersistKey, "0")
		db.logOp(userNameOf(r), "关掉防火墙开机自动补回", "服务已删掉，规则现在不动，重启后照旧会丢")
	}
	st = fwPersistState()
	st["msg"] = "好了"
	if req.Enable {
		st["msg"] = "开好了。以后这台机器重启，面板会在开机几秒后把这 " + strconv.Itoa(countIptablesRules()) + " 条规则按原样补回来"
	} else {
		st["msg"] = "关掉了。规则现在还在系统里，只是重启之后不会再自动补"
	}
	okJSON(w, st, "ok")
}

// userNameOf 记日志用：本请求是谁发起的（会话没有名字时给个空串，别炸）。
func userNameOf(r *http.Request) string {
	if s := sessionOf(r); s != nil {
		return s.Username
	}
	return ""
}

// countIptablesRules 数一下台账里真正靠 iptables 生效着的规则有几条，
// 用来跟用户说清"补的是哪几条"。
func countIptablesRules() int {
	n := 0
	for _, r := range db.Rules {
		if r.Applied == 1 && r.Backend == fwKindIptables {
			n++
		}
	}
	return n
}
