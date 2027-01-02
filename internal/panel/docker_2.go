package panel

import (
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
)

// ===== 原 docker_market_api.go =====
// ---------- Docker ----------
func apiDockerList(w http.ResponseWriter, r *http.Request) {
	installed := dockerInstalled()
	ok, msg := dockerDaemonOK()
	containers := []map[string]any{}
	images := []map[string]any{}
	if ok {
		containers = dockerListContainers()
		images = dockerListImages()
	}
	okJSON(w, map[string]any{
		"containers": containers,
		"images":     images,
		"status": map[string]any{
			"installed": installed,
			"running":   ok,
			"msg":       msg,
		},
	}, "ok")
}

// apiDockerInstall 一键装 Docker 并把服务拉起来。
//
// 只做三件快事：看装没装、过系统操作闸门、占坑丢后台。
// 装包那几分钟以前占着全局写锁同步跑，现在页面轮询 /api/docker/job 看进度。
func apiDockerInstall(w http.ResponseWriter, r *http.Request) {
	if dockerInstalledCheck() {
		failJSON(w, "Docker 已经装过了，不用重复装", 1)
		return
	}
	if !sysGuardGate(w, r, "在系统里装 Docker（会改软件源、装系统包、开系统服务）") {
		return
	}
	if !startBGJob(dockerJob, "docker:install", "Docker", sessionOf(r).Username, "安装Docker", dockerInstallRun) {
		failJSON(w, "正在忙别的 Docker 操作，等它干完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "开始装了，页面会显示进度，关掉页面也不影响")
}

// apiDockerDaemon 启动已装但没在跑的 Docker 服务。
func apiDockerDaemon(w http.ResponseWriter, r *http.Request) {
	if !dockerInstalledCheck() {
		failJSON(w, "还没装 Docker，先点「帮我装 Docker」", 1)
		return
	}
	if !sysGuardGate(w, r, "启动系统里的 Docker 服务") {
		return
	}
	if !startBGJob(dockerJob, "docker:daemon", "Docker 服务", sessionOf(r).Username, "启动Docker", dockerDaemonRun) {
		failJSON(w, "正在忙别的 Docker 操作，等它干完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "开始启动了，页面会显示进度")
}

// apiDockerCtl 启动/停止/重启某个容器。
func apiDockerCtl(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	action := r.PathValue("action")
	if !dockerIDRe.MatchString(cid) {
		failJSON(w, "容器名不合法，刷新页面重试", 1)
		return
	}
	if dockerCtlZh(action) == action {
		failJSON(w, "不支持的操作", 1)
		return
	}
	if !sysGuardGate(w, r, "动系统里正在跑的容器 "+cid+"（启动/停止/重启）") {
		return
	}
	zh := map[string]string{"start": "启动容器", "stop": "停止容器", "restart": "重启容器"}[action]
	if !startBGJob(dockerJob, "docker:"+cid+":"+action, "容器 "+cid, sessionOf(r).Username, zh, dockerCtlRun(cid, action)) {
		failJSON(w, "正在忙别的 Docker 操作，等它干完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "开始"+dockerCtlZh(action)+"了，页面会显示进度")
}

// apiDockerJob 页面轮询：Docker 那件事现在到哪一步、成没成。
func apiDockerJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, dockerJob.snapshot(), "ok")
}

// ---------- 应用商店 ----------
// isInstalled 查命令是否存在。用 LookPath 而不是拼 shell 命令，
// 免得哪天有人把用户输入传进来造成命令注入。
func isInstalled(name string) bool {
	if name == "" || strings.ContainsAny(name, " \t\n;&|$`'\"") {
		return false
	}
	_, err := exec.LookPath(name)
	return err == nil
}

// apiMarketInstall 点「安装」那一刻只做三件事：认出组件、过系统操作闸门、把活丢到后台。
//
// 以前这里是同步的：apt 装包 + systemctl 起服务全在请求里跑，还占着全局写锁，
// 装个环境能让全站面板等好几分钟，用户关掉页面就再也看不到结果。
// 现在立刻回一句"开始装了"，页面去轮询 /api/market/job 拿进度和结果。
func apiMarketInstall(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	key := strVal(m, "key")
	var comp *marketComp
	for i := range marketComps {
		if marketComps[i].Key == key {
			comp = &marketComps[i]
			break
		}
	}
	if comp == nil {
		failJSON(w, "没有这个组件："+key, 1)
		return
	}
	if isInstalled(comp.Bin) {
		failJSON(w, comp.Name+" 已经装好了，不用重复装", 1)
		return
	}
	if !sysGuardGate(w, r, "在系统里装「"+comp.Name+"」（会改软件源、装系统包、开系统服务）") {
		return
	}
	if !startMarketInstall(key, comp.Name, sessionOf(r).Username) {
		failJSON(w, "正在装另一个组件（"+marketCompName(marketJob.runningKey())+"），等它装完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true, "key": key},
		"开始装了，这一步要几分钟，页面会一直显示进度，关掉页面也不影响安装")
}

// apiMarketJob 前台轮询：现在装到哪一步了、装成没成。
func apiMarketJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, marketJob.snapshot(), "ok")
}

// wpDeployStart 起"后台装 WordPress"这条任务。抽成一个变量是为了两件事：
// 一是测试里换成空跑——不然点一下就开始建库、apt、下 WordPress，又慢又脏，
// 还会在测试结束后继续往台账里写；二是以后换执行器只改这一处。
var wpDeployStart = func(id int, name, domain, user string) {
	wpJobSet(id, func(j *wpJob) { *j = wpJob{Running: true} })
	// 用 safeGo 并在内部 defer 复位任务：哪怕部署中途 panic，wpJob 也不会永远卡在 running
	safeGo("WordPress部署", func() {
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("部署出了内部错误，已自动停下，看面板日志")
			}
			wpJobSet(id, func(j *wpJob) {
				j.Running = false
				j.Done = err == nil
				if err != nil {
					j.Err = err.Error()
				}
			})
		}()
		// 这条是「建站时顺手装 WordPress」，库一律在本机建（0）
		err = doWPDeploy(id, name, domain, user, 0)
	})
}

// apiMarketWordpress 「常用软件」页那个一键部署：建站 + 装 WordPress 一条龙。
// 以前这里只回一句"去别的地方点"，页面上却写着"自动建站、建库、安装"——
// 用户点一次就以为是坏的。现在真接上了。
func apiMarketWordpress(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strings.TrimSpace(strVal(m, "name"))
	domain := strings.TrimSpace(strVal(m, "domain"))
	if name == "" {
		failJSON(w, "先给网站起个名字", 1)
		return
	}
	if !safeToken(name) {
		failJSON(w, "网站名不合法：只能字母、数字、点、横线、下划线", 1)
		return
	}
	if domain != "" && !safeToken(domain) {
		failJSON(w, "域名不合法：只能字母、数字、点、横线", 1)
		return
	}
	// 没填域名就是"先用 IP 看"，别编个 name.example.com 糊上。
	// 编了假域名，站是建好了，用 IP 一打开还是"要用自己的域名访问"，
	// 小白装完第一眼就以为坏了——跟"新建网站"那边是同一个坑。
	//
	// 第一段：读锁里把重名、域名占用、端口核一遍，台账一个字都不动。
	// 发布那半秒不能占着全局写锁（一个人装 WordPress，全站页面跟着等），
	// 所以校验和记账拆成两段。
	storeMu.RLock()
	dup := ""
	for _, site := range db.Sites {
		if strings.EqualFold(site.Name, name) {
			dup = "这个网站名已经用过了，换一个"
			break
		}
	}
	domainWhy := ""
	if domain != "" {
		domainWhy = domainTaken(domain, 0)
	}
	// 没域名要占 80：一台机器只有第一个能占 IP 直达的位置，后面的自动挑端口，
	// 否则两份 default_server 一撞，nginx -t 不过，整机站点全挂。
	port := 80
	if domain == "" && !shouldBeDefault80(name) {
		port = pickFreeSitePort()
	}
	owner := 0
	if me := currentUser(r); me != nil {
		owner = me.ID
	}
	storeMu.RUnlock()
	if dup != "" {
		failJSON(w, dup, 1)
		return
	}
	if domainWhy != "" {
		failJSON(w, domainWhy, 1)
		return
	}
	d := siteDraft{
		name: name, domain: domain, root: filepath.Join(NginxWebRoot, name),
		port: port, php: 0, remark: "WordPress", owner: owner,
	}
	// 第二段：锁外建目录、写配置、发布 nginx、等它真起来，和别的建站排同一队。
	siteCreateMu.Lock()
	id, why, note := publishSiteDraft(d, sessionOf(r).Username, "新增站点", func() string {
		for _, site := range db.Sites {
			if strings.EqualFold(site.Name, d.name) {
				return "这个网站名刚被别人用掉了，换一个再来"
			}
		}
		if d.domain != "" {
			if dw := domainTaken(d.domain, 0); dw != "" {
				return dw
			}
		}
		return ""
	})
	siteCreateMu.Unlock()
	if why != "" {
		failJSON(w, why, 1)
		return
	}

	// 站建好了，接着在后台装 WordPress，跟"我的网站"里点那个按钮是同一套流程
	wpDeployStart(id, name, domain, sessionOf(r).Username)
	okJSON(w, map[string]any{"id": id, "site_id": id, "running": true,
		"access_url": accessURLFor(r, domain, port), "port": port},
		withIsolateNote("网站建好了，正在装 WordPress。装完会弹出来告诉你后台账号密码", note))
}

// ===== 原 docker_job.go =====
// Docker 这一页的三件事：装 Docker、启动服务、启停某个容器。
//
// 以前它们都是同步请求，而且整段占着全局写锁：装 Docker 要 dnf/apt 装几百兆、
// 起服务要等十几秒轮询、启停容器要等 docker 回话（慢的时候几十秒）。
// 点一下，全站面板跟着等；用户关掉页面也不知道到底成没成。
//
// 现在统一走 bgJobState：点一下只做校验和占坑，活丢后台跑，页面轮询 /api/docker/job。
// 三件事共用一份任务状态——它们都动同一个 Docker，本来就不该同时干两件。

var dockerJob = &bgJobState{}

// dockerInstalledCheck 问"这台机器上装没装 Docker"（单测里换成假的，
// 免得跑测试的那台机器装了 Docker 就测不成装的那条路）。
var dockerInstalledCheck = dockerInstalled

// dockerInstallRun 装 Docker 的真活，带进度（单测里换成假的）。
var dockerInstallRun = func(stage func(string)) error {
	if err := dockerInstall(stage); err != nil {
		return err
	}
	dockerJob.setFinal("Docker 装好了，已经跑起来")
	return nil
}

// dockerDaemonRun 把已经装好但没跑的服务拉起来。
var dockerDaemonRun = func(stage func(string)) error {
	stage("正在启动 Docker 服务（起不来会退到受限模式再试一次）")
	if err := startDockerDaemon(); err != nil {
		return err
	}
	dockerJob.setFinal("Docker 服务已启动")
	return nil
}

// dockerActionRun 真正动容器的那一步（单测里换成假的，免得碰真 docker）。
var dockerActionRun = dockerAction

// dockerCtlRun 启停/重启一个容器。
var dockerCtlRun = func(id, action string) func(stage func(string)) error {
	return func(stage func(string)) error {
		stage("正在" + dockerCtlZh(action) + "容器 " + id)
		if err := dockerActionRun(id, action); err != nil {
			return err
		}
		dockerJob.setFinal("已" + dockerCtlZh(action))
		return nil
	}
}

// dockerCtlZh 把动作翻成页面上能看懂的两个字。
func dockerCtlZh(action string) string {
	switch action {
	case "start":
		return "启动"
	case "stop":
		return "停止"
	case "restart":
		return "重启"
	}
	return action
}
