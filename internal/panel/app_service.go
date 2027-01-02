package panel

// 应用托管（一期后半）：面板替你把常驻程序管起来。
//
// 一期前半（app_host.go）只做反代：程序由用户自己跑，面板生成一段 nginx 配置转发过去。
// 这留下两个口子：机器一重启，程序不会自己起来；程序崩了，没人拉它。页面上只能写
// "记得自己跑起来"，等于把最要紧的活又还给用户。这个文件补的就是这两条。
//
// 一条应用变成 systemd 单元 `sanyi-app-<名字>.service`：
//   - 开机自启（WantedBy=multi-user.target）
//   - 崩了 3 秒后自动拉起（Restart=always）
//   - 日志进 journald，面板给个入口看最近几行
//   - 跑在专用系统用户下，**不是 root**
//
// 安全口径（这块是拿真命令在系统上执行，必须写死）：
//   1. 专用用户 `sanyi-app-<名字>`：useradd --system、不给 home、shell 是 nologin。
//      用户的程序出问题只坏它自己的东西，动不了面板和别人的站。
//   2. ExecStart 不经 shell：systemd 直接 exec，`;` `&&` `|` `>` 都不是命令分隔符。
//      这是 systemd 白送的一层保护，比我们自己写过滤器可靠。
//   3. 命令里不许有换行 / `%` / `$`。换行能往 unit 里注入新指令；`%` 会被 systemd
//      当 specifier 展开；`$` 会被它拿 Environment 替换——三个都会让"你看到的命令"
//      和"真正执行的命令"不是一条，出问题查不明白。
//   4. 第一个词必须是**绝对路径**且当前存在、可执行。相对路径在 systemd 里本来就不
//      认（除非写 ExecSearchPath），在这里拦下比让它开机失败好。
//   5. 工作目录必须落在 /www、/opt、/srv、/home 下面，且不许是这些根本身。
//      /etc、/root、/usr、/var 一律不收——把程序的工作目录设在 /etc 里，
//      等于给了一个能改系统配置的落脚点。
//   6. 资源上限走 cgroup（MemoryMax），用内存账里"应用预留"那一份按应用数分摊。
//      算不出来就不写，宁可不管也不能瞎写一个把程序饿死的数。
//   7. 面板永远不替用户改程序的代码和依赖，只负责"起、停、看日志"。

import (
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
	// appSvcPrefix 单元名与系统用户名的统一前缀。带 sanyi 是为了在
	// `systemctl list-units` 和 `id` 的输出里一眼分清哪些是面板管的。
	appSvcPrefix = "sanyi-app-"

	appSvcRunManual  = "manual"
	appSvcRunService = "service"

	appSvcOpTimeout = 30 * time.Second

	// appSvcWorkDirRoots 允许当工作目录的根。只收"放应用代码"的地方。
	appSvcWorkDirRoots = "/www,/opt,/srv,/home"
)

// appSvcUnitName 单元名。名字本身在建应用时已经限死字符集（小写字母数字短横线），
// 这里不再二次校验，但所有出口都走这个函数，避免有一处忘了加前缀。
func appSvcUnitName(name string) string { return appSvcPrefix + name + appSvcSuffix }

// appSvcUserName 专用系统用户名。systemd 里 User= 用这个名字。
func appSvcUserName(name string) string { return appSvcPrefix + name }

// appSvcUnitPath 单元文件路径。做成变量是为了让测试能指到临时目录，
// 真往 /etc/systemd/system 写就是拿测试机当试验田。
var appSvcUnitPathFn = func(name string) string {
	return filepath.Join("/etc/systemd/system", appSvcUnitName(name))
}

// appSvcSystemctl 调 systemctl 的出口，测试换掉它就不用真动服务管理。
var appSvcSystemctl = func(args ...string) (string, int, error) {
	return runRoot("systemctl", args, appSvcOpTimeout)
}

// appSvcRun 跑一条普通命令的出口（useradd、id、journalctl 这些）。
var appSvcRun = func(bin string, args ...string) (string, int, error) {
	return runRoot(bin, args, appSvcOpTimeout)
}

