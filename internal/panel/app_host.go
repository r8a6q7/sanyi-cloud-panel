package panel

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// appConfPrefix 文件名与 systemd/系统 nginx 里的前缀。加个前缀是为了让
	// 应用和站点的配置在目录里一眼能分开，也不会因为同名互相覆盖。
	appConfPrefix = "app-"
	// appProbeTimeout 探后端端口给多久。短一点：页面上一次列一堆应用，
	// 每个都等三秒会让人以为页面坏了。
	appProbeTimeout = 700 * time.Millisecond
)

// appNameRe 应用名：小写字母开头，只含小写字母、数字、短横线，2~32 位。
// 它要进文件名、进 URL、进日志名，字符集必须窄。
var appNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// appPathRe 路径前缀：只认这些字符，必须 / 开头，不许出现 ..
var appPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)

// appExistsByName 台账里有没有这个应用。调用方自己持锁（读锁即可）：
// 野站配置扫描那条路要么 handler 现拿读锁、要么外层写锁已经在手里。
func appExistsByName(name string) bool {
	for i := range db.Apps {
		if strings.EqualFold(db.Apps[i].Name, name) {
			return true
		}
	}
	return false
}

func appLocalConf(name string) string {
	return filepath.Join(nginxConfDir(), appConfPrefix+name+".conf")
}

// normalizeAppPath 把用户填的路径整成一个能进 location 的值。
func normalizeAppPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/", nil
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if strings.Contains(p, "..") {
		return "", fmt.Errorf("路径里不能有 ..")
	}
	if !appPathRe.MatchString(p) {
		return "", fmt.Errorf("路径只能用字母、数字和 . _ ~ - /，比如 /app 或 /")
	}
	// location 里带不带结尾斜杠匹配规则不一样：/app 只匹配 /app 本身和 /app/xxx，
	// 但 /appxxx 也会被当成前缀匹配。统一补成 /app/ 更可预测（除了根）。
	if p != "/" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p, nil
}

// parseAppTarget 校验后端地址，返回规范化后的 "127.0.0.1:端口"。
//
// 只许回环地址：面板是给"自己机器上的程序"做反代的，放开外网地址就等于
// 提供了一个免费匿名代理，谁都能拿它去打别人。
// appDbPick 校验页面挑的库名。空 = 不挂库，正常。
func appDbPick(raw string) (string, string) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", ""
	}
	if appDbRecord(name) == nil {
		return "", "台账里没有叫「" + name + "」的库。先去「数据库」建一个（或者把已有的登记进来），再回来挑"
	}
	return name, ""
}

// appPortInUse 这个端口现在有没有程序占着。
// 用 Listen 试而不是拨一下：拨得通说明有程序在听，但"占着"这件事对面板托管的程序
// 是要命的——它一起去就会 bind 失败，用户看到的是"建好了、一起来就退"。
// Listen 失败也可能是权限问题，但后端口都 >1024，实际上就是被占。
func appPortInUse(target string) bool {
	l, err := net.Listen("tcp", target)
	if err != nil {
		return true
	}
	_ = l.Close()
	return false
}

func parseAppTarget(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("后端地址要填，形如 127.0.0.1:3000")
	}
	// 允许只填端口：省得用户还要想主机名怎么写
	if !strings.Contains(raw, ":") {
		raw = "127.0.0.1:" + raw
	}
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return "", fmt.Errorf("后端地址写得不对，形如 127.0.0.1:3000")
	}
	host = strings.TrimSpace(host)
	switch host {
	case "127.0.0.1", "localhost", "::1":
		host = "127.0.0.1"
	default:
		return "", fmt.Errorf("后端只许写 127.0.0.1（本机上的程序），不能指向 %s", host)
	}
	p, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || p < 1 || p > 65535 {
		return "", fmt.Errorf("端口得是 1~65535 的数字")
	}
	if p < 1024 {
		return "", fmt.Errorf("1~1023 是系统端口，别往上挂；换个 1024 以上的")
	}
	if Port > 0 && p == Port {
		return "", fmt.Errorf("%d 是面板自己的端口，换成别的", p)
	}
	if p == 80 || p == 443 {
		return "", fmt.Errorf("80/443 是 nginx 自己在听，后端要用别的端口")
	}
	return host + ":" + strconv.Itoa(p), nil
}

// pickFreeAppPort 给"没说自己要用哪个端口"的应用挑一个空闲的。
//
// 从 10000 起往上找，理由是：1024 以下的系统端口不留、面板端口和 80/443 由
// parseAppTarget 拦着、站点自动分配用的是 8081~8999 那一段。10000 以上是
// 临时端口段里最不容易撞的一块，用着也不碍眼。
// 判断"占用"看三处：系统上真有人 listen、台账里的应用占着、台账里的站点端口占着——
// 只看系统是不够的：应用建好了但程序还没起，那时端口是空的，下一个就不能再挑它。
func pickFreeAppPort() int {
	taken := map[int]bool{Port: true, 80: true, 443: true}
	for _, a := range db.Apps {
		if _, p, err := net.SplitHostPort(a.Target); err == nil {
			if n, e := strconv.Atoi(strings.TrimSpace(p)); e == nil {
				taken[n] = true
			}
		}
	}
	for _, s := range db.Sites {
		p := s.Port
		if p == 0 {
			p = 80
		}
		taken[p] = true
	}
	for p := 10000; p <= 30000; p++ {
		if taken[p] || portListeningFn(p) {
			continue
		}
		return p
	}
	return 0
}

