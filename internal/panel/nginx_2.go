package panel

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ===== 原 nginx_publish.go 的文件头注释 =====
// 系统 nginx 接入：把面板生成的站点配置发布到系统 nginx，校验通过后再平滑重载。
// 安全口径：目标路径固定、文件名来自受校验的站点名，不接受任意路径；校验失败立即回滚，
// 绝不让一份坏配置留在系统里导致整个 nginx 起不来。

// ===== 原 nginx_publish.go =====
const (
	// 系统 nginx 默认会 include /etc/nginx/conf.d/*.conf（Ubuntu/Debian 均如此）。
	systemNginxPrefix = "sanyi-"
	nginxOpTimeout    = 20 * time.Second
)

// systemNginxConfDir 是系统 nginx 的站点配置目录。
// 本来是 const，2026-12-20 改成 var：单测要把它指到临时目录去验
// "停用野站配置"那条路（真去改 /etc 既没权限也不该改）。生产启动后没人动它。
var systemNginxConfDir = "/etc/nginx/conf.d"

// systemNginxMainConf 是系统 nginx 的主配置文件，判"80 默认位归谁"要读它。
// 同样是 var：单测指到临时文件，真去读机器上那份既不该也没法控。
var systemNginxMainConf = "/etc/nginx/nginx.conf"

// systemNginxConf 站点在系统 nginx 里的配置文件绝对路径。
func systemNginxConf(name string) string {
	return filepath.Join(systemNginxConfDir, systemNginxPrefix+name+".conf")
}

// publishNginx 把已写到 DataDir/nginx 的站点配置发布到系统 nginx 并平滑重载。
// localConf 是面板目录里的配置文件，content 是配置正文（用于失败时给中文提示）。
func publishNginx(name, localConf string) error {
	target := systemNginxConf(name)
	// 备份文件名不能以 .conf 结尾：conf.d/*.conf 会被 include 进去，多一份就多一个坑。
	prev := target + ".sanyi-prev"

	// 0. 先把系统里现有的这份留个底。改站的时候这里就是老配置：
	//    新配置发不过去必须把老的放回原位，不能一删了之——内存里的 nginx 还跑着老配置，
	//    看着一切正常，但下一次任何重载一到，这个站就从系统配置里消失了，
	//    面板上还显示"运行中"，用户怎么刷都是 404。
	hadPrev := false
	if _, code, err := runRoot("cp", []string{"-p", target, prev}, nginxOpTimeout); err == nil && code == 0 {
		hadPrev = true
	} else {
		_, _, _ = runRoot("rm", []string{"-f", prev}, nginxOpTimeout) // 清掉可能残留的半份
	}
	undo := func() {
		if hadPrev {
			_, _, _ = runRoot("mv", []string{"-f", prev, target}, nginxOpTimeout)
			return
		}
		_, _, _ = runRoot("rm", []string{"-f", target}, nginxOpTimeout)
	}

	// 1. 复制到系统目录（root 写）。
	if _, code, err := runRoot("cp", []string{localConf, target}, nginxOpTimeout); err != nil || code != 0 {
		_, _, _ = runRoot("rm", []string{"-f", prev}, nginxOpTimeout)
		return fmt.Errorf("配置没写进系统 nginx，确认有 root 权限")
	}

	// 2. 校验配置；失败就把原先那份放回去，保留 nginx 原状。
	//    有一种失败能自己救：面板自己的兜底页正占着 80 默认位，而这份配置也要占
	//    （无域名站靠 IP 直接访问）。兜底是面板生成的文件，让它让位就过了。
	//    不能让用户去 conf.d 里给文件改名——他改完，面板下一次还会照样写回来，
	//    于是每建一个 80 站、每恢复一个站都得再改一遍。
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		if name != defaultConfName && isDuplicateDefaultServer(out) && panelDefaultHolds80() {
			if _, yerr := writeDefaultConf(false); yerr == nil {
				out, code, err = runRoot("nginx", []string{"-t"}, nginxOpTimeout)
			}
		}
		if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
			log.Printf("nginx -t 没通过（原始输出）：%s", firstLine(out))
			undo()
			return fmt.Errorf("nginx 配置校验没通过，已撤回改动：%s", explainNginxErr(out))
		}
	}

	// 3. 平滑重载，并且验真：reload 的退出码只说明"信号送到了"，
	//    端口被占、证书文件缺失这些真正的失败，只有 error.log 里才有。
	//    这一步不做，就会出现"面板说建好了、网站根本打不开"。
	// #nosec G304 -- localConf 由 safeToken 校验过的站点名拼出，越不出配置目录
	confBody, _ := os.ReadFile(localConf)
	if err := reloadNginxChecked(string(confBody)); err != nil {
		// 撤回刚发布的那份，老的放回去。留着坏配置，后面每一次配置变更都会跟着失败。
		undo()
		return err
	}
	if hadPrev {
		_, _, _ = runRoot("rm", []string{"-f", prev}, nginxOpTimeout)
	}
	return nil
}

// restoreConfFile 把面板目录里的站点配置退回改动前的内容，原来没有这份就删掉。
// 发布失败时必须退：留一份没生效的配置在那儿，下次启动会照着它补发到系统，
// 错配置就这样被搬回去，严重时（比如端口改成了面板自己的）会把面板锁死。
func restoreConfFile(path string, prev []byte, prevErr error) {
	if prevErr == nil {
		_ = os.WriteFile(path, prev, 0o644) // #nosec G703 -- path 由站点名拼出，站点名进门前已过 safeToken，不含 / 和 ..
		return
	}
	_ = os.Remove(path)
}

// unpublishNginx 从系统 nginx 移除站点配置并重载（删站/停用用）。
func unpublishNginx(name string) error {
	target := systemNginxConf(name)
	// 文件不在就当成功，避免重复删除报错。
	if _, code, err := runRoot("rm", []string{"-f", target}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("系统里的站点配置没删掉")
	}
	if _, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("移除后 nginx 校验没通过，先别继续")
	}
	return reloadNginx()
}