// appSvcSystemdReady 这台机器有没有在跑 systemd。
// 判据跟 firewall_persist.go 一致：看 /run/systemd/system 这个目录，
// 而不是看 systemctl 命令在不在——容器里常常装了命令但没有 systemd 当 1 号进程。
var appSvcSystemdReady = func() bool {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	_, err := exec.LookPath("systemctl")
	return err == nil
}

// appSvcSplitCommand 把用户填的命令拆成 argv，并且**替 systemd 挡住注入**。
//
// 只做三件事：拒绝换行 / % / $，按空白拆分（支持单双引号包住带空格的参数），
// 第一个词必须是绝对路径。不做变量展开、不做重定向——那些明确不支持，
// 在报错里说清楚，而不是"看着支持了其实没生效"。
func appSvcSplitCommand(cmd string) ([]string, error) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return nil, fmt.Errorf("启动命令不能空着，比如 /usr/bin/node /www/myapp/app.js")
	}
	if strings.ContainsAny(cmd, "\n\r") {
		return nil, fmt.Errorf("启动命令里不能有换行。要跑多条命令请自己写成一个脚本，这里只填一条")
	}
	if strings.Contains(cmd, "%") {
		return nil, fmt.Errorf("启动命令里不能有百分号（systemd 会把它当特殊符号展开）。确实需要就写进脚本里")
	}
	if strings.Contains(cmd, "$") {
		return nil, fmt.Errorf("启动命令里不能有美元符（systemd 不会像 shell 那样展开变量，写了反而和你以为的不一样）。需要变量就写进启动脚本")
	}

	var argv []string
	var cur strings.Builder
	var quote byte
	started := false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			started = true
		case c == ' ' || c == '\t':
			if started {
				argv = append(argv, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("启动命令里的引号没配对")
	}
	if started {
		argv = append(argv, cur.String())
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("启动命令是空的")
	}
	if !strings.HasPrefix(argv[0], "/") {
		return nil, fmt.Errorf("第一个词要写程序的完整路径，比如 /usr/bin/node，不能只写 node")
	}
	return argv, nil
}

// appSvcValidateWorkDir 工作目录必须是绝对路径、落在允许的根下面、且不是根本身。
func appSvcValidateWorkDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("要填工作目录，就是程序启动时所在的那个文件夹，比如 /www/myapp")
	}
	if !strings.HasPrefix(dir, "/") {
		return fmt.Errorf("工作目录要写完整路径，从 / 开头")
	}
	if strings.Contains(dir, "..") {
		return fmt.Errorf("工作目录里不能有 ..")
	}
	clean := filepath.Clean(dir)
	colon := false
	for _, root := range strings.Split(appSvcWorkDirRoots, ",") {
		if clean == root {
			return fmt.Errorf("工作目录不能是 %s 本身，要指到具体那个程序目录，比如 %s/myapp", root, root)
		}
		if strings.HasPrefix(clean, root+"/") {
			colon = true
		}
	}
	if !colon {
		return fmt.Errorf("工作目录要放在 %s 下面。放在 /etc、/root、/usr、/var 这些地方不收——程序出问题时不该能碰到系统本身",
			strings.ReplaceAll(appSvcWorkDirRoots, ",", " 或 "))
	}
	return nil
}

