package panel

// iptables 规则的"开机还在"。
//
// 背景：这台机器如果没开 firewalld/ufw，面板只能直接写 iptables。iptables 只活在内存里，
// 一重启全清空——台账却还写着"已生效"。用户以为 22 之外的某个端口还拦着，其实早敞开了。
//
// 为什么不用 `iptables-save > /etc/iptables/rules.v4` 那一套：
//   1. 那份文件要不要生效取决于机器上装没装 netfilter-persistent，装了才算数；
//   2. 更麻烦的是它是**整张表**的快照。机器上若有 Docker，Docker 自己的链和端口映射
//      也在快照里，开机恢复一份旧快照会把 Docker 后来才加的东西顶掉，甚至顶掉新版 Docker 的链。
//      这不是我们能替用户拍的板。
//
// 所以这里的做法是：装一个自己的 oneshot 服务，开机后调 `sanyi-panel restore-firewall`，
// 只把**台账里记着、当初确实用 iptables 下发成功的那几条**重新打一遍。
// 只碰我们自己的规则，别人的一概不动；出问题也只是"没恢复上"，不是"把别人的删了"。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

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
