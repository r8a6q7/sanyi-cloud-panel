package panel

// 应用托管（一期）：把「反代规则」变成面板自己管的东西。
//
// 为什么要有这一层：以前用户把自己的程序（Node、Go、Python 写的后台）跑在
// 127.0.0.1:3000，再手写一段 nginx 反代。那段配置面板看不见——备份不带、搬机就丢、
// 体检不管、改名不动它，出问题只能 SSH 进去翻。这不是"会不会被覆盖"的问题，
// 是"面板根本不知道它存在"。
//
// 所以一条应用 = 台账里一条记录 + 一份面板生成的 conf（`app-<名字>.conf`）+ 一个
// 后端地址（只许 127.0.0.1）。面板负责生成、发布、启动自检补建、删除时一起摘掉。
//
// 一期只做反代（kind=proxy）：后端进程怎么起仍是用户自己的事，但面板会去看
// 那个端口通不通，并且把"通不通"摆在页面上——不会出现"面板说好的、访客打不开"。
//
// 边界（写清楚，不假装）：
//   - 后端地址只认 127.0.0.1:端口。指向公网地址等于给面板开了个任意反代的口子。
//   - 端口不能是面板自己的端口，也不能是 80/443（那两个是 nginx 自己在听）。
//   - 域名必须填，且不能和已有站点/应用撞车。撞了就不建，说清撞在哪儿。
//   - 路径前缀照原样转发给后端（后端收到的是完整路径，含前缀）。要剥前缀得另配，
//     一期不做——剥错了后端全部 404，比不剥更难查。

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
	return map[string]any{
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
		"dir":        appDir(a),
	}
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
	if a.Run == appSvcRunService {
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
	msg := "删了。反代配置已经从 nginx 里摘掉，程序文件没动，还在 " + appDir(a)
	if cleanErr != nil {
		// 删库已经做了，退不回去。只能把"其实没清干净"明说出来，别让人以为完事了
		msg += "。不过服务没清干净：" + cleanErr.Error() + "，建议查一下 systemctl status " + appSvcUnitName(a.Name)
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