// appSvcMemMB 这条应用该给多少内存上限。
//
// 用内存账里"应用/常驻进程预留"那一份，按当前要管的应用条数均分。
// 不做"每条单独配"是因为 2G 的小机器上用户根本算不动这个账，而内存账已经算过一次了。
// 算不出来（读不到内存）就返回 0，调用方就不写 MemoryMax——宁可不管，也不能瞎给一个。
// appSvcMemPlan 这条应用该给多少内存上限，0 表示不给。
//
// 三件事必须一起成立，缺一条就是记账不平：
//
//  1. 不能让每条各按 AppMB/当前条数 拿。第一版就是这么写的：8G 机器上建第 1 条
//     拿 819M（应用预算全给它了），第 2 条再拿 409M，两条合计 1228M > 预算 819M。
//     多出来的从数据库和 PHP 的账里挤——账面总和超过 100%，D-003 那条红线当场破掉。
//  2. 所以改成"预算按最多 budgetAppSlots 条预先切好"，每条只拿自己那一份，
//     再和"还剩多少没分出去"取小。这样任意条数下总和都 ≤ AppMB。
//  3. 老应用的单元一律不重写。重写会做两件事：daemon-reload，以及把上限调小——
//     正在跑的程序如果已经吃超了新上限，当场被 cgroup 杀掉。加一条应用把别人的
//     服务搞死，这比账不平更糟。代价是"删了应用之后老的不自动放大"，这个可以忍：
//     宁可少给，不能突然掐死。
//
// existing 是已经分出去的那几条的上限（读单元得来，不是重新算）。纯函数，喂假内存能测。
func appSvcMemPlan(totalMB int, existing []int64) (int64, string) {
	if totalMB <= 0 {
		return 0, ""
	}
	b := splitMemoryBudget(int64(totalMB), true)
	if b.AppMB <= 0 {
		return 0, "这台机器不到 2G，不给常驻进程留内存预算，所以没设上限——它能吃到别的程序的内存"
	}
	share := b.AppMB / budgetAppSlots
	if share < appSvcMemFloorMB {
		share = appSvcMemFloorMB
	}
	var allocated int64
	for _, v := range existing {
		allocated += v
	}
	left := b.AppMB - allocated
	if left < appSvcMemFloorMB {
		return 0, "常驻进程的内存预算（" + mbText(b.AppMB) + "，按 " + itoa(budgetAppSlots) +
			" 条分）已经分完了，这一条没设上限——它不受限，也可能挤到别的程序"
	}
	if share > left {
		share = left
	}
	if share < appSvcMemFloorMB {
		return 0, "常驻进程的内存预算（" + mbText(b.AppMB) + "）快分完了，这一条只剩 " +
			mbText(left) + "，低于 " + mbText(appSvcMemFloorMB) + " 给了等于没给，所以没设上限"
	}
	return share, ""
}

// budgetAppSlots 应用预算按几条来分。
//
// 取 4 是个取舍：VPS 面板上挂 2~5 个常驻程序是常态，按 4 分能让每条拿到 1/4 的
// 应用预算（8G 机上每条 204M，跑个 Node 够用）；按 1 分等于第一条就吃光，按 8 分
// 小机器上每条都掉到地板附近，给了和没给一样。
const budgetAppSlots = 4

// appSvcAllocatedMB 这台机器上已经分出去多少内存上限：挨个儿读托管应用的单元。
//
// 为什么不重新算一遍每条的份额再加总：单元是系统实际执行的那份，账会随条数变，
// 混着算必然对不上。读单元是唯一诚实的方式。
func appSvcAllocatedMB() []int64 {
	return appSvcAllocatedMBExcept("")
}

// appSvcAllocatedMBExcept 跟 appSvcAllocatedMB 一样，但把自己那条刨掉。
// 重装自己的时候，它现在占着的那份上限要先腾出来，否则等于自己跟自己抢。
func appSvcAllocatedMBExcept(skip string) []int64 {
	out := make([]int64, 0, len(db.Apps))
	for _, a := range db.Apps {
		if a.Run != appSvcRunService || a.Name == skip {
			continue
		}
		if v := appSvcUnitMemLimit(a.Name); v > 0 {
			out = append(out, v)
		}
	}
	return out
}

// appSvcMemFloorMB 单条应用的下限。低于这个数，Node/Java 这类程序一起来就被 OOM 杀掉，
// 给了等于没给，反而让人以为"面板给了 32M 所以它老死"。
const appSvcMemFloorMB = 64

// appSvcSettleWait 建完服务后等这么久再看它站不站得住。
//
// systemctl restart 返回 0 只说明动作执行了，不代表进程活着；Type=simple 的服务
// 起来就崩，restart 照样返回 0。等一秒足够让 RestartSec=3 之外的立即崩溃暴露出来
// （起来就退的进程会在毫秒级退出，systemd 马上记一次 NRestarts）。
// 再长就白白拖慢建应用；再短可能错过。
const appSvcSettleWait = 1500 * time.Millisecond