// appDomainConflict 这个域名（或它的 www 变体）有没有被站点/别的应用占着。
// skipID 是"更新自己时别跟自己撞"用的，一期没有编辑，先留着给二期。
func appDomainConflict(domain string, skipID int) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return ""
	}
	names := []string{d}
	if strings.HasPrefix(d, "www.") {
		names = append(names, strings.TrimPrefix(d, "www."))
	} else {
		names = append(names, "www."+d)
	}
	for _, s := range db.Sites {
		// 停用的站也算占着：停站只改台账状态，nginx 里那份配置还在，
		// server_name 照样认这个名字。删掉的站不会留在台账里，所以这里不用筛。
		sd := strings.ToLower(strings.TrimSpace(s.Domain))
		if sd == "" {
			continue
		}
		for _, n := range names {
			if sd == n {
				return "域名 " + s.Domain + " 已经被网站「" + s.Name + "」用了，换个子域名，比如 app." + strings.TrimPrefix(d, "www.")
			}
		}
	}
	for _, a := range db.Apps {
		if a.ID == skipID {
			continue
		}
		ad := strings.ToLower(strings.TrimSpace(a.Domain))
		for _, n := range names {
			if ad == n {
				return "域名 " + a.Domain + " 已经被应用「" + a.Name + "」用了"
			}
		}
	}
	return ""
}

// renderAppConf 生成一条应用的反代配置。
//
// 只写必要的：转发头、WebSocket 升级、稍长的读超时。不写缓存、不改 upstream——
// 这些属于调优，等有实测再说，先保证"能用、能查、能删"。
func renderAppConf(a App) (string, error) {
	domain := strings.TrimSpace(a.Domain)
	if domain == "" {
		return "", fmt.Errorf("要填一个域名或子域名，访客才知道从哪个地址进这个应用")
	}
	if ascii, err := domainToASCII(domain); err == nil && ascii != "" {
		domain = ascii
	}
	if strings.Contains(domain, "*") {
		return "", fmt.Errorf("不支持通配符域名，写具体的一个")
	}
	target, err := parseAppTarget(a.Target)
	if err != nil {
		return "", err
	}
	loc, err := normalizeAppPath(a.Path)
	if err != nil {
		return "", err
	}
	if why := appDomainConflict(domain, a.ID); why != "" {
		return "", fmt.Errorf("%s", why)
	}

	serverName := domain + " www." + domain
	if strings.HasPrefix(domain, "www.") {
		serverName = domain + " " + strings.TrimPrefix(domain, "www.")
	}
	logs := logDirective(appConfPrefix + a.Name)
	// WebSocket 的 Connection 头由这张映射表给值：变量名按应用区分，避免多个应用互相覆盖。
	varName := "app_" + strings.NewReplacer("-", "_").Replace(a.Name) + "_conn"

	// 挂在根路径时没有前缀可传：这一行必须整条不写。
	// （空值会变成 "proxy_set_header X-Forwarded-Prefix ;"，nginx 直接判配置非法）
	prefixHeader := ""
	if loc != "/" {
		prefixHeader = "        proxy_set_header X-Forwarded-Prefix " + strings.TrimSuffix(loc, "/") + ";\n"
	}
	proxy := "    location " + loc + " {\n" +
		"        proxy_pass http://" + target + ";\n" +
		"        proxy_http_version 1.1;\n" +
		"        proxy_set_header Host $host;\n" +
		"        proxy_set_header X-Real-IP $remote_addr;\n" +
		"        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n" +
		"        proxy_set_header X-Forwarded-Proto $scheme;\n" +
		prefixHeader +
		"        proxy_set_header Upgrade $http_upgrade;\n" +
		"        proxy_set_header Connection $" + varName + ";\n" +
		"        proxy_read_timeout 300s;\n" +
		"        proxy_send_timeout 300s;\n" +
		"    }\n"
	// 挂在子路径上时，根路径没有东西可给：给一句人话，别让访客看见 nginx 默认页
	rootNote := ""
	if loc != "/" {
		rootNote = "    location = / {\n" +
			"        return 302 " + loc + ";\n" +
			"    }\n"
	}

	// WebSocket 要靠 Upgrade/Connection 两个头配合。Connection 不能写死 "upgrade"：
	// 普通请求也带上 upgrade 会让后端挂住等协议升级。用一张按应用的映射表决定值。
	connMap := "map $http_upgrade $" + varName + " {\n" +
		"    default upgrade;\n" +
		"    \"\"      close;\n" +
		"}\n"

	out := "# 三亿控云生成 - 应用 " + a.Name + "（反代到 " + target + "）\n" +
		connMap +
		"server {\n" +
		"    listen 80;\n" +
		"    server_name " + serverName + ";\n" +
		"    client_max_body_size 100m;\n" +
		logs +
		rootNote +
		proxy +
		"}\n"

	// 有证书就顺手给 https：用户申请证书是冲着这个域名去的，不给它没意义。
	// 证书不覆盖这个名字时不给——硬挂上去浏览器只会甩一串警告。
	if cp, kp := siteCertFor(domain); cp != "" && kp != "" {
		out += "# 三亿控云生成 - 应用 " + a.Name + "（HTTPS）\n" +
			"server {\n" +
			"    listen 443 ssl;\n" +
			"    server_name " + serverName + ";\n" +
			"    ssl_certificate     " + cp + ";\n" +
			"    ssl_certificate_key " + kp + ";\n" +
			"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
			"    ssl_session_cache shared:SSL:10m;\n" +
			"    client_max_body_size 100m;\n" +
			logs +
			rootNote +
			proxy +
			"}\n"
	}
	return out, nil
}