// reloadNginx 平滑重载并验真。不知道配置正文时只核对错误日志，不核对端口。
func reloadNginx() error {
	return reloadNginxChecked("")
}

// reloadNginxChecked 重载 + 验真。conf 是刚发布的配置正文，传空表示不核对端口。
func reloadNginxChecked(conf string) error {
	mark := nginxLogMarkFn()
	if err := reloadNginxRaw(); err != nil {
		return err
	}
	// 单测环境（runRootHook 已被替身占用）没有真 nginx，也没有真日志：
	// 硬等时间、硬读 /var/log 只会让测试变慢和误报。
	if runRootHook != nil {
		return nil
	}
	return verifyNginxReload(mark, conf)
}

// reloadNginxRaw 只负责把信号送到：systemd 优先，容器里回退到 nginx -s reload。
// 它返回 nil 只说明"信号送出去了"，不代表配置生效——验真在 reloadNginxChecked 里。
func reloadNginxRaw() error {
	if _, code, err := runRoot("systemctl", []string{"reload", "nginx"}, nginxOpTimeout); err == nil && code == 0 {
		return nil
	}
	if _, code, err := runRoot("nginx", []string{"-s", "reload"}, nginxOpTimeout); err == nil && code == 0 {
		return nil
	}
	// 重载失败不代表配置坏了（可能 nginx 没在运行），给用户可执行的提示而不是假装成功。
	return fmt.Errorf("配置已就位，但 nginx 没在运行，启动它：先执行 nginx 或 systemctl start nginx")
}

// isDuplicateDefaultServer nginx -t 的报错是不是"两份配置抢同一个默认位"。
func isDuplicateDefaultServer(out string) bool {
	return strings.Contains(strings.ToLower(out), "duplicate default server")
}

// panelDefaultHolds80 面板自己那份兜底配置现在正占着 80 的默认位。
// 这种情况面板能自己让位，不该让用户去改文件名。
func panelDefaultHolds80() bool {
	b, err := os.ReadFile(systemNginxConf(defaultConfName)) // #nosec G304 -- 固定目录下的固定文件名
	if err != nil {
		return false
	}
	return confHasDefaultServer(string(b))
}

// explainNginxErr 把 nginx 那句英文翻成"出了什么事、怎么办"。
// 直接甩 "a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-mywp.conf"
// 给用户，等于什么都没说——他既不知道这是什么，也不知道该删哪个文件。
func explainNginxErr(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "duplicate default server"):
		return "有两份配置都抢着占 80 的默认位（谁拿 IP 直接访问，就打开谁）。面板自己的兜底页会自动让位，再点一次多半就过了；要是还不过，就是机器上还有别处留下的旧配置占着——把 /etc/nginx/conf.d 里 sanyi- 开头的那份不认识的配置改名加个 .off 后缀停掉再试"
	case strings.Contains(low, "cannot load certificate") || strings.Contains(low, "bio_new_file"):
		return "有个站点配置引用的证书文件已经不在了（重装面板后最常见）。把那个旧配置停掉，或者重新申请一次证书"
	case strings.Contains(low, "unknown directive"):
		return "这台机器的 nginx 版本太老，认不出配置里的某个写法。先把 nginx 升级到 1.18 以上再试"
	case strings.Contains(low, "no such file or directory"):
		return "配置里指向的目录或文件不存在，检查一下网站根目录还在不在"
	case strings.Contains(low, "address already in use"):
		return "端口被别的程序占着，换个端口或者先停掉占用的程序"
	case strings.Contains(low, "host not found in"):
		// 最常见的是 listen 后面写了不是端口号的东西，比如 listen abc;
		if f := confFileInErr(out); f != "" {
			return "服务器上有一份 nginx 配置写错了（listen 后面必须写端口号，不能写别的字），出问题的文件是 " + f + "。这份文件不属于这个网站，先把它改好或改名停掉再试"
		}
		return "服务器上有一份 nginx 配置写错了（listen 后面必须写端口号，不能写别的字），先把它改好再试"
	case strings.Contains(low, "invalid port") || strings.Contains(low, "invalid number of arguments in"):
		return "端口填得不对，只能是 1 到 65535 之间的数字，改一下再试"
	}
	// 实在认不出来的，也别把整段英文甩出去：告诉用户是哪份文件坏了、这一步已经撤回，
	// 原始报错同时写进面板日志，真有需要再去看。
	if f := confFileInErr(out); f != "" {
		return "nginx 不接受这份配置，问题出在 " + f + "。这一步已经撤回，网站还是原来的样子"
	}
	return "nginx 不接受这份配置，这一步已经撤回，网站还是原来的样子"
}

// 报错里带的配置文件名（可能还有行号），用来告诉用户"是哪个文件坏了"。
var confFileInErrRe = regexp.MustCompile(`(/[^\s:]*\.conf)(?::(\d+))?`)

func confFileInErr(out string) string {
	m := confFileInErrRe.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	if m[2] != "" {
		return m[1] + " 第 " + m[2] + " 行"
	}
	return m[1]
}

// judgeNginxConf 判断 nginx -t 的结果到底是"配置真坏了"还是"这个环境测不了"。
// 非 root、容器里跑 nginx -t，常常因为写不了日志、绑不了 80 端口而退出非零，
// 但配置本身是好的。这种情况当成通过，不能拿它吓用户。
func judgeNginxConf(out string, runOK bool) (bool, string) {
	low := strings.ToLower(out)
	if runOK || strings.Contains(low, "test is successful") {
		return true, "配置校验通过"
	}
	if strings.Contains(low, "syntax is ok") &&
		(strings.Contains(low, "permission denied") || strings.Contains(low, "could not open error log")) {
		return true, "配置能读懂（当前身份测不了实际绑定，不影响使用）"
	}
	return false, explainNginxErr(out)
}