// appSvcSettleWaitFor 建完服务后判断它到底站不站得住。
//
// 光等一个固定时间不够：单元里 RestartSec=3，程序起来就退的话，第一次自动重启要
// 等到 3 秒后才发生，这时候 NRestarts 还是 0——只等 1.5 秒看它，永远看不到"崩了"。
// 真机上就是这么漏过去的：/usr/bin/false 建完，界面上写着"程序已经按你的命令起来了"。
//
// 分两步：
//  1. 正常程序（Type=simple）进程 fork 出来就是 active，1.5 秒足够看到 active。
//  2. 如果不是 active 而是在 activating（说明它退过一次、正在等自动重启），或者已经
//     failed/dead，就再等 1.5 秒，让第一次自动重启发生，把 NRestarts 看出来。
//
// 正常启动的服务只多花 1.5 秒；起不来的最多 3 秒，值得。
func appSvcSettleWaitFor(name string) appSvcState {
	time.Sleep(appSvcSettleWait)
	st := appSvcReadState(name)
	if st.Active == "active" && st.Sub == "running" {
		return st
	}
	time.Sleep(appSvcSettleWait)
	return appSvcReadState(name)
}

// appSvcRenderUnit 生成单元文件正文。
//
// 只写必要项：起得来、崩了能拉起、日志能看、权限收住。不写 CPUQuota、不写 IO 权重——
// 这些得按实测调，没实测参数就是拍脑袋，先不给。
func appSvcRenderUnit(a App, memMB int64) (string, error) {
	argv, err := appSvcSplitCommand(a.Command)
	if err != nil {
		return "", err
	}
	if err := appSvcValidateWorkDir(a.WorkDir); err != nil {
		return "", err
	}
	workDir := filepath.Clean(strings.TrimSpace(a.WorkDir))
	user := appSvcUserName(a.Name)

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=三亿控云面板应用：" + a.Name + "\n")
	// 网络起来再起程序：程序多半要监听端口，网络栈没好就绑不上
	b.WriteString("After=network.target\n")
	b.WriteString("\n[Service]\n")
	b.WriteString("Type=simple\n")
	b.WriteString("User=" + user + "\n")
	b.WriteString("Group=" + user + "\n")
	b.WriteString("WorkingDirectory=" + workDir + "\n")
	b.WriteString("ExecStart=" + strings.Join(argv, " ") + "\n")
	// 崩了 3 秒后拉起。RestartSec 太长会让"kill 掉 30 秒内回来"这条验收不过，
	// 太短又会在程序启动就崩时疯狂重启刷日志，3 秒是折中。
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=3\n")
	b.WriteString("StandardOutput=journal\n")
	b.WriteString("StandardError=journal\n")
	// 安全收口：不提权、独立 /tmp、系统目录只读。
	// 不加 ProtectHome：工作目录允许放在 /home 下，加了会直接起不来。
	b.WriteString("NoNewPrivileges=yes\n")
	b.WriteString("PrivateTmp=yes\n")
	b.WriteString("ProtectSystem=full\n")
	if memMB > 0 {
		b.WriteString("MemoryMax=" + strconv.FormatInt(memMB, 10) + "M\n")
	}
	b.WriteString("\n[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String(), nil
}

// appSvcEnsureUser 建专用系统用户。已经有了就跳过（幂等，方便重装）。
func appSvcEnsureUser(name string) error {
	user := appSvcUserName(name)
	if out, code, err := appSvcRun("id", "-u", user); err == nil && code == 0 && strings.TrimSpace(out) != "" {
		return nil
	}
	// --system：系统用户，不占普通用户的 uid 段
	// --no-create-home：不建家目录，工作目录是用户自己指定的那个
	// --shell nologin：登不进去。这个用户只用来"降权跑程序"，不该有登录能力
	out, code, err := appSvcRun("useradd", "--system", "--no-create-home",
		"--shell", "/usr/sbin/nologin", "--comment", "三亿控云面板应用 "+name, user)
	if err != nil || code != 0 {
		return fmt.Errorf("建专用用户 %s 失败：%s", user, firstLine(out))
	}
	return nil
}

// appSvcRemoveUser 删专用用户。程序文件不删（那是用户的代码）。
func appSvcRemoveUser(name string) {
	_, _, _ = appSvcRun("userdel", appSvcUserName(name))
}

// appSvcInstall 把一条应用装成服务：建用户 → 写单元 → daemon-reload → enable → 重启。
//
// 为什么最后是 restart 而不是 start：重装（改命令、改目录）时服务可能已经在跑，
// 光 start 不会重新读单元文件，用户会以为改了没生效。
func appSvcInstall(a App, memLimitMB int64) error {
	err := appSvcInstallInner(a, memLimitMB)
	if err == nil {
		return nil
	}
	// 谁弄脏谁擦。装到一半失败（单元写了但 enable 不过、或者程序起来就崩）会留下
	// 单元文件和专用账号；应用又没进台账，用户想删都没地方删。更糟的是 enable 已成功
	// 而 restart 失败的那种单元——每次开机 systemd 都会试着拉起一个面板已经不认的
	// 程序，日志一直刷，还没人知道它从哪来的。
	_ = appSvcUninstall(a.Name)
	return err
}

// appSvcInstallInner 真正的安装步骤。拆出来只为了上面那层能在失败时统一回滚。
// appSvcBootWarn 装完（或改完之后）看一眼它到底站不站得住，站不住就返回一句
// 要跟着消息一起回去的提醒。
//
// 建应用和改应用都得看这一眼：systemctl restart 返回 0 只代表"动作执行了"，
// 程序一起来就退它也算成功。改应用这边一开始漏了这一步——真机上把命令改成
// /usr/bin/false，页面照样报"服务已经重起"。
func appSvcBootWarn(name string) string {
	st := appSvcSettleWaitFor(name)
	if st.UnitFound && (st.Restarts > 0 || st.Active == "failed" || st.Sub == "dead") {
		return "不过这个程序一起来就退了（系统已经开始反复拉起它）。多半是命令写错、缺依赖、或者端口被别的程序占着——点「看日志」看它自己说了什么"
	}
	return ""
}

// appSvcCheckWorkDir 用服务账号自己的身份探一下工作目录进不进得去。
//
// 为什么要单独这一步：工作目录属主是 root、权限 700 的时候，systemd 在启动
// 阶段就 CHDIR 失败，然后按 Restart=always 一直重试——面板这边 systemctl
// restart 拿到的是成功，用户看到的是"建好了、但一起来就退"，于是他去查命令、
// 查依赖、查端口，就是想不到是目录权限。真机上就是这么撞见的：拿 root:700
// 的目录当工作目录，/bin/sleep 60 建完照样报"起来了、又退了"。
//
// 用 runuser 以它的身份跑一下 test -x，不改目录权限，只检查。专用账号是
// nologin 的，runuser 不需要 shell 也能切过去。
func appSvcCheckWorkDir(user, wd string) error {
	if _, code, err := appSvcRun("runuser", "-u", user, "--", "test", "-x", wd); err != nil || code != 0 {
		return fmt.Errorf("专用账号 %s 进不去工作目录 %s：这个目录的属主或权限不对，它没法在里面启动程序。"+
			"把目录放开再建（比如 chmod o+rx，或者把属主改成 %s）", user, wd, user)
	}
	return nil
}

func appSvcInstallInner(a App, memLimitMB int64) error {
	if !appSvcSystemdReady() {
		return fmt.Errorf("这台机器没有在跑 systemd（比如是容器里），管不了常驻进程。程序可以自己跑，反照样样能用")
	}
	body, err := appSvcRenderUnit(a, memLimitMB)
	if err != nil {
		return err
	}
	if err := appSvcEnsureUser(a.Name); err != nil {
		return err
	}
	if a.WorkDir != "" {
		if err := appSvcCheckWorkDir(appSvcUserName(a.Name), a.WorkDir); err != nil {
			return err
		}
	}
	path := appSvcUnitPathFn(a.Name)
	if _, code, werr := runRootStdinText("tee", []string{path}, body, appSvcOpTimeout); werr != nil || code != 0 {
		return fmt.Errorf("单元文件没写进去：确认面板有 root 权限")
	}
	if _, code, err := appSvcSystemctl("daemon-reload"); err != nil || code != 0 {
		return fmt.Errorf("systemd 没重新加载配置（daemon-reload 失败）")
	}
	unit := appSvcUnitName(a.Name)
	if _, code, err := appSvcSystemctl("enable", unit); err != nil || code != 0 {
		return fmt.Errorf("设开机自启失败：%s", unit)
	}
	// NRestarts 是这个单元被自动拉起的累计次数，restart 不会把它清零，只有
	// reset-failed 才清。不清的话，改命令会把上一版的崩溃记录带过来，
	// 明明新命令站得住，也会被判成"一起来就退"（真机上就是这么误报的：
	// 先改成 /usr/bin/false 崩了几次，再改回 /bin/sleep 300，照样报"一起来就退"）。
	_, _, _ = appSvcSystemctl("reset-failed", unit)
	if out, code, err := appSvcSystemctl("restart", unit); err != nil || code != 0 {
		return fmt.Errorf("启动失败：%s", firstLine(out))
	}
	return nil
}

// appSvcUninstall 摘掉服务：先停再 disable，最后删单元。
// 顺序有讲究：先 disable 再 stop 的话，中间这几百毫秒里如果机器刚好重启，它会又起来。
// appSvcUninstall 摘掉服务。返回"没能清干净"的地方，nil 表示干净。
//
// 为什么要返回错误而不是一律 ignore：停不掉的时候进程还在跑、端口还占着，用户删了
// 应用却以为它没了——以后再建同名应用会因端口被占而失败，还查不出谁占的。
// 这种"删了其实还在"的事必须让人知道，哪怕拦不住。
func appSvcUninstall(name string) error {
	if !appSvcSystemdReady() {
		return nil
	}
	unit := appSvcUnitName(name)
	var bad []string
	if out, code, err := appSvcSystemctl("stop", unit); err != nil || code != 0 {
		bad = append(bad, "进程没停掉（"+firstLine(out)+"）")
	}
	if out, code, err := appSvcSystemctl("disable", unit); err != nil || code != 0 {
		bad = append(bad, "开机自启没取消（"+firstLine(out)+"）")
	}
	if err := os.Remove(appSvcUnitPathFn(name)); err != nil && !os.IsNotExist(err) {
		bad = append(bad, "单元文件没删掉")
	}
	_, _, _ = appSvcSystemctl("daemon-reload")
	// 单元删了但失败状态会留在 systemd 里，`systemctl --failed` 上还挂着这个名字，
	// 看着像"没删干净"。reset-failed 才是把它从失败列表里摘掉的那一步。
	_, _, _ = appSvcSystemctl("reset-failed", unit)
	appSvcRemoveUser(name)
	if len(bad) > 0 {
		return fmt.Errorf("%s", strings.Join(bad, "、"))
	}
	return nil
}

// appSvcState 当前跑到哪一步了。page 上要的是"活着没有、吃了多少内存、重启过几次"。
type appSvcState struct {
	Enabled   bool   `json:"enabled"`
	Active    string `json:"active"`   // active / inactive / failed / activating
	Sub       string `json:"sub"`      // running / dead / failed
	PID       int    `json:"pid"`      // 0 表示没在跑
	MemMB     int64  `json:"mem_mb"`   // 当前占用，0 表示没在跑或读不到
	Restarts  int    `json:"restarts"` // 自动拉起过几次。>0 说明它崩过，这事得让人看见
	UnitFound bool   `json:"unit_found"`
	// MemLimitMB 这个进程的内存上限，0 表示没设。
	// 读的是单元里的 MemoryMax 而不是重新算一遍账：单元才是系统真执行的那份，
	// 账上的数可能因为后来加/删了别的应用而变过，拿账当答案会答错。
	MemLimitMB int64 `json:"mem_limit_mb"`
}

// appSvcReadState 问 systemd 要状态。
// 一次 `systemctl show` 把要的都取回来，不分别调 is-active / show / status——
// 页面上一次列十几个应用，每个调三次会很慢。
func appSvcReadState(name string) appSvcState {
	st := appSvcState{}
	if !appSvcSystemdReady() {
		return st
	}
	unit := appSvcUnitName(name)
	out, code, err := appSvcSystemctl("show", unit,
		"-p", "LoadState", "-p", "ActiveState", "-p", "SubState",
		"-p", "MainPID", "-p", "NRestarts", "-p", "UnitFileState")
	if err != nil || code != 0 {
		return st
	}
	for _, ln := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(ln), "=")
		if !ok {
			continue
		}
		switch k {
		case "LoadState":
			st.UnitFound = v == "loaded"
		case "ActiveState":
			st.Active = v
		case "SubState":
			st.Sub = v
		case "MainPID":
			st.PID, _ = strconv.Atoi(v)
		case "NRestarts":
			st.Restarts, _ = strconv.Atoi(v)
		case "UnitFileState":
			st.Enabled = v == "enabled"
		}
	}
	if st.PID > 0 {
		st.MemMB = appSvcRSSMB(st.PID)
	}
	st.MemLimitMB = appSvcUnitMemLimit(name)
	return st
}