// publishApp 把一条应用写进面板配置目录并发布到系统 nginx。
func publishApp(a App) error {
	conf, err := renderAppConf(a)
	if err != nil {
		return err
	}
	local := appLocalConf(a.Name)
	if err := os.WriteFile(local, []byte(conf), 0o644); err != nil { // #nosec G306 -- nginx 配置 644 是常规权限，内容不含密钥
		return fmt.Errorf("配置没写进面板目录：%v", err)
	}
	if err := publishNginx(appConfPrefix+a.Name, local); err != nil {
		_ = os.Remove(local)
		return err
	}
	return nil
}

// appTargetUp 探一下后端端口通不通。只连 TCP，不发 HTTP 请求：
// 后端可能不是 HTTP 服务（也可能是只认特定 Host 的），连上了就说明有东西在听。
func appTargetUp(target string) bool {
	conn, err := net.DialTimeout("tcp", target, appProbeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// repairAppsConfs 启动自检：台账里有应用、配置却不在（或跟台账对不上）的，重发一份。
// 这对应一期验收里"面板重生成配置后反代还在"那条——靠的不是记性，是每次开工先对一遍。
func repairAppsConfs() (fixed int, failed int) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	return repairAppsConfsHeld()
}

func repairAppsConfsHeld() (fixed, failed int) {
	if DemoMode || db == nil {
		return 0, 0
	}
	apps := append([]App(nil), db.Apps...)
	for _, a := range apps {
		want, err := renderAppConf(a)
		if err != nil {
			// 台账里的东西现在渲染不出来了（域名撞了、端口非法），如实记一笔，不硬发
			failed++
			continue
		}
		local := appLocalConf(a.Name)
		// 两处都要对：自己目录里的那份，和系统 nginx 里真正在用的那份。
		// 只看自己目录会把"系统里的被删了"当成没事（真机踩过：手删 conf 后重启面板，
		// 本地文件还在、内容一致，自检判定无需重发，反代就真的没了）。
		if localMatches(local, want) && localMatches(systemNginxConf(appConfPrefix+a.Name), want) {
			continue
		}
		if err := publishApp(a); err != nil {
			failed++
			continue
		}
		fixed++
	}
	return fixed, failed
}

// localMatches 这个文件在不在、内容是不是跟想要的一模一样。
func localMatches(path, want string) bool {
	// #nosec G304 -- 路径由受校验的应用名拼出
	have, err := os.ReadFile(path)
	return err == nil && string(have) == want
}

// ---------- 接口 ----------

// appPayload 一条应用给页面看的形状。
func appPayload(a App) map[string]any {
	dir := appDir(a)
	if a.Kind == appCtrKind {
		// 容器没有"安装目录"，能说清位置的只有数据目录
		dir = appCtrDataDirOf(a)
	}
	p := map[string]any{
		"id":         a.ID,
		"name":       a.Name,
		"kind":       a.Kind,
		"domain":     a.Domain,
		"path":       a.Path,
		"target":     a.Target,
		"up":         appTargetUp(a.Target),
		"created_at": a.CreatedAt,
		"run":        a.Run,
		"command":    a.Command,
		"workdir":    a.WorkDir,
		"db":         a.Db,
		"dir":        dir,
	}
	if a.Kind == appCtrKind {
		p["image"] = a.Image
		p["ctr_port"] = a.CtrPort
		p["volumes"] = a.Volumes
		p["env_count"] = len(a.Env)
		p["mem_mb"] = a.MemMB
	}
	return p
}

func apiAppList(w http.ResponseWriter, r *http.Request) {
	apps := append([]App(nil), db.Apps...)
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		out = append(out, appPayload(a))
	}
	okJSON(w, map[string]any{"apps": out}, "ok")
}

// apiAppCreate 建一条应用：先校验、再渲染、发布成功之后才记台账。
// 顺序不能反：先记台账再发布，发布失败就留下一条"看着有、实际没配"的鬼记录。
// appServiceFields 校验「让面板管着」要用的命令和工作目录，顺带规整一下。
// 全部检查放在动系统之前：等建完用户、写完单元才发现命令写错，留下的是残渣。
func appServiceFields(cmd, wd string) (string, string, error) {
	cmd = strings.TrimSpace(cmd)
	wd = strings.TrimSpace(wd)
	if !appSvcSystemdReady() {
		return "", "", fmt.Errorf("这台机器没有在跑 systemd（比如是容器里），管不了常驻进程。改成「自己跑」照样能用反代")
	}
	argv, err := appSvcSplitCommand(cmd)
	if err != nil {
		return "", "", err
	}
	if st, serr := os.Stat(argv[0]); serr != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return "", "", fmt.Errorf("找不到可执行文件「%s」。第一个词要写程序的完整路径，且它得真的有执行权限", argv[0])
	}
	if err := appSvcValidateWorkDir(wd); err != nil {
		return "", "", err
	}
	if st, serr := os.Stat(filepath.Clean(wd)); serr != nil || !st.IsDir() {
		return "", "", fmt.Errorf("工作目录「%s」不存在。先把程序代码放上去，再回来挂", wd)
	}
	return cmd, wd, nil
}

func apiAppCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strings.ToLower(strings.TrimSpace(strVal(m, "name")))
	if !appNameRe.MatchString(name) {
		failJSON(w, "名字用小写字母开头，只能有小写字母、数字、短横线，2~32 位，比如 myapp", 1)
		return
	}
	for _, a := range db.Apps {
		if a.Name == name {
			failJSON(w, "已经有个应用叫「"+name+"」了，换个名字", 1)
			return
		}
	}
	for _, s := range db.Sites {
		if s.Name == name {
			failJSON(w, "已经有网站叫「"+name+"」了，应用换个名字（两者共用一套配置目录）", 1)
			return
		}
		// 应用的配置文件是 sanyi-app-<应用名>.conf，网站 app-<应用名> 的配置也是这份。
		if strings.EqualFold(s.Name, appConfPrefix+name) {
			failJSON(w, "已经有网站叫「"+s.Name+"」了，它的配置文件和这个应用会撞成同一个。应用换个名字，或者先把那个网站改名", 1)
			return
		}
	}
	domain := strings.TrimSpace(strVal(m, "domain"))
	if domain == "" {
		failJSON(w, "要填一个域名或子域名，访客才知道从哪个地址进这个应用", 1)
		return
	}
	if why := appDomainConflict(domain, 0); why != "" {
		failJSON(w, why, 1)
		return
	}
	// 容器型：一个应用一个容器。域名、路径、反代、台账全跟原生程序共用，
	// 差别只在"端口后面是谁"，所以从这里分出去，走另一条建法。
	if strings.EqualFold(strings.TrimSpace(strVal(m, "kind")), appCtrKind) {
		apiAppCreateContainer(w, r, name, domain, m)
		return
	}
	rawTarget := strings.TrimSpace(strVal(m, "target"))
	autoPort := 0
	if rawTarget == "" {
		// 没说用哪个端口就替他挑一个：端口这事用户最容易填错，
		// 撞上已被占用的，建完才发现打不开，还得回来改。
		p := pickFreeAppPort()
		if p == 0 {
			failJSON(w, "这台机器上暂时挑不出空闲端口，后端端口那一栏手动填一个", 1)
			return
		}
		autoPort = p
		rawTarget = "127.0.0.1:" + strconv.Itoa(p)
	}
	target, err := parseAppTarget(rawTarget)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	path, err := normalizeAppPath(strVal(m, "path"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 可选：这条应用连哪个库。挑了就在程序目录里生成一份连接参数，省得手抄账号密码。
	dbName, dbWhy := appDbPick(strVal(m, "db"))
	if dbWhy != "" {
		failJSON(w, dbWhy, 1)
		return
	}
	// 端口现在有没有人占。不是硬拦：手动模式下占着的往往就是用户自己先跑起来的那个程序。
	portBusy := appPortInUse(target)

	// 两条路：自己跑（面板只管反代），或者面板替你管（建 systemd 单元、开机自启、
	// 崩了自动拉起）。不写 run 就按"自己跑"算，跟老版本行为一致。
	run := strings.TrimSpace(strVal(m, "run"))
	if run == "" {
		run = appSvcRunManual
	}
	var cmd, wd string
	if run == appSvcRunService {
		var ferr error
		cmd, wd, ferr = appServiceFields(strVal(m, "command"), strVal(m, "workdir"))
		if ferr != nil {
			failJSON(w, ferr.Error(), 1)
			return
		}
	} else if run != appSvcRunManual {
		failJSON(w, "不认识这种方式："+run, 1)
		return
	}

	a := App{Name: name, Kind: "proxy", Domain: domain, Path: path, Target: target,
		Status: 1, CreatedAt: now(), Run: run, Command: cmd, WorkDir: wd, Db: dbName}
	a.ID = db.next("apps")
	if err := publishApp(a); err != nil {
		failJSON(w, "配置没发出去："+err.Error(), 1)
		return
	}
	memNote := ""
	bootWarn := ""
	var limitMB int64
	if run == appSvcRunService {
		totalMB, _ := readMemInfo()
		var limitNote string
		limitMB, limitNote = appSvcMemPlan(int(totalMB), appSvcAllocatedMB())
		if err := appSvcInstall(a, limitMB); err != nil {
			// 服务没装成，反代配置也别留着：留一半比两样都不留更难查
			_ = unpublishNginx(appConfPrefix + a.Name)
			_ = os.Remove(appLocalConf(a.Name))
			failJSON(w, "没建成，什么都没留下（反代已经撤回）："+err.Error(), 1)
			return
		}
		// 没给上限的原因跟着建成功的消息一起回去，别让用户以为有人管着内存
		memNote = limitNote
		// systemctl restart 返回 0 只代表"这个动作执行了"，程序一起来就退它也算成功。
		// 等一秒再看：如果这会儿已经自动拉起过一次，说明它根本站不住。
		// 这种情况必须当场说，不能让"建好了"糊过去——用户会以为是自己域名解析没生效。
		bootWarn = appSvcBootWarn(a.Name)
	}
	db.Apps = append(db.Apps, a)
	// 显式落盘：这个文件里原来一处 save 都没有，全靠后面别的操作顺手把整份台账带走。
	// 用户建完应用什么都没干就断电，那条就没了。
	db.save()
	db.logOp(sessionOf(r).Username, "新建应用", "反代应用 "+a.Name+" → "+a.Target)
	msg := "建好了。记得这个程序要自己跑起来、只听 127.0.0.1，访客才能打开"
	if autoPort > 0 {
		msg = "建好了。端口留空，面板给你挑了个 " + strconv.Itoa(autoPort) +
			"，把程序跑在 127.0.0.1:" + strconv.Itoa(autoPort) + " 上，访客就能打开"
	}
	if run == appSvcRunService {
		msg = "建好了，程序已经按你的命令起来了，开机也会自己起。崩了 3 秒内会自己拉回来"
		if limitMB > 0 {
			msg += "内存上限 " + mbText(limitMB) + "，超了会被系统收掉再自己起来"
		}
	}
	if memNote != "" {
		msg += "。" + memNote
	}
	if bootWarn != "" {
		msg += "。" + bootWarn
	}
	if portBusy {
		if run == appSvcRunService {
			msg += "。注意：这个端口现在已经有程序在听，面板帮你起的程序大概率绑不上它——" +
				"不是你先前自己跑的那个的话，先把占着的停掉，再点「改」保存一次"
		} else {
			msg += "。这个端口现在已经有程序在听，反代应该能通"
		}
	}
	if dbName != "" {
		if p, err := writeAppEnv(a); err != nil {
			msg += "。不过连库的参数没写成：" + err.Error() + "（库的记录和反代都是好的）"
		} else {
			msg += "。连库参数已经写进 " + p + "，程序里 set -a; . ./" + appDbEnvFile + "; set +a 就能读到"
		}
	}
	okJSON(w, appPayload(a), msg)
}

// apiAppUpdate 改一条已有的应用：域名、路径、目标端口、谁来管进程，都能改。
//
// 名字不给改：systemd 单元名、专用系统账号、nginx 配置文件名全绑在名字上，
// 改名等于删了重建，那还不如直接删了重建。
//
// 顺序上先动系统、成功了才落台账：systemd 那边失败还留着旧台账，等于
// 页面上说"面板管着呢"、机器上其实没有，下次开机谁也不知道该信哪个。
func apiAppUpdate(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	idx := -1
	for i, a := range db.Apps {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "没这个应用，刷新一下页面", 1)
		return
	}
	old := db.Apps[idx]
	m := jsonBody(r)

	// 容器型是另一套"谁起进程"，改法不一样（改参数=重建容器），分出去。
	if old.Kind == appCtrKind {
		apiAppUpdateContainer(w, r, idx, old, m)
		return
	}

	domain := strings.TrimSpace(strVal(m, "domain"))
	if domain == "" {
		failJSON(w, "域名不能空着，访客得知道从哪个地址进这个应用", 1)
		return
	}
	if why := appDomainConflict(domain, id); why != "" {
		failJSON(w, why, 1)
		return
	}
	target, err := parseAppTarget(strVal(m, "target"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	path, err := normalizeAppPath(strVal(m, "path"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	dbName, dbWhy := appDbPick(strVal(m, "db"))
	if dbWhy != "" {
		failJSON(w, dbWhy, 1)
		return
	}
	portBusy := appPortInUse(target)
	run := strings.TrimSpace(strVal(m, "run"))
	if run == "" {
		run = appSvcRunManual
	}
	var cmd, wd string
	if run == appSvcRunService {
		var ferr error
		cmd, wd, ferr = appServiceFields(strVal(m, "command"), strVal(m, "workdir"))
		if ferr != nil {
			failJSON(w, ferr.Error(), 1)
			return
		}
	} else if run != appSvcRunManual {
		failJSON(w, "不认识这种方式："+run, 1)
		return
	}

	next := old
	next.Domain, next.Path, next.Target = domain, path, target
	next.Run, next.Command, next.WorkDir = run, cmd, wd
	next.Db = dbName

	// 进程那边三种情况。只改域名、路径、目标端口的时候不碰 systemd——那三样跟单元没关系，
	// 为改个域名去重启用户的程序，是没事找事。
	var svcNote string
	switch {
	case run == appSvcRunService && old.Run != appSvcRunService:
		totalMB, _ := readMemInfo()
		limitMB, note := appSvcMemPlan(int(totalMB), appSvcAllocatedMBExcept(old.Name))
		if err := appSvcInstall(next, limitMB); err != nil {
			failJSON(w, "没改成，还按原来那样只做反代："+err.Error(), 1)
			return
		}
		svcNote = "现在由面板管着了"
		if limitMB > 0 {
			svcNote += "，内存上限 " + mbText(limitMB)
		}
		if note != "" {
			svcNote += "。" + note
		}
		if w := appSvcBootWarn(next.Name); w != "" {
			svcNote += "。" + w
		}
	case run == appSvcRunService && old.Run == appSvcRunService && (old.Command != cmd || old.WorkDir != wd):
		totalMB, _ := readMemInfo()
		limitMB, note := appSvcMemPlan(int(totalMB), appSvcAllocatedMBExcept(old.Name))
		if err := appSvcInstall(next, limitMB); err != nil {
			// install 失败会自己清干净，也就是说这个应用现在既没有服务、也不该再说
			// 自己"由面板管着"。台账退回只管反代，别留个对不上的状态。
			db.Apps[idx].Run = appSvcRunManual
			db.Apps[idx].Command = ""
			db.Apps[idx].WorkDir = ""
			db.save()
			failJSON(w, "新命令没起来，服务已经撤掉了，现在这个应用只做反代；把命令改对了再改一次。"+err.Error(), 1)
			return
		}
		svcNote = "按新命令重发了，服务已经重起"
		if note != "" {
			svcNote += "。" + note
		}
		if w := appSvcBootWarn(next.Name); w != "" {
			svcNote += "。" + w
		}
	case run != appSvcRunService && old.Run == appSvcRunService:
		if cerr := appSvcUninstall(old.Name); cerr != nil {
			svcNote = "面板不管它的进程了，但没停干净：" + cerr.Error()
		} else {
			svcNote = "面板不管它的进程了，服务已经撤掉，程序文件没动"
		}
	}

	if err := publishApp(next); err != nil {
		failJSON(w, "系统里的反代配置没换成功："+err.Error(), 1)
		return
	}
	db.Apps[idx] = next
	db.save()
	db.logOp(sessionOf(r).Username, "改应用", "反代应用 "+old.Name)
	msg := "改好了：" + next.Domain + strings.TrimSuffix(next.Path, "/") + " → " + next.Target
	if svcNote != "" {
		msg += "。" + svcNote
	}
	if portBusy && run == appSvcRunService {
		msg += "。这个端口现在已经有程序在听，面板帮你起的程序可能绑不上它"
	}
	switch {
	case dbName != "" && dbName != old.Db:
		if p, err := writeAppEnv(next); err != nil {
			msg += "。连库参数没写成：" + err.Error()
		} else {
			msg += "。连库参数按新挑的库重写了：" + p
		}
	case dbName != "" && (old.Run != run || old.WorkDir != wd):
		// 换了自己跑/面板管着、或者换了工作目录，文件要落到新目录、属主也可能变
		if p, err := writeAppEnv(next); err == nil {
			msg += "。连库参数在新目录里也放了一份：" + p
		}
	case dbName == "" && old.Db != "":
		// 不替用户删文件：程序可能正读着它。说清在哪儿、要不要自己清
		msg += "。这条应用不再挂库了；原来的参数文件还在 " + appDbEnvPath(old) + "，不用了自己删"
	}
	okJSON(w, appPayload(next), msg)
}

// apiAppDelete 删一条应用：先摘系统配置，再删本地文件，最后删台账。
// 顺序反了的话，配置留在系统里，nginx 每次重载都把它带回来。
func apiAppDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	idx := -1
	for i, a := range db.Apps {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "没这个应用，刷新一下页面", 1)
		return
	}
	a := db.Apps[idx]
	// 先停服务再摘配置：服务还在跑着、反代却没了，访客看到的是 502，
	// 比"直接打不开"更难判断发生了什么。
	var cleanErr error
	switch {
	case a.Kind == appCtrKind:
		// 容器：先删容器（rm -f 相当于先停），再摘配置。
		// 镜像不删：同一个镜像可能还有别的应用在用，删了下次又得拉一遍。
		cleanErr = appCtrRemove(a.Name)
	case a.Run == appSvcRunService:
		cleanErr = appSvcUninstall(a.Name)
	}
	if err := unpublishNginx(appConfPrefix + a.Name); err != nil {
		failJSON(w, "系统里的反代配置没摘干净，先别删："+err.Error(), 1)
		return
	}
	_ = os.Remove(appLocalConf(a.Name))
	db.Apps = append(db.Apps[:idx], db.Apps[idx+1:]...)
	db.save()
	db.logOp(sessionOf(r).Username, "删除应用", "反代应用 "+a.Name)
	what := "程序文件"
	where := appDir(a)
	if a.Kind == appCtrKind {
		what = "数据目录"
		where = appCtrDataDirOf(a)
	}
	msg := "删了。反代配置已经从 nginx 里摘掉，" + what + "没动"
	if where != "" {
		msg += "，还在 " + where
	}
	if cleanErr != nil {
		// 删库已经做了，退不回去。只能把"其实没清干净"明说出来，别让人以为完事了
		if a.Kind == appCtrKind {
			msg += "。不过容器没删干净：" + cleanErr.Error() + "，用 docker ps -a 看一下 sanyi-app-" + a.Name
		} else {
			msg += "。不过服务没清干净：" + cleanErr.Error() + "，建议查一下 systemctl status " + appSvcUnitName(a.Name)
		}
	}
	okJSON(w, map[string]any{"deleted": true, "clean": cleanErr == nil}, msg)
}

// apiAppRepublish 按台账重发这份配置。改过证书、后端端口、路径之后用它。
func apiAppRepublish(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	for _, a := range db.Apps {
		if a.ID != id {
			continue
		}
		if err := publishApp(a); err != nil {
			failJSON(w, "重发失败："+err.Error(), 1)
			return
		}
		db.logOp(sessionOf(r).Username, "重发应用配置", "反代应用 "+a.Name)
		okJSON(w, appPayload(a), "按台账重发了一遍："+a.Domain+strings.TrimSuffix(a.Path, "/")+" → "+a.Target)
		return
	}
	failJSON(w, "没这个应用，刷新一下页面", 1)
}

func handleHosting(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "hosting")
	renderPage(w, "hosting", pd)
}

const appSvcSuffix = ".service"

type orphanAppSvc struct {
	Name string `json:"name"`
	Unit string `json:"unit"`
	// Active 是 systemd 的 ActiveState（active / inactive / failed）；问不到就是 unknown。
	Active  string `json:"active"`
	Running bool   `json:"running"`
	Enabled bool   `json:"enabled"`
	// InLedger 这个应用在台账里还在，只是设置成了"自己跑"。这种也不算正常：
	// 单元还在开机就会被拉起来，跟"面板不管它"是两回事。
	InLedger bool `json:"in_ledger"`
	// Dangling 单元文件已经不在了、只剩开机自启的那条软链。
	// 这种 systemd 在开机时会按软链去加载，找不到文件就报一条失败；页面上从来没人管。
	Dangling   bool   `json:"dangling"`
	Link       string `json:"link,omitempty"`
	User       string `json:"user"`
	UserExists bool   `json:"user_exists"`
}

// appOrphanScope 谁是"应该有一个单元"的。
//
// 只有 Run 是"让面板管着"的应用才该有单元。其余两种情况都算要清的：
//   - 台账里压根没这个名字（删了应用没删干净、搬机器搬过来的）
//   - 台账里有，但改成了"自己跑"（改的时候面板会去卸载单元，卸载失败就留下了）
//
// 分开记 all 是为了在页面上把第二种说清楚——不然用户看见"孤儿"里有自己认识的名字会以为见鬼了。
type appOrphanScope struct {
	svc map[string]bool
	all map[string]bool
}

// orphanAppScope 抄一份台账。调用方要持着 storeMu。
func orphanAppScope() appOrphanScope {
	sc := appOrphanScope{svc: map[string]bool{}, all: map[string]bool{}}
	for _, a := range db.Apps {
		sc.all[a.Name] = true
		if a.Run == appSvcRunService {
			sc.svc[a.Name] = true
		}
	}
	return sc
}

// appSvcUnitDir 单元文件所在目录。跟着 appSvcUnitPathFn 走，测试把路径指到临时目录时这里自动跟上。
func appSvcUnitDir() string { return filepath.Dir(appSvcUnitPathFn("probe")) }

// appSvcUserExists 专用账号还在不在。
func appSvcUserExists(name string) bool {
	out, code, err := appSvcRun("id", "-u", appSvcUserName(name))
	return err == nil && code == 0 && strings.TrimSpace(out) != ""
}

// orphanAppRef 纯扫盘扫到的一条"不该有的服务"。还没问 systemd、没查账号。
//
// 为什么分两层：告警扫描（定时 + 首页）只需要知道"有几条"，它跑得勤，
// 不能每条都去 systemctl show 一次、id 一次；页面要细节时才补状态。
type orphanAppRef struct {
	Name     string
	Unit     string
	Link     string
	Dangling bool
	InLedger bool
}

// scanOrphanAppRefs 只读目录，不问 systemd、不查账号。调用方要持着 storeMu 备好 scope。
//
// 两支都要扫：
//   - 目录里的单元文件本体（删应用没卸干净、搬机器搬过来的）
//   - *.wants / *.requires 里的开机自启软链（`systemctl enable` 建的就是它）。
//     单元文件被手工删掉、disable 又没跑成的时候，软链会留在那儿——开机时 systemd
//     按它去加载、找不到文件就报一条失败，页面上什么也看不见。
func scanOrphanAppRefs(scope appOrphanScope) []orphanAppRef {
	dir := appSvcUnitDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := []orphanAppRef{}
	seen := map[string]bool{}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, appSvcPrefix) || !strings.HasSuffix(n, appSvcSuffix) {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(n, appSvcPrefix), appSvcSuffix)
		if name == "" || scope.svc[name] {
			continue
		}
		seen[name] = true
		out = append(out, orphanAppRef{Name: name, Unit: n, InLedger: scope.all[name]})
	}
	out = append(out, scanAppSvcLooseLinks(dir, scope, seen)...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// scanAppSvcLooseLinks 找"单元文件已经不在、开机自启的软链还在"的那些。
// seen 是本层已经列过的名字：本体在的走上面那条路（disable 会顺手删软链），这里不重复。
func scanAppSvcLooseLinks(dir string, scope appOrphanScope, seen map[string]bool) []orphanAppRef {
	var out []orphanAppRef
	dirs, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dn := d.Name()
		if !strings.HasSuffix(dn, ".wants") && !strings.HasSuffix(dn, ".requires") {
			continue
		}
		wd := filepath.Join(dir, dn)
		links, lerr := os.ReadDir(wd)
		if lerr != nil {
			continue
		}
		for _, le := range links {
			n := le.Name()
			if !strings.HasPrefix(n, appSvcPrefix) || !strings.HasSuffix(n, appSvcSuffix) {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(n, appSvcPrefix), appSvcSuffix)
			if name == "" || scope.svc[name] || seen[name] {
				continue
			}
			// 本体还在的话上面已经列了，这里别再报一遍
			if _, serr := os.Stat(appSvcUnitPathFn(name)); serr == nil {
				continue
			}
			seen[name] = true
			out = append(out, orphanAppRef{
				Name: name, Unit: n, Link: filepath.Join(wd, n),
				Dangling: true, InLedger: scope.all[name],
			})
		}
	}
	return out
}