// firstLine 取一段输出的第一行，避免把整段英文日志甩给用户。
func firstLine(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			return s[:i]
		}
	}
	if len(s) > 160 {
		return s[:160]
	}
	return s
}

// refreshSiteConfsForDomain 证书换了、续了、删了之后，把这个域名的站点配置
// 重发一遍：证书是在配置里被引用的，光改台账，nginx 那边一点变化都没有。
func refreshSiteConfsForDomain(domain string) error {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return nil
	}
	var firstErr error
	for _, s := range db.Sites {
		// 用归一过的 d 比，别拿原始入参比：上游传进来的可能是
		// "WWW.Example.com "，多一个空格、大小写不同就整站匹配不上。
		if strings.ToLower(strings.TrimSpace(s.Domain)) != d {
			continue
		}
		if s.Name == "" || !safeToken(s.Name) {
			continue
		}
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, err := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("站点 %s 的配置写不进去：%v", s.Name, err)
			}
			continue
		}
		if s.Status == 1 {
			if err := publishNginx(s.Name, local); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// syncSiteConfsWithCerts 启动时对一遍账：配置里引用了证书、证书文件却没了
// （比如手工删了 ssl 目录），nginx -t 会直接失败，整机所有站一起起不来。
// 反过来，证书加了但配置没跟上，就是 https 打不开。两边都按现状重发。
func syncSiteConfsWithCerts() (fixed int) {
	if DemoMode {
		return 0
	}
	for _, s := range db.Sites {
		if s.Name == "" || !safeToken(s.Name) || strings.TrimSpace(s.Domain) == "" {
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		// #nosec G304 -- local 由 safeToken 校验过的站点名拼出（本文件 138 行就在做这件事），越不出配置目录
		raw, err := os.ReadFile(local)
		if err != nil {
			continue
		}
		hasTLS := strings.Contains(string(raw), "ssl_certificate")
		cp, _ := siteCertFor(s.Domain)
		if hasTLS == (cp != "") {
			continue
		}
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, rerr := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
		if rerr != nil {
			continue
		}
		if werr := os.WriteFile(local, []byte(conf), 0o644); werr != nil {
			continue
		}
		if s.Status == 1 {
			if perr := publishNginx(s.Name, local); perr == nil {
				fixed++
			}
			continue
		}
		fixed++
	}
	return fixed
}

// ===== 原 nginx_default.go =====
const defaultConfName = "default"

// unboundSite80Name 台账里第一个「无域名、用 80 端口、启用中」的站名。
// 它负责接管 80 的默认请求，让拿 IP 访问的小白能看到自己的站。
func unboundSite80Name() string {
	if db == nil {
		return ""
	}
	for _, s := range db.Sites {
		if s.Status != 1 || strings.TrimSpace(s.Domain) != "" {
			continue
		}
		p := s.Port
		if p == 0 {
			p = 80
		}
		if p == 80 {
			return s.Name
		}
	}
	return ""
}

// renderDefaultConf withDefault 为 true 时占 80 默认位；为 false 时让位给无域名站。
func renderDefaultConf(withDefault bool) string {
	listen := "    listen 80 default_server;\n"
	if !withDefault {
		listen = "    listen 80;\n"
	}
	return "# " + brandName() + " · 未绑定域名的兜底（自动生成，别手改）\n" +
		"server {\n" +
		listen +
		"    server_name sanyi-unbound.invalid;\n" +
		"    charset utf-8;\n" +
		"    location /.well-known/acme-challenge/ {\n" +
		"        root " + filepath.Join(DataDir, "acme-webroot") + ";\n" +
		"    }\n" +
		"    location / {\n" +
		`        return 404 "` + brandName() + `：这台机器上的网站要用自己的域名访问。` +
		`如果你是这个站的主人，先看看域名解析有没有指到这台机器。` +
		`没有域名？去面板「网站」里把那个站的端口设成 80，就能直接用 IP 打开。\n";` + "\n" +
		"    }\n" +
		"}\n"
}

// otherDefaultServerExists 别人已经声明过 default_server 就不插手，
// 两份 default_server 会让 nginx -t 直接失败，整台机器的站一起挂。
func otherDefaultServerExists() bool {
	return defaultSlotHolder() != ""
}

// defaultSlotHolder 80 的默认位现在归哪份配置管，返回文件路径；空表示没人占。
//
// 面板自己的兜底页（sanyi-default.conf）不算：它随站点需要主动让位，
// 不该因为这个就说"位子被占了"。其余一律算，包括：
// 系统 nginx.conf 里那段默认页、另装的一个面板写的配置、手工加的文件。
func defaultSlotHolder() string {
	if b, err := os.ReadFile(systemNginxMainConf); err == nil && // #nosec G304 -- 固定路径的系统主配置
		strings.Contains(string(b), "default_server") {
		return systemNginxMainConf
	}
	files, _ := filepath.Glob(filepath.Join(systemNginxConfDir, "*.conf"))
	for _, f := range files {
		if filepath.Base(f) == systemNginxPrefix+defaultConfName+".conf" {
			continue
		}
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "default_server") { // #nosec G304 -- f 来自 /etc/nginx/conf.d 下 Glob 出来的既有文件
			return f
		}
	}
	return ""
}

// foreignDefaultSlotHolder 跟 defaultSlotHolder 一样，但连"面板自己发布的站点配置"也跳过。
//
// 只给"要不要对用户说位子被占了"用：改站时这个站自己那份配置里本来就写着 default_server，
// 拿 defaultSlotHolder 去查会查到自己头上，凭空报一句"被 /etc/nginx/conf.d/站名.conf 占了"。
// 判"兜底该不该让位"不能用它——那种场合保守一点，宁可让位，否则两份 default_server 一撞，
// nginx -t 不过，整台机器的站一起发不出去。
func foreignDefaultSlotHolder() string {
	if b, err := os.ReadFile(systemNginxMainConf); err == nil && // #nosec G304 -- 固定路径的系统主配置
		strings.Contains(string(b), "default_server") {
		return systemNginxMainConf
	}
	files, _ := filepath.Glob(filepath.Join(systemNginxConfDir, "*.conf"))
	for _, f := range files {
		base := filepath.Base(f)
		if base == systemNginxPrefix+defaultConfName+".conf" {
			continue
		}
		if _, err := os.Stat(filepath.Join(nginxConfDir(), base)); err == nil {
			continue // 面板自己发的站点配置，本地目录里有同名的一份
		}
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "default_server") { // #nosec G304 -- 固定目录下 Glob 出来的既有文件
			return f
		}
	}
	return ""
}