// appSvcUnitMemLimit 读单元里写着的 MemoryMax，折算成 MB；没写或不认识就返回 0。
// 为什么必须读文件：机器不到 2G 时账上压根不给应用留预算，单元里也就没有
// MemoryMax。这种情况下界面上要如实说"没设上限"，不能让人以为有人管着。
func appSvcUnitMemLimit(name string) int64 {
	// #nosec G304 -- 路径由单元名拼出，单元名在 appSvcUnitName 里限过字符集
	b, err := os.ReadFile(appSvcUnitPathFn(name))
	if err != nil {
		return 0
	}
	// 解析只看一种写法，跟交付清单共用 parseMemoryMax，别各写一套
	return parseMemoryMax(unitValue(string(b), "MemoryMax"))
}

// appSvcRSSMB 读进程实际吃了多少内存（MB）。
// 读 /proc/<pid>/status 的 VmRSS：这是"真占了多少物理内存"，不是 cgroup 的限额，
// 用户想知道的正是前者。读不到就返回 0，页面上显示"—"，不猜。
func appSvcRSSMB(pid int) int64 {
	// #nosec G304 -- pid 来自 systemctl 报的 MainPID，是数字
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, ln := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(ln, "VmRSS:") {
			continue
		}
		f := strings.Fields(ln)
		if len(f) < 2 {
			return 0
		}
		kb, _ := strconv.ParseInt(f[1], 10, 64)
		return kb / 1024
	}
	return 0
}