// findOrphanAppSvcs 在扫盘结果上补状态（问 systemd、查账号），给页面用。
func findOrphanAppSvcs(scope appOrphanScope) []orphanAppSvc {
	refs := scanOrphanAppRefs(scope)
	out := make([]orphanAppSvc, 0, len(refs))
	for _, ref := range refs {
		it := orphanAppSvc{
			Name: ref.Name, Unit: ref.Unit, Link: ref.Link, Dangling: ref.Dangling,
			InLedger: ref.InLedger, User: appSvcUserName(ref.Name),
			// 单元文件不在、或这台机器没跑 systemd：状态都问不到，就写 unknown。
			// 不能顺手写成"没在跑"——那是在编。
			Active: "unknown",
		}
		if !ref.Dangling {
			st := appSvcReadState(ref.Name)
			if st.Active != "" {
				it.Active = st.Active
			}
			it.Running = st.Sub == "running"
			it.Enabled = st.Enabled
		}
		it.UserExists = appSvcUserExists(ref.Name)
		out = append(out, it)
	}
	return out
}

// appSvcPurgeOrphan 收掉一个不该有的服务：停、取消自启、删单元、reload、删专用账号。
//
// 和 appSvcUninstall 的区别只在没 systemd 的那条路：uninstall 看到没有 systemd 就直接返回成功，
// 单元文件留在盘上——那这里的"清掉了"就成了假话。没有 systemd 时单元不会生效，
// 所以此时只删文件 + 账号，照样算清干净。
func appSvcPurgeOrphan(name string) error {
	if appSvcSystemdReady() {
		return appSvcUninstall(name)
	}
	if err := os.Remove(appSvcUnitPathFn(name)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("单元文件没删掉")
	}
	appSvcRemoveUser(name)
	return nil
}