// confOwnerSite 从面板生成的站点配置里读出它属于哪个站（取文件头那行注释）。
// 读不出来、或者不是面板生成的就返回空。
func confOwnerSite(path string) string {
	b, err := os.ReadFile(path) // #nosec G304,G703 -- path 来自 /etc/nginx/conf.d 下 Glob 的结果
	if err != nil {
		return ""
	}
	const mark = "# 三亿控云生成 - 站点 "
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, mark) {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(line, mark))
		// 老格式后面可能还带「（www 挪到 …）」这种括注，只要名字部分
		if i := strings.IndexAny(name, "（("); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		return name
	}
	return ""
}

// defaultSlotConflict 没域名、端口 80 的站要占 80 的默认位，但位子已经被别的配置占了。
// 返回一句能直接给用户看的话（含占位文件），空表示没冲突。
//
// 为什么非要提前拦：两份 default_server 一撞，nginx -t 当场不过，整个发布撤回，
// 用户看到的只是"nginx 配置校验没通过"，既不知道是谁占着、也不知道下一步怎么办。
// 这台机器上就是这么被挡住的——别人的一份配置一直占着 80 的默认位。
func defaultSlotConflict(domain string, port int, name string) string {
	if DemoMode {
		return ""
	}
	if strings.TrimSpace(domain) != "" || port != 80 {
		return ""
	}
	// 台账里已经有别的无域名 80 站在用默认位：那个站该用独立端口，不是这里的事
	if !shouldBeDefault80(name) {
		return ""
	}
	holder := foreignDefaultSlotHolder()
	if holder == "" {
		return ""
	}
	// 占位那份如果是某个面板给站点生成的，把站点名说出来：用户看一眼就知道
	// 是哪个站在用这份配置，不至于手一抖把它删了、连带把那个站弄没。
	// 这时候不能再补「不是面板管的」——两句摆一起自相矛盾，读的人只会更糊涂。
	who := "（不是面板管的：另装的面板、系统自带的默认页、以前手工写的配置都算）。"
	if name := confOwnerSite(holder); name != "" {
		who = "——这份是面板给站点「" + name + "」生成的，那个站还在用着它，不归当前这个面板管。"
	}
	return "这台机器的 80 默认位已经被 " + holder + " 占了" + who +
		"你这个站没有域名、又要用 IP 直接打开，就得占同一个位置，两份撞在一起 nginx 会拒绝，整台机器的站一起发不出去。" +
		"三条路挑一条：①给这个站填个域名，用域名打开；②端口改成 8080 这类，用 IP 加端口打开（云服务器的安全组要放行那个端口）；" +
		"③确认那份配置不再用了，把它删掉或者注释掉，再回来建。"
}

// writeDefaultConf 把兜底配置写本地并发布，返回是否真有变化。
func writeDefaultConf(withDefault bool) (bool, error) {
	want := renderDefaultConf(withDefault)
	local := filepath.Join(nginxConfDir(), defaultConfName+".conf")
	if cur, err := os.ReadFile(local); err == nil && string(cur) == want { // #nosec G304 -- local 由常量 defaultConfName 拼出，不含任何外部输入
		// 面板目录里那份对了还不够：系统里真正生效的是 /etc/nginx 下那份。
		// 早先只 os.Stat 一下"文件在不在"就当成了"已经发过"，于是出现过
		// 本地是让位版、系统还是占位版，接着给无域名站补 default_server 时
		// 撞出"duplicate default server"，自愈当场失败。这里要比内容。
		if sys, err2 := os.ReadFile(systemNginxConf(defaultConfName)); err2 == nil && string(sys) == want { // #nosec G304 -- 固定目录下的固定文件名
			return false, nil
		}
	}
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(local, []byte(want), 0o644); err != nil {
		return false, err
	}
	if err := publishNginx(defaultConfName, local); err != nil {
		return false, fmt.Errorf("%v", err)
	}
	return true, nil
}

// ensureDefaultServer 兜底配置不在就装上；有没有域名站要占 80 时自动让位。
func ensureDefaultServer() (bool, error) {
	if DemoMode {
		return false, nil
	}
	// 早先的写法会生成 sanyi-sanyi-default.conf。先清掉：留着它，
	// 既会让"别人已经有 default_server"的检查误判，又会和新文件撞成
	// 两个 default_server，nginx -t 直接失败，全机的站一起挂。
	_ = os.Remove(systemNginxConf("sanyi-default"))
	// 有无域名站要接 80 的默认位：兜底必须让位，不能抢。
	if name := unboundSite80Name(); name != "" {
		// 让位之前先确认那个站自己真占着默认位。从旧面板接管来的、老版本面板
		// 生成的配置里常常没有 default_server（server_name 还写着站点名），
		// 这时兜底一让位，nginx 就把 80 的默认请求交给排在最前面的 server 块
		// ——通常正是兜底页本身。结果用户拿 IP 打开自己的站，看到的是
		// "这台机器上的网站要用自己的域名访问"，整站像坏了。踩过。
		if err := ensureSiteHolds80Default(name); err != nil {
			// 补不上就自己继续占着默认位：IP 打开是兜底页，但不会串到别人的站
			return writeDefaultConf(true)
		}
		return writeDefaultConf(false)
	}
	if otherDefaultServerExists() {
		return false, nil
	}
	return writeDefaultConf(true)
}