// appSvcLogs 最近几行日志。带上 -n 条数上限，不许一次拉几千行把页面卡死。
// 不加 --no-pager：journalctl 非 TTY 时本来就不分页，加了反而在老版本上不认这个参数。
func appSvcLogs(name string, lines int) string {
	if !appSvcSystemdReady() {
		return ""
	}
	if lines <= 0 || lines > 500 {
		lines = 200
	}
	out, _, _ := appSvcRun("journalctl", "-u", appSvcUnitName(name),
		"-n", strconv.Itoa(lines), "--no-hostname", "-o", "cat")
	return out
}

// ─────────────────────────── HTTP ───────────────────────────

// appSvcOf 按 id 找应用，找不到就回 404，顺手把"要不要管进程"一起判了。
func appSvcOf(w http.ResponseWriter, r *http.Request) (App, bool) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	for _, a := range db.Apps {
		if a.ID == id {
			return a, true
		}
	}
	failJSON(w, "没有这个应用", 1)
	return App{}, false
}

// apiAppServiceState 一条应用的进程状态。前端列表里每一行都要问一次，
// 所以这里只读 systemd，不去探端口（探端口走 /api/apps 那边已有的逻辑）。
func apiAppServiceState(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	out := map[string]any{
		"managed": a.Run == appSvcRunService,
		"command": a.Command,
		"workdir": a.WorkDir,
	}
	// 容器型：状态全从 docker inspect 来，不看台账。
	if a.Kind == appCtrKind {
		st := appCtrInspect(a.Name)
		out["managed"] = st.Exists
		out["kind"] = appCtrKind
		out["container"] = map[string]any{
			"exists":  st.Exists,
			"running": st.Running,
			"status":  st.Status,
			"restart": st.Restart,
			"mem_mb":  st.MemMB,
			"image":   st.Image,
			"ports":   st.Ports,
			"binds":   st.Binds,
		}
		if st.Exists && st.MemMB == 0 {
			out["mem_limit_note"] = "这个容器没设内存上限，能吃多少吃多少。点「改」，在「内存上限」里填一个更稳。"
		}
		okJSON(w, out, "")
		return
	}
	if a.Run == appSvcRunService {
		st := appSvcReadState(a.Name)
		out["state"] = st
		// 没设上限就把原因一起给出去，界面照着说人话，不需要自己猜
		if st.MemLimitMB == 0 && st.UnitFound {
			out["mem_limit_note"] = "这台机器太小（不到 2G），面板没给常驻进程留内存预算，所以没设上限——" +
				"它能吃到别的程序的内存。要限的话换台大点的机器，或者自己进单元里写一行 MemoryMax"
		}
	}
	okJSON(w, out, "")
}