// appSvcDropDangling 单元文件已经不在了，只剩开机自启的那条软链。
// stop / disable 对不存在的单元没意义（disable 反而会报错说单元不存在），
// 所以只删软链、让 systemd 重新读一遍、把专用账号收走。
func appSvcDropDangling(name, link string) error {
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("开机自启的链接没删掉")
	}
	if appSvcSystemdReady() {
		_, _, _ = appSvcSystemctl("daemon-reload")
		// 单元没加载过，reset-failed 多半什么也不做；留着是因为它万一在失败列表里挂着，
		// 不清就会一直在 `systemctl --failed` 上闪。
		_, _, _ = appSvcSystemctl("reset-failed", appSvcUnitName(name))
	}
	appSvcRemoveUser(name)
	return nil
}

// apiAppOrphans 列出不归面板管的应用服务（只读）。
func apiAppOrphans(w http.ResponseWriter, r *http.Request) {
	// 这条路径不在全局锁里（见 pathSelfLocked）：每个单元都要问一次 systemd、查一次账号，
	// 单元多的时候要几秒。占着锁就是"打开应用页、全站跟着排队"。
	storeMu.RLock()
	scope := orphanAppScope()
	storeMu.RUnlock()
	items := findOrphanAppSvcs(scope)
	okJSON(w, map[string]any{"items": items, "dir": appSvcUnitDir()}, "")
}