// confHasDefaultServer 这份配置里有没有占 80 的默认位。
func confHasDefaultServer(text string) bool {
	return strings.Contains(text, "default_server")
}

// ensureSiteHolds80Default 无域名 80 站必须自己占着 80 的默认位，
// 没占就按台账重发一次它的配置。
func ensureSiteHolds80Default(name string) error {
	if b, err := os.ReadFile(systemNginxConf(name)); err == nil && confHasDefaultServer(string(b)) { // #nosec G304 -- name 来自台账里的站点名，拼的是固定目录下的固定文件名
		return nil
	}
	if db == nil {
		return fmt.Errorf("台账还没读进来")
	}
	var site Site
	found := false
	for i := range db.Sites {
		if db.Sites[i].Name == name && db.Sites[i].Status == 1 {
			site = db.Sites[i]
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("台账里找不到启用中的站点 %s", name)
	}
	// 先让兜底退出默认位：两份 default_server 同时在，nginx -t 当场失败，
	// 重发永远发不成功。
	if _, err := writeDefaultConf(false); err != nil {
		return err
	}
	return republishSiteConf(site)
}

// yieldDefaultServer 建站前先把兜底改成让位版：新站还没进台账，
// ensureDefaultServer 判断不出来，必须显式调用，避免两个 default_server 撞车。
func yieldDefaultServer() error {
	if DemoMode {
		return nil
	}
	_, err := writeDefaultConf(false)
	return err
}

// removeDefaultServer 关掉兜底（目前只在测试/切换时用得到）。
func removeDefaultServer() {
	_ = os.Remove(filepath.Join(nginxConfDir(), defaultConfName+".conf"))
	_ = unpublishNginx(defaultConfName)
}

// ===== 原 nginx_orphan.go =====
// ---------- 上一版留下的站点配置（孤儿） ----------
//
// 场景：面板重装、或者从别的机器把数据目录换了一遍。台账里已经没有某个站了，
// 但 /etc/nginx/conf.d/sanyi-xxx.conf 还在。它会带来两种毛病：
//   1) 引用的证书/目录已经不在了 → nginx -t 直接失败 → 新站一个都建不了；
//   2) 多个残留配置都 listen 80 default_server → 一建站就报 duplicate default server。
// 用户看到的现象是"面板重装完，什么都建不了"，而原因在他根本没动过的地方。
//
// 所以：启动后能查出来、能在页面上看到、点一下就能停用（改名，不删文件，随时能找回）。

type orphanConf struct {
	File string `json:"file"` // 文件名：sanyi-xxx.conf
	Site string `json:"site"` // 去掉前缀后缀的名字：站点名，或 app-<应用名>
	Kind string `json:"kind"` // site：站点配置；app：应用托管的反代配置
	Path string `json:"path"`
	// Name 台账里该对上的名字（站点名 / 应用名）。不给前端看，只给"改名前再核一次"用。
	Name string `json:"-"`
}

// findOrphanConfs 系统 nginx 目录里、台账对不上的面板配置。
func findOrphanConfs() []orphanConf {
	entries, err := os.ReadDir(systemNginxConfDir)
	if err != nil {
		return nil
	}
	var out []orphanConf
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, systemNginxPrefix) || !strings.HasSuffix(n, ".conf") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(n, systemNginxPrefix), ".conf")
		// 面板自己管、但**不对应任何站**的系统配置文件，一律跳过：
		//   default：兜底站（没绑域名的请求一律 404 提示），必须存在；
		//   perf：全机出站压缩那一段（见 perf.go）。它不是站点，扫进来就会
		//         被页面上一条"有旧配置挡着，会让新站建不起来"报出来，
		//         用户按提示点一下"清理"，压缩配置就被改名停用了——省流量的
		//         活干完又被自己人一键关掉，还查不出为什么。
		// 以后再加这类"面板自己的系统配置"（限流、WAF 之类），名单在这里加。
		if name == defaultConfName || name == perfConfName {
			continue
		}
		// 台账里本来就有这个名字的网站（比如站名就叫 app-shop）：先按网站认。
		// 顺序不能反——反了的话，站名以 app- 开头的站会被当成应用孤儿，
		// 用户一点清理，正在用的站点配置就被改名停用了。
		if siteExistsByName(name) {
			continue
		}
		kind, realName := "site", name
		// 应用托管的反代配置也发到这个目录，文件名是 sanyi-app-<应用名>.conf。
		// 台账里还有这个应用，这份配置就是它的命——当成"上一版留下的旧站配置"
		// 报出来、让用户点清理，应用会当场 502，而它自己的服务还在跑，看着更迷糊。
		if appName, ok := strings.CutPrefix(name, appConfPrefix); ok {
			kind, realName = "app", appName
			if appExistsByName(appName) {
				continue
			}
		}
		out = append(out, orphanConf{
			File: n, Site: name, Kind: kind, Name: realName,
			Path: filepath.Join(systemNginxConfDir, n),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

// apiSiteOrphans 看看有多少个孤儿配置（只读，页面打开时问一次）。
func apiSiteOrphans(w http.ResponseWriter, r *http.Request) {
	items := findOrphanConfs()
	// 顺带告诉前端 nginx 现在健不健康：孤儿配置往往就是 nginx 起不来的原因。
	// 机器上压根没装 nginx 就别报"配置坏了"，那是误报。
	confOK, confMsg := true, ""
	if _, err := exec.LookPath("nginx"); err == nil {
		out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
		confOK, confMsg = judgeNginxConf(out, err == nil && code == 0)
		if confOK {
			confMsg = ""
		}
	}
	okJSON(w, map[string]any{
		"items":     items,
		"count":     len(items),
		"nginx_ok":  confOK,
		"nginx_msg": confMsg,
	}, "")
}

// apiSiteOrphansDisable 把孤儿配置改名停用（不删，改成 .off-时间戳，随时能改回来），
// 然后校验 + 重载 nginx。
//
// 锁的用法（2026-12-20 改）：以前这条整段占着全局写锁——扫清单要读台账，
// 改名、nginx -t、reload 都是几毫秒到几十毫秒一段，孤儿一多（或者 nginx 慢）
// 就攒成好几秒，这期间全站写操作全在排队。
// 现在分三段：读锁里只扫清单 → 锁外改名校验重载 → 最后拿一下写锁记一条日志。
func apiSiteOrphansDisable(w http.ResponseWriter, r *http.Request) {
	// 第一段：扫孤儿清单。要找台账里的站点名对一遍，所以拿读锁；毫秒级。
	//
	// 只在"锁归 handler 自己管"的时候拿——要是哪天豁免被去掉、外层 storeGuard
	// 又替它拿了写锁，同一个 goroutine 再拿读锁就是自锁（2026-12-20 冻过面板的那条路）。
	var items []orphanConf
	if storeLockSelfManaged(r) {
		if !waitStoreLock(r, false) {
			storeBusy(w, r)
			return
		}
		items = findOrphanConfs()
		storeMu.RUnlock()
	} else {
		// 外层 storeGuard 的写锁已经在手里，直接读，别再拿一次
		items = findOrphanConfs()
	}

	if len(items) == 0 {
		okJSON(w, map[string]any{"moved": 0}, "没有需要清理的旧配置")
		return
	}
	// 第二段之前先过系统操作闸门。
	//
	// 这条要改 /etc/nginx/conf.d 里的文件、再重载系统 nginx，属于"动机器上原有的东西"，
	// 跟装软件、改防火墙一个口径：只看不动档位要挡住，改前确认档位要问一句。
	// 放在扫完清单之后：确认框里能把要停用的文件名一个个摆出来，用户才知道点的是什么；
	// 这时候手里没有任何锁，闸门内部那一下写锁（记"确认系统改动"）不会重入。
	if !sysGuardGate(w, r, "把这台机器的 nginx 里 "+strconv.Itoa(len(items))+
		" 个不归面板管的旧配置（"+orphanFileNames(items)+
		"，站点或应用托管的都算，改成 .off-时间戳、不删文件），然后校验并重载 nginx") {
		return
	}
	ts := time.Now().Format("20060102-150405")
	moved := make([]string, 0, len(items))
	movedItems := make([]orphanConf, 0, len(items))
	for _, it := range items {
		// 改名前再核一次：扫清单到改名之间是锁外的，别人可能刚好建了一模一样的站。
		// 以前整段占着写锁没有这个空档，现在锁放开了，就得自己把这道补上，
		// 否则会把别人刚建好的站配置改名停掉（站点当场 502）。
		if !orphanStillOrphan(r, it) {
			continue
		}
		to := it.Path + ".off-" + ts
		if _, code, err := runRoot("mv", []string{it.Path, to}, nginxOpTimeout); err != nil || code != 0 {
			failJSON(w, "有个文件改名没成功："+it.File+"。可能是权限问题，登录服务器手工处理一下", 1)
			return
		}
		moved = append(moved, it.File)
		movedItems = append(movedItems, it)
	}
	// 校验失败不能装作成功：把改动退回去，保持用户原样
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		// 只退这次真改过名的那些（中途被跳过的不在 movedItems 里）
		for _, it := range movedItems {
			_ = runRootQuiet("mv", []string{it.Path + ".off-" + ts, it.Path})
		}
		failJSON(w, "停用这些旧配置后 nginx 还是校验不过："+explainNginxErr(out)+"。已经改回原样了，没动你的东西", 1)
		return
	}
	if len(moved) == 0 {
		okJSON(w, map[string]any{"moved": 0}, "这些旧配置现在都对上台账里的站点了（刚才有人建了同名站或同名应用），一个都没动")
		return
	}
	reloadMsg := ""
	if err := reloadNginx(); err != nil {
		reloadMsg = err.Error()
	}
	msg := "已停用 " + strconv.Itoa(len(moved)) + " 个旧配置"
	if reloadMsg != "" {
		msg += "（" + reloadMsg + "）"
	}

	// 收尾：记一条操作日志。写锁只包这一下（内存追加 + 落盘），毫秒级。
	// 这条以前根本不记——用户点了"停用"，事后翻操作日志什么都看不到。
	who := ""
	if s := sessionOf(r); s != nil {
		who = s.Username
	}
	// 锁跟着"谁管的锁"走：自己管就现拿，外层拿着就直接写，两种都不会重入。
	if storeLockSelfManaged(r) {
		storeMu.Lock()
		defer storeMu.Unlock()
	}
	db.logOp(who, "停用野配置", strconv.Itoa(len(moved))+" 个："+strings.Join(moved, "、"))
	db.save()

	okJSON(w, map[string]any{"moved": len(moved), "files": moved}, msg)
}

// orphanFileNames 把要停用的文件名拼成一句话给确认框用。
// 孤儿多的时候不逐个念完，前 5 个够用户认出是哪批了。
func orphanFileNames(items []orphanConf) string {
	const maxShow = 5
	names := make([]string, 0, maxShow+1)
	for i, it := range items {
		if i == maxShow {
			names = append(names, "等 "+strconv.Itoa(len(items))+" 个")
			break
		}
		names = append(names, it.File)
	}
	return strings.Join(names, "、")
}

// orphanStillOrphan 改名前再核一次：这个名字在台账里还是"没有站"吗？
//
// 锁跟着"谁管的锁"走：handler 自己管就现拿一把读锁，外层 storeGuard 拿着写锁就直接读，
// 两种都不会重入。
func orphanStillOrphan(r *http.Request, it orphanConf) bool {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	// 这个名字回到台账里了（不管是站还是应用）就不能动：动一下，对方当场打不开
	if siteExistsByName(it.Site) {
		return false
	}
	if it.Kind == "app" {
		return !appExistsByName(it.Name)
	}
	return true
}

// runRootQuiet 只关心"做没做到"，也不要输出。
func runRootQuiet(bin string, args []string) error {
	_, code, err := runRoot(bin, args, nginxOpTimeout)
	if err != nil || code != 0 {
		return err
	}
	return nil
}

// ===== 原 nginx_verify.go 的文件头注释 =====
// nginx 重载验真。
//
// 为什么需要这个文件：`systemctl reload nginx` 和 `nginx -s reload` 干的事，
// 本质上都是给 master 进程发一个 HUP 信号。信号递送成功，命令就返回 0——
// 至于 nginx 拿到新配置之后能不能绑上端口、引用的证书文件还在不在，
// 它一个字都不会告诉你。真正的失败只出现在 error.log 的 [emerg] 那一行里。
//
// 结果就是用户最容易被骗的那一类：面板说"站点创建成功"，网站却压根打不开；
// 而且这份坏配置会一直卡在那儿，之后每一次配置变更都不生效，面板照样说成功。
//
// 所以重载完必须回读一次：日志里新增了 [emerg] 就算失败；配置里独占的端口
// 没在监听也算失败。两样都过，才敢跟用户说"生效了"。

// ===== 原 nginx_verify.go =====
const nginxErrorLogPath = "/var/log/nginx/error.log"

var (
	listenLineRe = regexp.MustCompile(`(?m)^\s*listen\s+([^;]+);`)
	portNumRe    = regexp.MustCompile(`[0-9]{1,5}`)
	// 端口要从「bind() to 0.0.0.0:8888 failed」这种片段里取。
	// 不能在整行里找「:数字」——日志行开头是时间 14:14:29，会先匹到 14。
	bindAddrRe = regexp.MustCompile(`bind\(\) to ([^\s]+) failed`)
	addrPortRe = regexp.MustCompile(`:([0-9]{1,5})$`)
)

// 下面几个变量是给单测留的替换口：测试机上没有真 nginx、也不该真等时间。
// 生产里它们永远是默认实现。
var (
	nginxLogMarkFn   = nginxLogMark
	nginxLogSinceFn  = nginxLogSince
	portListeningFn  = portListening
	nginxReloadSleep = time.Sleep
)

// nginxLogMark 记下重载前日志文件的大小，用来只看新增内容。
// 读不到（非 root、容器里路径不同）返回 -1，表示这一步测不了，别拿它冤枉 nginx。
func nginxLogMark() int64 {
	st, err := os.Stat(nginxErrorLogPath)
	if err != nil {
		return -1
	}
	return st.Size()
}

// nginxLogSince 读 mark 之后新增的日志。日志轮转过（现在比 mark 还小）就只读尾部。
func nginxLogSince(mark int64) string {
	if mark < 0 {
		return ""
	}
	// #nosec G304 -- 固定系统日志路径，不接受外部输入
	f, err := os.Open(nginxErrorLogPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= mark {
		return ""
	}
	const maxTail = 64 << 10
	off := mark
	if st.Size()-off > maxTail {
		off = st.Size() - maxTail
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil {
		return ""
	}
	return string(buf)
}

// listenPortsOf 从一份站点配置里取出它要监听的端口。
// 支持 listen 80; / listen 8085; / listen 0.0.0.0:8085; / listen [::]:8085 ssl;
func listenPortsOf(conf string) []int {
	if strings.TrimSpace(conf) == "" {
		return nil
	}
	var out []int
	seen := map[int]bool{}
	for _, m := range listenLineRe.FindAllStringSubmatch(conf, -1) {
		nums := portNumRe.FindAllString(m[1], -1)
		if len(nums) == 0 {
			continue
		}
		p, err := strconv.Atoi(nums[len(nums)-1])
		if err != nil || p < 1 || p > 65535 || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// explainNginxReloadFail 把 error.log 里那行 [emerg] 翻成"出了什么事、怎么办"。
// 直接把英文甩给用户等于什么都没说，他还得回来问。
func explainNginxReloadFail(tail string) string {
	// 一次重载可能吐好几行 [emerg]。先在所有行里找说得清的那条：
	// 第一行往往是泛泛的 "still could not bind()"，真正的原因在下一行。
	var lines []string
	for _, ln := range strings.Split(tail, "\n") {
		if strings.Contains(ln, "[emerg]") {
			lines = append(lines, ln)
		}
	}
	for _, ln := range lines {
		low := strings.ToLower(ln)
		switch {
		case strings.Contains(low, "address already in use") || strings.Contains(low, "could not bind"):
			if m := bindAddrRe.FindStringSubmatch(ln); len(m) == 2 {
				if pm := addrPortRe.FindStringSubmatch(m[1]); len(pm) == 2 {
					return fmt.Sprintf("端口 %s 已经被别的程序占着了，新配置没能生效（原来的网站还照常开着）。换一个端口，或者先把占着它的程序停掉再试", pm[1])
				}
				return fmt.Sprintf("%s 这个地址绑不上（端口被别的程序占着了），新配置没能生效。换一个端口再试", m[1])
			}
			return "配置里的端口已经被别的程序占着了，新配置没能生效（原来的网站还照常开着）。换一个端口再试"
		case strings.Contains(low, "cannot load certificate") || strings.Contains(low, "bio_new_file"):
			return "这个站的配置引用了证书文件，但那个文件已经不在了（重装面板后最常见）。重新申请一次证书，或者先把这个站的 HTTPS 关掉再试"
		case strings.Contains(low, "no such file or directory"):
			return "配置里指向的目录不存在，检查一下网站根目录还在不在"
		case strings.Contains(low, "unknown directive"):
			return "这台机器的 nginx 版本太老，认不出配置里的写法，先把 nginx 升到 1.18 以上再试"
		case strings.Contains(low, "duplicate default server"):
			return "有两份配置都抢着占 80 的默认位。面板自己的兜底页会自动让位，再试一次多半就过了；还不行就是机器上另有旧配置占着，把 conf.d 里 sanyi- 开头那份不认识的改名加 .off 停掉再试"
		}
	}
	// 一条都对不上常见毛病，就把第一行的原文翻出来，总比"不知道哪里错了"强。
	if len(lines) > 0 {
		ln := lines[0]
		if i := strings.Index(ln, "[emerg]"); i >= 0 {
			msg := strings.TrimSpace(ln[i+len("[emerg]"):])
			return "nginx 拒绝加载这份配置：" + firstLine(msg)
		}
	}
	return "nginx 没能加载新配置（错误日志里没有更具体的原因）"
}

// verifyNginxReload 重载之后验真。mark 是重载前的日志位置，conf 是刚发布的配置正文。
//
// 判断顺序：
//  1. error.log 新增内容里有 [emerg] → 失败（端口被占、证书缺失这类）
//  2. 配置里的独占端口（80/443 以外的）没有在监听 → 失败
//     80 和 443 是所有站共用的，多个站一起挂在上面，靠它判断等于没判断。
func verifyNginxReload(mark int64, conf string) error {
	// 平滑重载不是瞬间完成：master 读完配置、新 worker 起来、端口绑上，总得给点时间。
	// 400ms 是实测够用的值，慢机器上再复查一次就够。
	nginxReloadSleep(400 * time.Millisecond)

	if tail := nginxLogSinceFn(mark); strings.Contains(tail, "[emerg]") {
		return fmt.Errorf("%s", explainNginxReloadFail(tail))
	}

	for _, port := range listenPortsOf(conf) {
		if port == 80 || port == 443 {
			continue
		}
		if portListeningFn(port) {
			continue
		}
		// 再等一会儿复查一次，别把"还没起来"当成"起不来"。
		nginxReloadSleep(800 * time.Millisecond)
		if portListeningFn(port) {
			continue
		}
		return fmt.Errorf("配置写好了，但 %d 端口没有真正打开，这个站现在打不开。多半是配置里某个目录或证书文件不存在，去日志页看看最新那条红色报错", port)
	}
	return nil
}

// ===== 原 nginx_backups.go =====
// nginxOldConfItem 一条旧配置备份。
type nginxOldConfItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	When string `json:"when"`
}

// isOldNginxConf 判断是不是"已经被改名停用"的配置。
// 一定要和真正加载的 *.conf 区分开：能匹配上 include 的文件，一个都不能动。
func isOldNginxConf(name string) bool {
	switch {
	case strings.Contains(name, ".conf.off-"):
		return true
	case strings.HasSuffix(name, ".conf.disabled"):
		return true
	case strings.HasSuffix(name, ".conf.sanyi-prev"):
		return true
	}
	return false
}

// scanNginxOldConfs 列出 conf.d 里停用的旧配置。读不到目录就当没有，不报错。
func scanNginxOldConfs() []nginxOldConfItem {
	dir := systemNginxConfDirFn()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := []nginxOldConfItem{}
	for _, e := range entries {
		if e.IsDir() || !isOldNginxConf(e.Name()) {
			continue
		}
		it := nginxOldConfItem{Name: e.Name()}
		if fi, ierr := e.Info(); ierr == nil {
			it.Size = fi.Size()
			it.When = fi.ModTime().Format("2006-01-02 15:04")
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// cleanNginxOldConfs 把停用的旧配置整批挪进 conf.d/.sanyi-old-confs/<时间>/。
// 挪而不是删：万一哪天要找回某个站的老配置，还能在这台机器上翻到。
func cleanNginxOldConfs() (moved int, kept string, err error) {
	items := scanNginxOldConfs()
	if len(items) == 0 {
		return 0, "", nil
	}
	kept = ".sanyi-old-confs/" + time.Now().Format("20060102-150405")
	dstDir := filepath.Join(systemNginxConfDirFn(), kept)
	if _, code, cerr := runRoot("mkdir", []string{"-p", dstDir}, nginxOpTimeout); cerr != nil || code != 0 {
		return 0, "", fmt.Errorf("备份目录建不出来，检查一下面板有没有 root 权限")
	}
	for _, it := range items {
		src := filepath.Join(systemNginxConfDirFn(), it.Name)
		dst := filepath.Join(dstDir, it.Name)
		if _, code, merr := runRoot("mv", []string{"-f", src, dst}, nginxOpTimeout); merr != nil || code != 0 {
			continue
		}
		moved++
	}
	if moved == 0 {
		return 0, "", fmt.Errorf("一个都没挪动，看看面板有没有 root 权限")
	}
	return moved, kept, nil
}

// apiNginxOldConfsList 看看 conf.d 里攒了多少停用的旧配置。
func apiNginxOldConfsList(w http.ResponseWriter, r *http.Request) {
	items := scanNginxOldConfs()
	var total int64
	for _, it := range items {
		total += it.Size
	}
	okJSON(w, map[string]any{"items": items, "count": len(items), "total_size": total}, "ok")
}

// apiNginxOldConfsClean 整批挪进 conf.d/.sanyi-old-confs/<时间>/。
func apiNginxOldConfsClean(w http.ResponseWriter, r *http.Request) {
	moved, kept, err := cleanNginxOldConfs()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	if moved == 0 {
		okJSON(w, nil, "现在没有要收拾的旧配置")
		return
	}
	db.logOp(sessionOf(r).Username, "整理nginx旧配置", kept)
	okJSON(w, nil, fmt.Sprintf("收好了 %d 个旧配置，挪到了 conf.d/%s 里。站点配置一个都没动，想找回来在那目录里。", moved, kept))
}