// apiAppServiceAction 起 / 停 / 重启。三个动作走同一个入口，
// 是因为它们的校验和返回都一样，分成三个 handler 只会多三份重复代码。
func apiAppServiceAction(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	// 容器型：起停重启走 docker，不碰 systemd。
	if a.Kind == appCtrKind {
		act := strings.TrimSpace(r.PathValue("action"))
		switch act {
		case "start", "stop", "restart":
		default:
			failJSON(w, "不认这个动作："+act, 1)
			return
		}
		if err := appCtrAction(a.Name, act); err != nil {
			failJSON(w, "操作没成功："+err.Error(), 1)
			return
		}
		db.logOp(sessionOf(r).Username, "应用容器", act+" "+a.Name)
		word := map[string]string{"start": "起来了", "stop": "停了", "restart": "重启了"}[act]
		okJSON(w, map[string]any{"action": act}, "「"+a.Name+"」容器"+word)
		return
	}
	if a.Run != appSvcRunService {
		failJSON(w, "这条应用是「自己跑」的，面板不管它的进程。要让我管，先改成「面板托管」", 1)
		return
	}
	act := strings.TrimSpace(r.PathValue("action"))
	switch act {
	case "start", "stop", "restart":
	default:
		failJSON(w, "不认这个动作："+act, 1)
		return
	}
	if !appSvcSystemdReady() {
		failJSON(w, "这台机器没有在跑 systemd，管不了进程", 1)
		return
	}
	out, code, err := appSvcSystemctl(act, appSvcUnitName(a.Name))
	if err != nil || code != 0 {
		failJSON(w, "操作没成功："+firstLine(out), 1)
		return
	}
	db.logOp(sessionOf(r).Username, "应用进程", act+" "+a.Name)
	word := map[string]string{"start": "起来了", "stop": "停了", "restart": "重启了"}[act]
	okJSON(w, map[string]any{"action": act}, "「"+a.Name+"」"+word)
}