// apiAppOrphansPurge 清掉它们。
func apiAppOrphansPurge(w http.ResponseWriter, r *http.Request) {
	storeMu.RLock()
	scope := orphanAppScope()
	storeMu.RUnlock()
	items := findOrphanAppSvcs(scope)
	if len(items) == 0 {
		okJSON(w, nil, "没有要清的，机器上每个服务台账都认")
		return
	}
	removed := 0
	var kept []string
	for _, it := range items {
		// 清之前再确认一次台账：上面那几秒里可能刚好有人把这条应用改回"让面板管着"。
		storeMu.RLock()
		nowWanted := orphanAppScope().svc[it.Name]
		storeMu.RUnlock()
		if nowWanted {
			continue
		}
		var err error
		if it.Dangling {
			// 单元文件已经不在，只剩开机自启的软链：停也没得停，只删链接
			err = appSvcDropDangling(it.Name, it.Link)
		} else {
			err = appSvcPurgeOrphan(it.Name)
		}
		if err != nil {
			kept = append(kept, it.Name+"（"+err.Error()+"）")
			continue
		}
		removed++
	}
	if removed > 0 {
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "清理不归面板管的应用服务", itoa(removed)+" 个")
		db.save()
		storeMu.Unlock()
	}
	if len(kept) > 0 {
		// 清不掉就如实说：进程卡着停不掉、单元文件被锁住都会这样，别让人以为清完了。
		failJSON(w, fmt.Sprintf("清掉了 %d 个，还有 %d 个没清干净（%s），过一会儿再点一次",
			removed, len(kept), strings.Join(kept, "、")), 1)
		return
	}
	okJSON(w, map[string]any{"removed": removed},
		"清掉 "+itoa(removed)+" 个。程序文件没动，还在各自目录里；想接着用就重新建一条应用")
}