// apiAppServiceLogs 看日志。默认 200 行，前端可以传 lines 但要夹在 1~500 之间。
func apiAppServiceLogs(w http.ResponseWriter, r *http.Request) {
	a, ok := appSvcOf(w, r)
	if !ok {
		return
	}
	// 容器型：日志在 docker 那边（容器 stdout/stderr），面板只负责转出来。
	if a.Kind == appCtrKind {
		n, _ := strconv.Atoi(r.URL.Query().Get("lines"))
		text := appCtrLogsText(a.Name, n)
		if strings.TrimSpace(text) == "" {
			text = "（容器里还没有输出。程序刚起来、或者它自己不打印东西，都可能这样）"
		}
		okJSON(w, map[string]any{"log": text, "journal": ""}, "")
		return
	}
	if a.Run != appSvcRunService {
		failJSON(w, "这条应用是「自己跑」的，面板手上没有它的日志", 1)
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("lines"))
	text := appSvcLogs(a.Name, n)
	if strings.TrimSpace(text) == "" {
		text = "（还没有日志。程序刚起来、或者它自己什么都没输出，都可能这样）"
	}
	// 顺带把「系统日志总共有多大、上限多少」带回去：用户看日志时最关心
	// 两件事——出了什么问题、这些日志会不会把盘吃满。后一件这里给答案。
	okJSON(w, map[string]any{"log": text, "journal": journalUsageText()}, "")
}
