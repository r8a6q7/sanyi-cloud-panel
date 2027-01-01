// API 处理器：返回 {code:0,data,msg}，全部需登录。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ---------- 站点访问地址 ----------

// publicHost 取用户访问面板时用的主机名（去掉端口）。
// 拿它拼站点地址，用户在哪个地址打开的面板，就能用同一个地址打开网站，
// 不会出现"面板里写 127.0.0.1，用户点开是空白"这种坑。
func publicHost(r *http.Request) string {
	h := r.Host
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return strings.Trim(h, "[]")
}

// accessURLFor 站点访问地址：有域名走域名，没域名用 IP + 端口。
func accessURLFor(r *http.Request, domain string, port int) string {
	if d := strings.TrimSpace(domain); d != "" {
		// 台账里存的是 xn-- 形态（nginx 和证书只认它），但给人看的地址得是中文，
		// 不然用户填了「王强.中国」，面板回一句 http://xn--41t256b.xn--fiqs8s/，会以为自己填错了。
		shown := domainDisplay(d)
		if shown == "" {
			shown = d
		}
		// 绑了域名但站点仍在 8083 这类端口上时，地址得带端口，否则点开是空白。
		if port > 0 && port != 80 && port != 443 {
			return "http://" + shown + ":" + itoa(port) + "/"
		}
		return "http://" + shown + "/"
	}
	h := publicHost(r)
	if port == 0 {
		port = 80
	}
	if port == 80 {
		return "http://" + h + "/"
	}
	return "http://" + h + ":" + itoa(port) + "/"
}

// pickFreeSitePort 给"没域名"的站挑端口：从 8081 往上找，台账占用和
// 别的程序监听着的都跳过，免得抢端口互相打架。
func pickFreeSitePort() int {
	for p := 8081; p < 9000; p++ {
		if p == Port { // 面板自己
			continue
		}
		used := false
		for _, s := range db.Sites {
			sp := s.Port
			if sp == 0 {
				sp = 80
			}
			if sp == p {
				used = true
				break
			}
		}
		if used || portListening(p) {
			continue
		}
		return p
	}
	return 8080
}

// checkSitePortUsable 建站/改端口之前先看一眼这个端口能不能用。
// 面板自己占着的、SSH 和数据库这些系统服务的、被别的程序占着的，一律当场拦。
// 不拦的后果很具体：用户看到"站点创建成功"，网站却打不开，
// 而且这份坏配置还会卡住之后每一次配置变更。
// 80 和 443 不拦——所有站共用这两个，由 nginx 自己分配。
func checkSitePortUsable(port int) string {
	if port <= 0 || port > 65535 {
		return "端口填得不对，应该是 1 到 65535 之间的数字"
	}
	if port == Port {
		return fmt.Sprintf("端口 %d 是面板自己在用的，网站不能用它。留空（用 80），或者填 8080 以上没被占的端口", port)
	}
	switch port {
	case 22:
		return "端口 22 是远程登录服务器（SSH）用的，网站占了它，你就登不进服务器了"
	case 3306:
		return "端口 3306 是数据库用的，网站占了它，数据库就连不上了"
	case 6379:
		return "端口 6379 是缓存服务（Redis）用的，网站占了它，缓存就不工作了"
	}
	if port == 80 || port == 443 {
		return ""
	}
	if portListeningFn(port) {
		return fmt.Sprintf("端口 %d 已经被别的程序占着了，网站用这个端口打不开。换一个没被占的（8080 以上一般都有空的）", port)
	}
	return ""
}

// ---------- 请求 JSON 解析 ----------// 限制请求体大小，防止恶意大请求拖垮内存
func jsonBody(r *http.Request) map[string]any {
	var m map[string]any
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = json.Unmarshal(body, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func strVal(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// ---------- 系统 ----------
func apiSystemOverview(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到服务器的运行情况")
		return
	}
	okJSON(w, overview(), "ok")
}

func apiSystemMonitor(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到服务器的运行情况")
		return
	}
	okJSON(w, monitor(), "ok")
}

func apiSystemProcesses(w http.ResponseWriter, r *http.Request) {
	okJSON(w, processList(30), "ok")
}

// ---------- 网站 ----------
func apiSitesList(w http.ResponseWriter, r *http.Request) {
	// 站点管理员只看得到归自己的站，别人的站名都不该露出来
	sites := visibleSites(r)
	// 台账里存着 WordPress 后台密码（不然重启就丢了），列表上必须抹掉：
	// 只读 API 令牌也能打这个接口，密码不能从这儿漏出去。
	// 要密码走 GET /api/sites/{id}/wordpress，那个是管理员专用。
	out := make([]Site, len(sites))
	copy(out, sites)
	for i := range out {
		out[i].WPAdmin, out[i].WPPass = "", ""
		// 台账说独立、池其实不在（搬过机器、恢复过备份、池被手工删过）：
		// 这个站跑的就是共享池，列表照台账发"独立运行"就是在撒谎，
		// 而用户正是拿这句话当"已经隔离安全"的依据。按盘上真实状态发。
		if out[i].Isolated == 1 && !siteIsolatedLive(out[i]) {
			out[i].Isolated = 0
		}
		// 直接在列表里给出能点开的地址：小白不用自己拼 IP 和端口
		out[i].AccessURL = accessURLFor(r, out[i].Domain, out[i].Port)
		// 中文域名在台账里是 xn-- 形态，给页面一份中文写法
		out[i].DomainCN = domainDisplay(out[i].Domain)
		// 顺带把证书状态带上，AI/脚本拿列表就能知道哪个站还没加锁
		out[i].CertState, out[i].CertText = siteCertState(&out[i])
		out[i].AdvText = siteAdvSummary(out[i].Adv)
		// 台账有、目录没了：这种站每点一次「网站文件」「备份」都只会撞到报错，
		// 页面上要能一眼看见，并且给"补一个空目录"的路。现场 stat，不落盘。
		out[i].DirMissing = siteDirMissing(out[i])
	}
	okJSON(w, paginate(r, out), "ok")
}

func apiSitesAdd(w http.ResponseWriter, r *http.Request) {
	createSite(w, r, jsonBody(r), "")
}

// maxPasteHTML 粘贴建站的上限 5MB。一般的整页网页几十到几百 KB，5MB 很够了；
// 再大基本是把图片转成 base64 塞进去，写进首页既慢又没法让浏览器缓存。
const maxPasteHTML = 5 << 20

// apiSitesPaste 把一整个网页的 HTML 整段粘进来，当场建站上线。
// 手上没有文件、也不会传文件的用户走这条路：粘 → 起个名 → 网址就有了。
func apiSitesPaste(w http.ResponseWriter, r *http.Request) {
	// 这个接口收的是一整页 HTML，比别的接口大得多，所以不能走 jsonBody：
	// jsonBody 只读 1MB，超了就被截断，解析出来是空的，用户只会看到
	// "还没粘内容"这种莫名其妙的话。这里单独放宽到 6MB（5MB 内容 + 表单其它字段的余量）。
	r.Body = http.MaxBytesReader(w, r.Body, maxPasteHTML+1<<20)
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		failJSON(w, fmt.Sprintf("内容没读全（最多 %d MB），或者格式不对。看看粘的是不是完整网页，太大的话拆小一点", maxPasteHTML>>20), 1)
		return
	}
	html := strings.TrimSpace(strVal(m, "html"))
	if html == "" {
		failJSON(w, "还没粘内容：把网页的 HTML 整段粘进那个大框里，再来一次", 1)
		return
	}
	if len(html) > maxPasteHTML {
		failJSON(w, fmt.Sprintf("粘的内容有 %d MB，超过上限 %d MB。图片别往里塞，用外链地址，或者单独传文件", len(html)>>20, maxPasteHTML>>20), 1)
		return
	}
	createSite(w, r, m, html)
}

// wrapPastedHTML 粘进来的可能是一整页（开头带 <!doctype html> 或 <html>），
// 也可能只是中间一段内容。整页就原样写；只有片段就套个壳，
// 否则中文会乱码、手机上也会被缩得很小。
func wrapPastedHTML(s string) string {
	l := strings.ToLower(s)
	if strings.Contains(l, "<html") || strings.Contains(l, "<!doctype") {
		return s
	}
	return "<!doctype html>\n<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n" +
		"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n" +
		"<title>网站</title>\n</head>\n<body>\n" + s + "\n</body>\n</html>\n"
}

// siteCreateMu 只串行化"建站"这一整套动作，不碰台账，也不挡别的请求。
//
// 为什么单拿一把锁：建站里最慢的是发布——写配置、nginx -t、reload，然后等
// 400ms 看日志和端口是不是真起来了（测试机实测这段 450ms 上下，其中 nginx -t
// 只有 7ms、reload 19ms，剩下全是这段等）。这些活一个字节的台账都不碰，
// 可它们以前被全局写锁罩着：**一个人建站，全站页面等半秒**。
// 现在只在两小段里拿全局锁（开头校验读一遍台账、最后记一条），中间用这把锁
// 保证"两个同名建站不会同时写同一份配置"。代价只是建站与建站之间排队。
//
// 锁顺序固定：先 siteCreateMu，再 storeMu。反过来就是死锁。
var siteCreateMu sync.Mutex

// siteDraft 是校验通过、还没落盘的一次建站。
type siteDraft struct {
	name, domain, root string
	port, php          int
	phpVer, remark     string
	owner              int
	// isolated=1 表示这个站要跑在自己的系统用户和自己的 php-fpm 池里。
	// 静态站（php=0）没意义，会被强制置 0——没有 PHP 代码可跑，隔离个空目录没用。
	isolated int
}

// createSite 建站的全流程：校验表单 → 落盘建目录 → 发布 nginx → 记台账。
// 建站和「粘贴网页建站」都走这里，免得两条路行为不一致。
// pasteHTML 非空时，把用户粘的网页写进首页，替掉默认那张"建好了"占位页。
func createSite(w http.ResponseWriter, r *http.Request, m map[string]any, pasteHTML string) {
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()

	d, ok := siteDraftFrom(w, r, m)
	if !ok {
		return
	}
	// 没域名 + 80 要抢 80 的默认位，先看位子是不是被别的配置占着。
	// 占了就当场说清是谁、能怎么办，别等到发布那一步才报"配置校验没通过"。
	if why := defaultSlotConflict(d.domain, d.port, d.name); why != "" {
		failJSON(w, why, 1)
		return
	}
	// 慢活（建目录、写配置、发布 nginx、等它真起来）全在全局锁外面做。
	if err := buildSite(d); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 粘的网页写首页：写不进去不能让整个站作废，台账照记，跟他说清去哪儿补。
	pasteErr := ""
	if pasteHTML != "" {
		idx := filepath.Join(d.root, "index.html")
		if werr := os.WriteFile(idx, []byte(wrapPastedHTML(pasteHTML)), 0o644); werr != nil {
			pasteErr = fmt.Sprintf("网站已经建好了，但网页内容没写进去（%v）。去「网站文件」重新放一次 index.html 就行", werr)
		} else {
			chownSiteFile(d.name, idx)
		}
	}
	storeMu.Lock()
	// 复核一次重名：上面校验是"读一遍台账"，到这儿中间隔了发布那 450ms，
	// 别的路（README 里那两条还在全局锁里的建站：一键 WordPress、新机向导）
	// 可能刚把同名站记进台账。撞上就如实说，别硬记成两个同名站。
	for _, site := range db.Sites {
		if strings.EqualFold(site.Name, d.name) {
			storeMu.Unlock()
			failJSON(w, "这个名字刚被别人用掉了，换一个再来（刚才那套配置已经撤回）", 1)
			return
		}
	}
	id := recordSite(d)
	db.save()
	db.logOp(sessionOf(r).Username, "新增站点", d.name)
	storeMu.Unlock()
	if pasteErr != "" {
		failJSON(w, pasteErr, 1)
		return
	}
	msg := "站点创建成功"
	if pasteHTML != "" {
		msg = "网站建好了，网页已经上线"
	}
	okJSON(w, map[string]any{
		"id":         id,
		"port":       d.port,
		"access_url": accessURLFor(r, d.domain, d.port),
	}, msg)
}

// siteDraftFrom 把表单校验成一份草稿。只读台账，所以整段拿读锁。
// 出错时自己写好回话并返回 false，调用方直接 return。
func siteDraftFrom(w http.ResponseWriter, r *http.Request, m map[string]any) (siteDraft, bool) {
	storeMu.RLock()
	defer storeMu.RUnlock()

	name := strings.TrimSpace(strVal(m, "name"))
	if name == "" {
		failJSON(w, "站点名称不能为空", 1)
		return siteDraft{}, false
	}
	if !safeToken(name) {
		failJSON(w, "站点名称不合法：仅允许字母、数字、点、横线、下划线，且不能含路径分隔符", 1)
		return siteDraft{}, false
	}
	// 名字就是目录名和配置文件名，下面这几类建出来只会让人一脸问号：
	//   .hidden  → 隐藏目录，ls 都看不见，用户以为文件丢了
	//   a..b     → 带连续点，后面各种路径校验容易误伤
	//   64 个 a  → 表格被撑得没法看，基本是误粘
	//   123456   → 跟端口号、站号混在一起，改站时改错
	if strings.HasPrefix(name, ".") {
		failJSON(w, "网站名别用点开头，建出来是个隐藏目录，在服务器上都看不见它。换个名字，比如 mysite", 1)
		return siteDraft{}, false
	}
	if strings.Contains(name, "..") {
		failJSON(w, "网站名里不能有连续的句点（..），中间隔一个就行，比如 my.site", 1)
		return siteDraft{}, false
	}
	// app- 是应用托管占的前缀：网站叫 app-shop、应用叫 shop，两边写的是同一个
	// 配置文件 sanyi-app-shop.conf，后建的会把先建的盖掉，其中一个当场打不开。
	if strings.HasPrefix(strings.ToLower(name), appConfPrefix) {
		failJSON(w, "网站名别用 app- 开头：那是应用托管占的前缀，两边会写进同一个配置文件，后建的会把先建的盖掉。换个名字，比如 "+strings.TrimPrefix(name, "app-")+"2026", 1)
		return siteDraft{}, false
	}
	if len([]rune(name)) > 32 {
		failJSON(w, "网站名太长了（最多 32 个字），短一点好记也好用，比如 company2026", 1)
		return siteDraft{}, false
	}
	allDigit := true
	for _, c := range name {
		if c < '0' || c > '9' {
			allDigit = false
			break
		}
	}
	if allDigit {
		failJSON(w, "网站名别全用数字，后面跟端口号、网站编号容易看串。加个字母，比如 web"+name, 1)
		return siteDraft{}, false
	}
	// 重名站点会共用同一个根目录和同一份 nginx 配置，后建的会覆盖先建的，
	// 删掉任意一个又会让另一个“看着在跑、其实没配置”——直接拒绝重名。
	// 大小写不算区别：Demo 和 demo 在界面上肉眼分不清，删错一次就够呛。
	for _, site := range db.Sites {
		if strings.EqualFold(site.Name, name) {
			if site.Name == name {
				failJSON(w, "这个网站名已经用过了，换一个（比如 myweb2）", 1)
			} else {
				failJSON(w, "已经有一个叫「"+site.Name+"」的网站了，大小写不一样也算重名，换一个吧", 1)
			}
			return siteDraft{}, false
		}
	}
	// 域名可以填中文（王强.中国），台账里统一存 ASCII 形态，nginx 和证书都只认这个。
	rawDomain := strings.TrimSpace(strVal(m, "domain"))
	domain := ""
	if rawDomain != "" {
		ascii, derr := domainToASCII(rawDomain)
		if derr != nil || !validDomain(ascii) {
			failJSON(w, "域名看着不太对："+rawDomain+"。只填域名本身（比如 example.com 或 王强.中国），别带 http:// 和斜杠", 1)
			return siteDraft{}, false
		}
		domain = ascii
	}
	// 两个站绑同一个域名：nginx 只认第一个匹配的 server，另一个站从此"看着在跑、其实不生效"，
	// 而且改了半天没反应，最难查。这里直接拦。
	if why := domainTaken(domain, 0); why != "" {
		failJSON(w, why, 1)
		return siteDraft{}, false
	}
	// 域名留空不再编一个假的 example.com：那会让站"看着建好了、拿 IP 却打不开"。
	// 空域名 = 用 IP 直接访问，由 80 默认位或独立端口接住。
	// root_path 若由前端传入，也做白名单清洗，防止越界
	if rp := strings.TrimSpace(strVal(m, "root_path")); rp != "" {
		if !strings.HasPrefix(rp, "/") || strings.Contains(rp, "..") || !underWebRoot(rp) {
			failJSON(w, "网站根目录不合法：必须落在站点根目录 "+NginxWebRoot+" 之内", 1)
			return siteDraft{}, false
		}
	}
	root := strVal(m, "root_path")
	if root == "" {
		root = NginxWebRoot
	}
	root = strings.TrimRight(root, "/") + "/" + name
	port := intFromAny(m["port"], 80)
	if port < 1 || port > 65535 {
		port = 80
	}
	// 没填域名的站靠端口区分。80 已经被另一个没域名的站占着，就自动挑个空闲端口，
	// 别让用户建完发现打不开。有域名的站照旧，多站可以共用 80。
	if domain == "" && port == 80 && !shouldBeDefault80(name) {
		port = pickFreeSitePort()
	}
	// 手填的端口先探一下。面板端口、SSH、数据库端口、被别的程序占着的端口，
	// 在这儿拦住，比让用户建完发现"打不开、面板还说成功了"强得多。
	if why := checkSitePortUsable(port); why != "" {
		failJSON(w, why, 1)
		return siteDraft{}, false
	}
	php := intFromAny(m["php_enabled"], 0)
	if php > 0 {
		php = 1
	}
	phpVer := strings.TrimSpace(strVal(m, "php_version"))
	if php == 1 {
		// 版本必填：开了 PHP 却不知道用哪个，站点要么白屏要么跑错版本
		if why := checkPHPVersionUsable(phpVer); why != "" {
			failJSON(w, why, 1)
			return siteDraft{}, false
		}
	} else {
		phpVer = ""
	}
	// 独立运行环境：表单勾了才算。老路径（一键 WordPress、新机向导）不传这个 key，
	// 一律走 0，行为跟以前完全一样——不能因为加了新功能把老流程悄悄变了样。
	isolated := intFromAny(m["isolated"], 0)
	if isolated > 0 && php == 1 {
		isolated = 1
	} else {
		isolated = 0
	}
	remark := strVal(m, "remark")

	owner := intFromAny(m["owner_id"], 0)
	if owner > 0 {
		if o := db.userByID(owner); o == nil {
			failJSON(w, "指定的站点归属人不存在，刷新页面看看", 1)
			return siteDraft{}, false
		}
	}
	if owner == 0 {
		if me := currentUser(r); me != nil {
			owner = me.ID
		}
	}
	// 按人限量：这个人的站数到顶了就先拦住，别等目录建完、nginx 发完才说不行。
	if why := quotaSiteRefusal(owner); why != "" {
		failJSON(w, why, 1)
		return siteDraft{}, false
	}
	// 运行身份撞名。站名里的点和下划线在算系统用户名时是一个东西：
	// my.site 和 my_site 都会变成 sw_my_site——两个站共用一个身份、一个池、
	// 一个 socket、一个私有临时目录。后果不是"隔离弱一点"：两站互相能读对方的
	// 文件，而且删掉其中一个，删站那套会把池和用户一起带走，另一个站当场 500，
	// 从界面看不出是名字撞的。超长站名截到 29 个字符之后也会这样撞。
	// 只在两边都要隔离时才拦：不隔离就没有这个身份，不必管。
	if isolated == 1 {
		key := sisoKey(name)
		for _, site := range db.Sites {
			if site.Name == name || site.Isolated != 1 {
				continue
			}
			if sisoKey(site.Name) == key {
				failJSON(w, "「"+site.Name+"」和「"+name+"」的运行身份算出来是同一个（"+sisoUserName(name)+"），"+
					"两个站会互相读到对方的文件，删一个还会把另一个带挂。换个名字，比如把点改成横线，或者换个词", 1)
				return siteDraft{}, false
			}
		}
	}

	return siteDraft{
		name: name, domain: domain, root: root, port: port,
		php: php, phpVer: phpVer, remark: remark, owner: owner, isolated: isolated,
	}, true
}

// buildSite 落盘建站：建目录、写配置、发布到系统 nginx。**不碰台账**，
// 所以调用方可以把它放在全局锁外面——这就是建站不再冻住全站的关键。
func buildSite(d siteDraft) (err error) {
	name, domain, root := d.name, d.domain, d.root
	port, php, phpVer := d.port, d.php, d.phpVer
	// 独立运行环境一旦装上，后面任何一步失败都得把它撤掉：
	// 池文件留在 /etc/php-fpm.d/ 里、专用账号留在系统里，而站没建成，
	// 用户既看不见也没入口去清，等于在机器上攒垃圾（而且那个 socket 一直没人用）。
	isolatedDone := false
	defer func() {
		if err != nil && isolatedDone {
			_ = sisoUninstall(name, phpVer)
		}
	}()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("建不了网站目录：%v", err)
	}
	// 目录交给 nginx/php 的运行用户：不然 PHP 站点连自己的上传目录、缓存目录都写不进去
	chownWeb(root)
	// 独立运行环境要在渲染配置之前建好：配置里写的 socket 得是它自己的那个。
	// 顺序要是反了，nginx 先挂上一个不存在的 socket，站点建完就是 502。
	if d.isolated == 1 {
		if err := sisoInstall(name, root, phpVer); err != nil {
			return fmt.Errorf("独立运行环境没建起来：%v", err)
		}
		// 目录属主改成这个站的专用用户。失败就把池撤掉：不能留个"池在、
		// 目录却还归 nginx"的状态，那种状态下 open_basedir 和属主全是错位的。
		if err := sisoOwnTree(root, name); err != nil {
			return err
		}
		isolatedDone = true
	}
	opts := nginxOpts{}
	if d.isolated == 1 {
		opts.Sock = sisoSockPath(name, phpVer)
	}
	conf, cerr := renderNginxConf(name, domain, root, port, php, phpVer, false, opts)
	if cerr != nil {
		return cerr
	}
	// 这个站要占 80 的默认位（没域名、端口 80）：兜底页必须先让位。
	// 新站还没进台账，ensureDefaultServer 判断不出来，所以这里显式处理，
	// 否则两份 default_server 会让 nginx -t 当场失败，整机所有站一起起不来。
	willDefault := strings.TrimSpace(domain) == "" && port == 80
	if willDefault {
		if err := yieldDefaultServer(); err != nil {
			return fmt.Errorf("准备站点默认位失败：%v", err)
		}
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), name+".conf")
	_ = os.WriteFile(localConf, []byte(conf), 0o644)
	idx := filepath.Join(root, "index.html")
	if _, err := os.Stat(idx); err != nil {
		_ = os.WriteFile(idx, []byte(defaultIndex(name, domain)), 0o644)
		chownSiteFile(d.name, idx)
	}
	if err := publishNginx(name, localConf); err != nil {
		// 发布失败：兜底恢复原样，别让机器停在"没人占默认位"的半吊子状态。
		// 这里要读台账（unboundSite80Name），所以拿读锁——但只在失败这条路上，
		// 正常建站不经过这里。
		if willDefault {
			storeMu.RLock()
			_, _ = ensureDefaultServer()
			storeMu.RUnlock()
		}
		return err
	}
	return nil
}

// recordSite 把建好的站记进台账。**调用方必须已持全局写锁**（db.next 和 append 都在改内存）。
func recordSite(d siteDraft) int {
	id := db.next("sites")
	db.Sites = append(db.Sites, Site{
		ID: id, Name: d.name, Domain: d.domain, RootPath: d.root,
		Port: d.port, PHPEnabled: d.php, PHPVersion: d.phpVer, Isolated: d.isolated,
		Status: 1, Remark: d.remark,
		OwnerID: d.owner, CreatedAt: now(),
	})
	return id
}

// publishSiteDraft 是"锁外发布 → 写锁复核记账"这一段，给不走 createSite 的建站口共用
// （常用软件页的一键 WordPress、新机向导）。**调用方必须先拿 siteCreateMu，
// 且不能持着全局写锁**——发布那 400~500ms 就是靠这个挪出锁外的，别又搬回去。
//
// recheck 在全局写锁里跑，读的是最新台账，返回非空字符串表示"这期间台账变了、不能记"，
// 那句话会原样回给用户。返回的第二个值非空就代表没建成（失败原因）。
//
// 发布成功但记账被拦下时，这里会把刚发出去的那份配置撤回：nginx 里不能留一份
// 台账不认识的站，那种站删不掉、也管不着。目录留着不删（里面可能已经有用户的东西）。
func publishSiteDraft(d siteDraft, logUser, logAction string, recheck func() string) (int, string) {
	if err := buildSite(d); err != nil {
		return 0, err.Error()
	}
	storeMu.Lock()
	why := ""
	if recheck != nil {
		why = recheck()
	}
	if why == "" {
		id := recordSite(d)
		db.save()
		if logAction != "" {
			db.logOp(logUser, logAction, d.name)
		}
		storeMu.Unlock()
		return id, ""
	}
	storeMu.Unlock()
	// 撞名/域名被抢：台账没记，配置得撤。撤回要 reload，放在锁外做。
	_ = unpublishNginx(d.name)
	_ = os.Remove(filepath.Join(nginxConfDir(), d.name+".conf"))
	// 这个站本来要占 80 的默认位（上面 buildSite 已经把兜底页让开了），
	// 现在站没记成，兜底得复位，不然 nginx 里一个默认站都没有。
	if strings.TrimSpace(d.domain) == "" && d.port == 80 {
		storeMu.RLock()
		_, _ = ensureDefaultServer()
		storeMu.RUnlock()
	}
	return 0, why + "（刚才发布的那份配置已经撤回）"
}

// domainTaken 检查这个域名是不是已经绑在别的站上。selfID 传 0 表示新建。
// 域名比对不分大小写：Nginx 里 a.com 和 A.com 是同一个。
func domainTaken(domain string, selfID int) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return ""
	}
	if ascii, err := domainToASCII(d); err == nil && ascii != "" {
		d = ascii
	}
	// 应用占的不是一个名字，是两个：app_host 生成的 server_name 是
	// "a.com www.a.com"，应用绑 a.com 就等于把 www.a.com 也占了。
	// 所以这里要按两个名字比，不能只比完全相等。
	// 真机复现过（2026-12-29）：先建应用绑 dup.example.com，再建站填同一个域名，
	// 站点照样建成功——两份 server 抢一个 server_name，nginx -t 还不报错，
	// 最后谁生效看配置顺序，另一个静默失效。应用那边是双向查的，这里漏了。
	names := []string{d}
	if strings.HasPrefix(d, "www.") {
		names = append(names, strings.TrimPrefix(d, "www."))
	} else {
		names = append(names, "www."+d)
	}
	for _, a := range db.Apps {
		ad := strings.ToLower(strings.TrimSpace(a.Domain))
		if ascii, err := domainToASCII(ad); err == nil && ascii != "" {
			ad = ascii
		}
		if ad == "" {
			continue
		}
		for _, n := range names {
			if ad == n {
				return "域名 " + domain + " 已经给应用「" + a.Name + "」用着了（应用会连 www 一起占）。同一个域名只能给一个地方用，不然两边互相抢，谁都打开不正常"
			}
		}
	}
	for _, site := range db.Sites {
		if site.ID == selfID {
			continue
		}
		// 两边都归一到 ASCII 再比：中文域名和它的 xn-- 写法算同一个，
		// 老备份里存的可能是中文，新填的可能是编码，不归一化就拦不住重复绑定。
		other := strings.ToLower(strings.TrimSpace(site.Domain))
		if ascii, err := domainToASCII(other); err == nil && ascii != "" {
			other = ascii
		}
		if other == d {
			return "域名 " + domain + " 已经绑在网站「" + site.Name + "」上了。同一个域名只能给一个站用，不然两个站互相抢，谁都打开不正常"
		}
	}
	return ""
}

// underWebRoot 判断给定目录是否在站点根目录之下（含根目录本身）。
// 站点根目录只能落在面板自己的网站目录里，避免以 root 身份往 /etc 等位置建目录、写首页。
func underWebRoot(p string) bool {
	base, err := filepath.Abs(NginxWebRoot)
	if err != nil {
		return false
	}
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	return withinDir(ap, base)
}

func nginxConfDir() string {
	return filepath.Join(DataDir, "nginx")
}

func apiSitesDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// 正在发布时删站：站点目录正被换名，删下去等于把新旧两版都拆了
	if aiRejectIfBusy(w, id) {
		return
	}
	// 第一段：读锁里只把要删的站抄出来，不动台账。
	storeMu.RLock()
	var site Site
	found := false
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			site, found = db.Sites[i], true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		failJSON(w, "站点不存在", 1)
		return
	}
	// 摘配置这一段最慢：nginx -t + reload + 故意等 400ms 确认真生效
	// （测试机实测整条删站占锁 435ms，其中 400ms 就是这口等待，一个字节台账都不碰）。
	// 所以放在全局锁外面，并且和"建站"排同一队——两边都在改 nginx 配置，
	// 同时 reload 会互相踩（谁先谁后都行，串起来就行）。
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()
	if err := unpublishNginx(site.Name); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 本地那份配置直接删，不进回收站。
	// 回收站只收站点根目录里的东西（还原也只认站点目录内），
	// 配置放进去永远还不回来，只是给用户堆一堆点不动的"还原"。
	// 配置本来就是可以随时重新生成的东西，值得留的只有用户的文件。
	confPath := filepath.Join(nginxConfDir(), site.Name+".conf")
	_ = os.Remove(confPath)

	// 第二段：写锁里做剩下所有改内存的活——目录挪回收站、台账删除、令牌吊销、记账。
	// 这一段只有文件改名和内存操作，没有外部命令。
	storeMu.Lock()
	idx := -1
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		// 摘配置那半秒里，别的窗口或另一台机器已经把这个站删了。
		// 配置这会儿确实摘掉了，如实说"不存在"，不假装成功也不硬写一条删除记录。
		storeMu.Unlock()
		failJSON(w, "站点不存在", 1)
		return
	}
	// 用台账里最新那份（这半秒里端口/域名/目录可能被人改过）
	site = db.Sites[idx]
	var trouble []string
	if site.RootPath != "" {
		if _, err := os.Lstat(site.RootPath); err == nil {
			// 目录挪失败不阻断台账删除，但必须说清楚，不能骗用户说进了回收站
			if it, terr := moveToTrash(site.RootPath); terr != nil {
				trouble = append(trouble, "网站目录没挪进回收站（"+terr.Error()+"），文件还在 "+site.RootPath+" 原地")
				db.logOp(sessionOf(r).Username, "站点目录未进回收站", site.RootPath)
			} else if it != nil {
				// 站点自己的设置也跟着存一份：还原的时候才能把站建回来，
				// 不然用户点了"恢复"只有一堆文件，站还得自己重建。
				markTrashSite(it.ID, site)
			}
		}
	}
	// AI 发布留下的旧版备份（.sanyi-rb-*）也要跟着收走：站点都没了，
	// 这些目录既没入口可见，也没入口可删，留着就是白占磁盘。
	aiBackups := aiPurgeSiteArtifacts(site)
	if aiBackups > 0 {
		db.logOp(sessionOf(r).Username, "清理AI发布旧版备份", "随站点删除清掉 "+itoa(aiBackups)+" 份")
	}
	// 站名底下可能挂着库（装 WordPress 时建的）。库里的数据是网站的内容，
	// 不能跟着站一起删，但也不能一声不响地留着——用户删完站以为干净了，
	// 过阵子磁盘满了、库里一堆没主的库，都不知道从哪儿来的。这里把名字点出来。
	var orphanDBs []string
	for i := range db.Dbs {
		if db.Dbs[i].SiteName == site.Name {
			orphanDBs = append(orphanDBs, db.Dbs[i].Name)
		}
	}
	db.Sites = append(db.Sites[:idx], db.Sites[idx+1:]...)
	// 绑定到这个站的令牌一并吊销：站点都没了，令牌留着只会是一串用不了的死令牌
	revoked := revokeTokensForSite(id)
	db.save()
	db.logOp(sessionOf(r).Username, "删除站点", itoa(id))
	storeMu.Unlock()

	// 独立运行环境（专用系统用户 + 自己的 php-fpm 池）跟着站一起撤。
	// 站都没了，池还指着已经不存在的目录，php-fpm 那边会一直报错。
	// 这一步要 reload php-fpm（秒级），所以放在全局锁外面，不能占着锁做。
	if site.Isolated == 1 {
		if uerr := sisoUninstall(site.Name, site.PHPVersion); uerr != nil {
			trouble = append(trouble, "独立运行环境没撤干净（"+uerr.Error()+"）")
		}
	}

	// 删掉的可能是占 80 默认位的无域名站：兜底页要跟着复位，
	// 否则 80 上没人接，IP 访问会串到别人的站。
	// 它自己会发一次配置 + reload（又是那 400ms），所以挪到锁外；
	// 只有"删的真是那张占 80 的无域名站"才需要，别的站删了不影响默认位。
	if sitePortOf(site) == 80 && strings.TrimSpace(site.Domain) == "" && site.Status == 1 {
		storeMu.RLock()
		_, _ = ensureDefaultServer()
		storeMu.RUnlock()
	}
	if revoked > 0 {
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "自动停用站点钥匙", "随站点删除停用 "+itoa(revoked)+" 串")
		db.save()
		storeMu.Unlock()
	}
	if len(trouble) > 0 {
		okJSON(w, nil, "站点已经从面板删掉了，但"+strings.Join(trouble, "；")+"。想彻底删干净，进去手工删一下"+dbOrphanNote(orphanDBs))
		return
	}
	msg := "站点已删除，文件在回收站里"
	if aiBackups > 0 {
		msg += "（AI 发布留的 " + itoa(aiBackups) + " 份旧版备份也一并清了）"
	}
	okJSON(w, nil, msg+dbOrphanNote(orphanDBs))
}

// apiSitesToggle 启停站点。以前整段在全局写锁里：发布/摘配置、nginx -t、reload、
// 再等 400ms 验真——停一个站，全站页面跟着等半秒。
// 现在照建站删站那套拆：读锁抄一份 → 锁外动 nginx → 写锁复核后落账。
func apiSitesToggle(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		failJSON(w, "客户账号只能看，不能停用或启用网站", 1)
		return
	}
	id := pathID(r, "id")

	// 第一段：读锁里找到这个站、核一遍权限，台账一个字都不动
	storeMu.RLock()
	orig := Site{}
	found := false
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			orig = db.Sites[i]
			found = true
			break
		}
	}
	allowed := found && canTouchSite(r, &orig)
	storeMu.RUnlock()
	if !found {
		failJSON(w, "站点不存在", 1)
		return
	}
	if !allowed {
		failJSON(w, "这个站点不属于你，不能操作", 1)
		return
	}
	enable := orig.Status == 0

	// 第二段：锁外动 nginx（和建站、删站、改站排同一队，免得同时 reload 互相踩）
	siteCreateMu.Lock()
	var perr error
	if enable {
		// 这个站要占 80 默认位的话，兜底得先让位，否则两个 default_server 打架
		if strings.TrimSpace(orig.Domain) == "" && sitePortOf(orig) == 80 && shouldBeDefault80(orig.Name) {
			perr = yieldDefaultServer()
		}
		if perr == nil {
			perr = publishNginx(orig.Name, filepath.Join(nginxConfDir(), orig.Name+".conf"))
		}
	} else {
		perr = unpublishNginx(orig.Name)
	}
	if perr != nil {
		siteCreateMu.Unlock()
		failJSON(w, perr.Error(), 1)
		return
	}

	// 第三段：写锁里复核「这半秒没人动过这个站」，再改状态
	storeMu.Lock()
	idx := -1
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		storeMu.Unlock()
		siteCreateMu.Unlock()
		failJSON(w, "这个站刚才被删掉了，状态没改成", codeStateConflict)
		return
	}
	if db.Sites[idx] != orig {
		cur := db.Sites[idx]
		storeMu.Unlock()
		siteCreateMu.Unlock()
		// 这半秒里别人改过它：nginx 现在跑的是我刚发的那份，跟台账对不上。
		// 按台账现状重发一遍，守住「配置跟台账一致」这条底线，再如实说没改成。
		_ = republishSiteConf(cur)
		failJSON(w, "这个站刚才在别处被改过，状态没改成。刷新看看现在的样子，再点一次", codeStateConflict)
		return
	}
	if enable {
		db.Sites[idx].Status = 1
	} else {
		db.Sites[idx].Status = 0
	}
	status := db.Sites[idx].Status
	verb := "停用"
	if enable {
		verb = "启用"
	}
	db.save()
	db.logOp(sessionOf(r).Username, "启停站点", orig.Name+" → "+verb)
	storeMu.Unlock()
	siteCreateMu.Unlock()

	// 默认位可能换人了（停掉的是原来占 80 的无域名站，或刚启用的要占），对一遍兜底页
	storeMu.RLock()
	_, derr := ensureDefaultServer()
	storeMu.RUnlock()
	if derr != nil {
		failJSON(w, "站点状态已改，但兜底页更新失败："+derr.Error(), 1)
		return
	}
	okJSON(w, map[string]any{"status": status}, "操作成功")
}

// apiWordPressDeploy 给已有站点一键装 WordPress：建库 -> 开 PHP -> 部署，全程自动。
// wpJob 一次装 WordPress 的进度。
// 放内存：进程重启任务就没了，页面显示"没在装"，用户重来一次即可
// （已经装好的站会被"已装过"拦住，不会重复覆盖）。
type wpJob struct {
	Running bool
	Done    bool
	Err     string
}

var (
	wpJobMu sync.Mutex
	wpJobs  = map[int]*wpJob{}
)

func wpJobGet(id int) wpJob {
	wpJobMu.Lock()
	defer wpJobMu.Unlock()
	if j, ok := wpJobs[id]; ok {
		return *j
	}
	return wpJob{}
}

func wpJobSet(id int, f func(*wpJob)) {
	wpJobMu.Lock()
	defer wpJobMu.Unlock()
	j, ok := wpJobs[id]
	if !ok {
		j = &wpJob{}
		wpJobs[id] = j
	}
	f(j)
}

// apiWordPressDeploy 只负责"开工"，真正干活放后台。
// 为什么不能同步等：装一次要下 wp-cli、补 PHP 包、下 WordPress 中文版、跑安装，
// 一两分钟的机器上常常 5 分钟往上。同步等的话页面早超时了——活干完了，
// 用户却看到"失败"，连后台密码都拿不到（密码只在那次响应里给一次）。
func apiWordPressDeploy(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// WP 部署会往站点目录里灌几千个文件，跟 AI 整站替换撞上就是一团乱
	if aiRejectIfBusy(w, id) {
		return
	}
	var name, domain, root string
	installed := false
	found := false
	// 注意：storeGuard 已经按请求方法给这一整个请求加了全局锁（POST 写锁），
	// handler 里绝不能再拿 storeMu——同一把不可重入的锁再拿一次就是当场自锁，
	// 全站跟着卡死（只有重启能救）。这里直接读台账即可。
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			name, domain = db.Sites[i].Name, db.Sites[i].Domain
			root = siteDocRoot(db.Sites[i])
			found = true
		}
	}
	for _, d := range db.Dbs {
		if d.SiteName == name {
			installed = true
		}
	}
	if !found {
		failJSON(w, "站点不存在，先建一个网站", 1)
		return
	}
	// 光"台账里有这个站名的库"不算装过：装到一半面板被重启、被更新、机器被
	// 重启，库已经建好、文件还没下来，这种情况照样拦住就变成死局——用户点一次
	// 说"已经装过"，站里却是空的，还没地方能恢复。库里真装着 WordPress 的
	// 标志是站点根下有 wp-config.php，以它为准。
	if installed && siteHasWPConfig(root) {
		failJSON(w, "这个站已经装过 WordPress 了，别重复装", 1)
		return
	}
	// 这个站里已经有别人的首页了：装 WordPress 会把首页顶掉，
	// 用户看到的就是"装完之后我原来的网站没了"。当场拦住，别事后解释。
	if fn := siteOwnHomepage(root); fn != "" {
		failJSON(w, "这个站的根目录里已经有一份自己的首页（"+fn+"）。WordPress 装进同一个目录会把它顶掉，原来的网页就打不开了。"+
			"想留着原来那份网页，就新建一个站专门装 WordPress；确实不要它了，先去「网站文件」把它删掉再来", 1)
		return
	}
	if j := wpJobGet(id); j.Running {
		failJSON(w, "正在装，别急。装完页面会自己弹出来告诉你账号密码", 1)
		return
	}
	// 用哪个库：0 = 本机自动建一个；>0 = 用登记过的外部库，库和账号都在那台机器上
	extDBID := 0
	if m := jsonBody(r); m != nil {
		extDBID = intFromAny(m["db_id"], 0)
	}
	if extDBID > 0 {
		var ext *Database
		for i := range db.Dbs {
			if db.Dbs[i].ID == extDBID && db.Dbs[i].External {
				ext = &db.Dbs[i]
				break
			}
		}
		if ext == nil {
			failJSON(w, "选的那个外部数据库不在台账里了，刷新页面重新选", 1)
			return
		}
		// 一个库只能伺候一个站：两个 WordPress 挤同一个库，表名一样，
		// 后装的会把先装的整站数据冲掉，这种"装完了"比没装更可怕。
		for _, other := range db.Sites {
			if other.Name == ext.SiteName && other.Name != name {
				failJSON(w, "这个外部库已经在给网站「"+other.Name+"」用了。一个库只能装一个网站，换个库或者新建一个", 1)
				return
			}
		}
	}
	wpJobSet(id, func(j *wpJob) { *j = wpJob{Running: true} })
	user := sessionOf(r).Username
	// 哪怕部署中途 panic，也保证 wpJob 复位、不卡死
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
		err = doWPDeploy(id, name, domain, user, extDBID)
	})
	okJSON(w, map[string]any{"started": true},
		"开始装了，别关面板。装完会自己弹出来告诉你后台账号密码")
}

// doWPDeploy 真正的安装流程，跑在后台协程里。
func doWPDeploy(id int, name, domain, user string, extDBID int) error {
	// 1) 拿库：本机就建一个，外部就连一下用现成的
	var rec *Database
	var err error
	if extDBID > 0 {
		var ext *Database
		storeMu.RLock()
		for i := range db.Dbs {
			if db.Dbs[i].ID == extDBID && db.Dbs[i].External {
				cp := db.Dbs[i]
				ext = &cp
				break
			}
		}
		storeMu.RUnlock()
		if ext == nil {
			return fmt.Errorf("选的外部数据库不见了，刷新页面重新选")
		}
		// 连一下再动手：装到一半才发现连不上，留下的是"半个站"，用户得自己收拾
		if err := pingExternalDB(*ext); err != nil {
			db.logOp(user, "装WordPress失败", name)
			return fmt.Errorf("外部数据库连不上：%s", err)
		}
		rec = ext
	} else {
		storeMu.RLock()
		prev := dbBySiteName(name)
		storeMu.RUnlock()
		if prev != nil {
			// 上次装到一半停了：库已经建好、文件没下来。接着用这个库，不再新建
			// 一条台账记录——不然同一个站会有两条库记录，删站时带走一条、留一条僵尸。
			rec = prev
		} else {
			rec, err = provisionDatabase(name)
			if err != nil {
				db.logOp(user, "装WordPress失败", name)
				return err
			}
		}
	}
	// 2) 打开 PHP 并重写 nginx 配置
	// 探测 PHP 版本要跑外部命令（最多几秒），先在锁外算好——持着全局写锁跑命令，
	// 这几秒里面板所有页面都得陪着转圈。
	needDetect := false
	storeMu.RLock()
	for i := range db.Sites {
		if db.Sites[i].ID == id && strings.TrimSpace(db.Sites[i].PHPVersion) == "" {
			needDetect = true
			break
		}
	}
	storeMu.RUnlock()
	detected := ""
	if needDetect {
		detected = firstRunningPHPVersion()
	}

	phpVer := ""
	storeMu.Lock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			db.Sites[i].PHPEnabled = 1
			if strings.TrimSpace(db.Sites[i].PHPVersion) == "" {
				db.Sites[i].PHPVersion = detected
			}
			phpVer = db.Sites[i].PHPVersion
			break
		}
	}
	db.save()
	storeMu.Unlock()
	if phpVer == "" {
		return fmt.Errorf("本机没有在跑的 PHP-FPM。先去「常用软件」装 PHP，或者启动 php-fpm 再来")
	}
	docRoot, port := "", 0
	wpPort := 80
	wpSock := ""
	storeMu.RLock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			docRoot, port = siteDocRoot(db.Sites[i]), db.Sites[i].Port
			wpPort = sitePortOf(db.Sites[i])
			// 这个站可能建的时候勾了独立运行环境，那就还得用它自己的 socket，
			// 不能因为装个 WordPress 就把它悄悄退回共享池
			wpSock = sitePHPSock(db.Sites[i])
			break
		}
	}
	storeMu.RUnlock()
	conf, cerr := renderNginxConf(name, domain, docRoot, port, 1, phpVer, forceHTTPSForSite(name), nginxOpts{PreferWWW: preferWWWForSite(name), Sock: wpSock})
	if cerr != nil {
		return cerr
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), name+".conf")
	_ = os.WriteFile(localConf, []byte(conf), 0o644)
	if err := publishNginx(name, localConf); err != nil {
		return err
	}
	// 3) 生成后台账号
	//    WordPress 要把自己的地址记进库里（--url），这个地址必须跟用户真正访问的一模一样。
	//    没域名时用 IP；端口不是 80 就必须带上——不带的话 WP 会把访客跳到 80 上，
	//    而 80 上很可能是别的站，用户看到别人的网站，只会以为"装错了"。
	//    邮箱用不带端口的主机名，`admin@1.2.3.4:8081` 不是合法邮箱。
	//    协议也得跟着站点走：这个站已经开了「只让 https」或者签上了证书，
	//    库里就得记 https 地址，记成 http 的话装完一打开就被甩回 http，后台连不上。
	siteAddr, mailHost := wpSiteAddr(domain, wpPort)
	siteURL := wpInstallTargetURL(id, siteAddr)
	wpAdmin := "sanyi"
	wpPass := randomPassword(18)
	opts := WordPressOptions{
		SiteName: name, SiteRoot: docRoot, SiteDomain: siteAddr, SiteURL: siteURL, DB: rec,
		Title:      name + " 的博客",
		AdminUser:  wpAdmin,
		AdminPass:  wpPass,
		AdminEmail: "admin@" + mailHost,
	}
	// 外部库要连 host:port；本机库留空，按原来的 127.0.0.1 走
	if rec.External {
		opts.DBHost = dbAddrOf(*rec)
	}
	if err := deployWordPress(opts); err != nil {
		db.logOp(user, "装WordPress失败", name)
		return err
	}
	// 4) 账号密码写进台账：请求可能早断了，密码只在响应里给一次太脆。
	//    列表接口不带这两个字段，要看密码得单独请求这个站。
	storeMu.Lock()
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			db.Sites[i].WPAdmin = wpAdmin
			db.Sites[i].WPPass = wpPass
			break
		}
	}
	db.save()
	storeMu.Unlock()
	// 外部库要标上归属：一个库只伺候一个站，列表里也得看得出它给谁用
	if rec.External {
		storeMu.Lock()
		for i := range db.Dbs {
			if db.Dbs[i].ID == rec.ID {
				db.Dbs[i].SiteName = name
				break
			}
		}
		db.save()
		storeMu.Unlock()
	}
	db.logOp(user, "装WordPress", name)
	return nil
}

// apiWordPressStatus 查装的进度，装完顺手把后台账号密码给出来。
func apiWordPressStatus(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	j := wpJobGet(id)
	var admin, pass string
	found := false
	// GET 走到这里时 storeGuard 已经持有全局读锁，这里再拿一次会出现
	// "持着读锁等读锁"（有写请求排队时直接卡死），所以直接读。
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			found = true
			admin, pass = db.Sites[i].WPAdmin, db.Sites[i].WPPass
			break
		}
	}
	if !found {
		failJSON(w, "站点不存在", 1)
		return
	}
	out := map[string]any{
		"running":   j.Running,
		"done":      j.Done,
		"error":     j.Err,
		"login_url": "/wp-admin",
	}
	if admin != "" {
		out["installed"] = true
		out["wp_admin"] = admin
		out["wp_password"] = pass
	}
	okJSON(w, out, "")
}

func apiSitesUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// 改域名/目录会重写 nginx 配置，跟发布同时进行会指到半天吊的目录
	if aiRejectIfBusy(w, id) {
		return
	}
	m := jsonBody(r)
	// 第一段：读锁里把表单套到「一份副本」上。台账此时一个字都没动——
	// 中途任何一步不合法都直接回话，不存在「改了一半要往回倒」这回事。
	next, orig, ok := siteEditForm(w, r, id, m)
	if !ok {
		return
	}
	// 只动台账字段（备注、归属人、到期日）时不去碰 nginx：改个备注没必要重载，
	// 更不能因为 nginx 那边一时出错，连备注都存不进去。
	needPublish := next.Domain != orig.Domain ||
		sitePortOf(next) != sitePortOf(orig) ||
		siteDocRoot(next) != siteDocRoot(orig) ||
		next.PHPEnabled != orig.PHPEnabled ||
		next.PHPVersion != orig.PHPVersion ||
		next.Isolated != orig.Isolated ||
		next.ForceHTTPS != orig.ForceHTTPS ||
		next.PreferWWW != orig.PreferWWW ||
		next.Adv != orig.Adv ||
		next.Status != orig.Status
	// 第二段：发布 nginx 放在全局写锁外面——nginx -t、reload、再故意等 400ms 验真，
	// 以前整段占着写锁，一个人改站全站页面等半秒。和建站、删站排同一队，
	// 免得两边同时 reload 互相踩。
	siteCreateMu.Lock()
	// 独立运行的站换了 PHP 版本、或者把 PHP 关掉，它那套专用身份要跟着走：
	// 池文件按版本分目录放，不搬的话配置会指到一个没人听的 socket（502）；
	// 关掉 PHP 还留着池和账号，等于在机器上攒垃圾，还占着容量账里的进程份额。
	isoNote := ""
	// 换版本时池已经搬到新版本上了。万一下面发布配置失败、这次改动不落账，
	// 台账和配置还指着旧版本的 socket——那个 socket 已经没了，站点会当场 502。
	// 所以记一下"从哪个版本搬过来的"，发布失败时原路搬回去。
	reboundFrom := ""
	if next.Isolated == 1 && next.PHPEnabled == 1 {
		// 判"盘上池文件在不在"，不判"台账变没变"。逐个状态打补丁漏得太容易：
		// 关一次 PHP 再打开、从共用身份改过来、换过版本、搬过机器、手工删过池，
		// 每一种都会走到"池不在"这个同一个事实上。这里建不起来就拒绝落账，
		// 绝不留"台账说独立、机器上还共用"的状态——那种站看着安全，其实没有。
		if !sisoInstalled(next.Name) {
			if ierr := sisoInstall(next.Name, siteDocRoot(next), next.PHPVersion); ierr != nil {
				siteCreateMu.Unlock()
				failJSON(w, "这个站要跑在自己的身份上，专用环境没建起来："+
					firstLine(ierr.Error())+"。站点还是共用身份在跑，这次改动没落账", 1)
				return
			}
			if oerr := sisoOwnTree(siteDocRoot(next), next.Name); oerr != nil {
				isoNote = "专用身份建好了，但有文件的属主没交过去（" + firstLine(oerr.Error()) +
					"），站可能报 403；再保存一次会重试"
			}
		} else if next.PHPVersion != orig.PHPVersion {
			// 池在旧版本的目录里：不搬的话配置会指到一个没人听的 socket（502）
			if rerr := sisoRebind(next.Name, siteDocRoot(next), orig.PHPVersion, next.PHPVersion); rerr != nil {
				siteCreateMu.Unlock()
				failJSON(w, "换 PHP 版本要把这个站独立运行的那套一起换过去，没换成："+
					firstLine(rerr.Error())+"。站点还在原来的版本上跑，这次改动没落账", 1)
				return
			}
			reboundFrom = orig.PHPVersion
		}
	} else if orig.Isolated == 1 && orig.PHPEnabled == 1 {
		// 不再跑独立身份（关了 PHP，或取消了那个勾）：池和专用账号跟着撤，
		// 目录交回给网站用户。留着就是攒垃圾，还占着容量账里的进程份额。
		if derr := sisoDropPool(next.Name, orig.PHPVersion, siteDocRoot(next)); derr != nil {
			isoNote = "独立运行那套没撤干净（" + firstLine(derr.Error()) + "），下次打开这个站再保存一次会重试"
		}
	}
	if needPublish {
		if !publishSiteEdit(w, next) {
			// 配置没发出去，台账也不会落账（还写着旧版本）。池却已经在新版本上了，
			// 旧版本的 socket 已经不存在——不搬回去，这个站的下一个请求就是 502。
			rebindBackOnPublishFail(next, reboundFrom, sessionOf(r).Username)
			siteCreateMu.Unlock()
			return
		}
	}
	// 第三段：写锁里复核「这半秒没人动过这个站」，再落账。
	storeMu.Lock()
	idx := -1
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		storeMu.Unlock()
		siteCreateMu.Unlock()
		failJSON(w, "这个站刚才被删掉了，这次改动没落账", codeStateConflict)
		return
	}
	if db.Sites[idx] != orig {
		cur := db.Sites[idx]
		storeMu.Unlock()
		siteCreateMu.Unlock()
		// 这半秒里别人也改过它：nginx 现在跑的可能是我刚发的那份，跟台账对不上。
		// 按台账现状重发一遍，把「配置跟台账一致」这条底线守住，再如实告诉用户没落账。
		if needPublish {
			_ = republishSiteConf(cur)
		}
		failJSON(w, "这个站刚才在别处被改过，这次改动没落账。刷新看看现在的样子，再改一次", codeStateConflict)
		return
	}
	db.Sites[idx] = next
	db.save()
	db.logOp(sessionOf(r).Username, "更新站点", itoa(id))
	storeMu.Unlock()
	siteCreateMu.Unlock()

	// 80 兜底页：只有「这个站占着或腾出 80 默认位」才需要复位（那次会自己发配置 + reload）。
	if unbound80Site(orig) || unbound80Site(next) {
		storeMu.RLock()
		_, _ = ensureDefaultServer()
		storeMu.RUnlock()
	}
	// 域名/端口/https/归一这四个一变，WordPress 库里记的地址就过期了。
	// 不改的话，访客打开域名会被 WordPress 301 甩回老地址，证书和归一看着都白做了。
	// 这一步要连库，慢——以前就在全局锁里做，也一并挪出来了。
	addrChanged := next.Domain != orig.Domain ||
		sitePortOf(next) != sitePortOf(orig) ||
		next.ForceHTTPS != orig.ForceHTTPS ||
		next.PreferWWW != orig.PreferWWW
	addrNote := ""
	if addrChanged {
		_, addrNote = syncWordPressForSite(next)
	}
	withNote := func(msg string) string {
		if isoNote != "" {
			msg += "。" + isoNote
		}
		if addrNote == "" {
			return msg
		}
		return msg + "。" + addrNote
	}
	oldDomain := strings.TrimSpace(orig.Domain)
	oldPort := sitePortOf(orig)
	// 解绑域名这种事得说清楚"现在怎么打开"，不然用户以为把站改坏了
	if oldDomain != "" && strings.TrimSpace(next.Domain) == "" {
		now := sitePortOf(next)
		switch {
		case now != 80 && now != oldPort:
			okJSON(w, nil, withNote("域名已解绑。80 端口已经被别的网站占着，这个站自动换到 "+itoa(now)+" 了，用 IP:"+itoa(now)+" 打开"))
		case now == 80:
			okJSON(w, nil, withNote("域名已解绑，这个站现在用服务器 IP 直接打开"))
		default:
			okJSON(w, nil, withNote("域名已解绑，这个站现在用 IP:"+itoa(now)+" 打开"))
		}
		return
	}
	okJSON(w, nil, withNote("站点已更新"))
}

// siteEditForm 把表单套到这个站点的副本上，返回（草稿, 原件）。
// 只读台账：整段拿读锁，改的全是栈上的副本，读锁里一个字都不写。
// 出错时自己写好回话并返回 false，调用方直接 return。
func siteEditForm(w http.ResponseWriter, r *http.Request, id int, m map[string]any) (Site, Site, bool) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	idx := -1
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "更新失败", 1)
		return Site{}, Site{}, false
	}
	orig := db.Sites[idx]
	next := orig
	s := &next
	// 改的全是 next 这份副本——发布失败也不用往回倒内存。
	// 下面这几个"原值"用来判断用户到底改了什么。
	oldDomain := strings.TrimSpace(orig.Domain)
	oldPort := sitePortOf(orig)
	// 域名留空 = 取消绑定，改回用 IP 打开。以前只在"非空才写"，
	// 用户把域名删干净保存，域名又冒出来了（跟备注那个坑一模一样）。
	if _, ok := m["domain"]; ok {
		raw := strings.TrimSpace(strVal(m, "domain"))
		if raw == "" {
			s.Domain = ""
		} else {
			// 中文域名先转成 ASCII 再比、再存：这样「王强.中国」和之后
			// 有人填的 xn--41t256b.xn--fiqs8s 会被认成同一个，不会重复绑定。
			ascii, derr := domainToASCII(raw)
			if derr != nil || !validDomain(ascii) {
				failJSON(w, "域名看着不太对："+raw+"。只填域名本身，别带 http:// 和斜杠", 1)
				return Site{}, Site{}, false
			}
			if why := domainTaken(ascii, s.ID); why != "" {
				failJSON(w, why, 1)
				return Site{}, Site{}, false
			}
			s.Domain = ascii
		}
	}
	if v := strings.TrimSpace(strVal(m, "root_path")); v != "" {
		if !strings.HasPrefix(v, "/") || strings.Contains(v, "..") || !underWebRoot(v) {
			failJSON(w, "网站根目录不合法：必须落在站点根目录 "+NginxWebRoot+" 之内", 1)
			return Site{}, Site{}, false
		}
		// 目录跟网站名、配置文件名是一套的。允许改会让站点指到一个空目录，
		// 页面立刻白屏，而面板不会帮你搬文件——所以这里只接受原值。
		if v != s.RootPath {
			failJSON(w, "网站建好以后目录不能改。要换目录请删了重建", 1)
			return Site{}, Site{}, false
		}
		s.RootPath = v
	}
	// 备注允许清空：以前用「非空才写」，用户删掉备注保存后备注又冒出来。
	if _, ok := m["remark"]; ok {
		s.Remark = strings.TrimSpace(strVal(m, "remark"))
	}
	if v, ok := m["port"]; ok {
		p := intFromAny(v, s.Port)
		if p < 1 || p > 65535 {
			failJSON(w, "端口要在 1~65535 之间", 1)
			return Site{}, Site{}, false
		}
		// 换端口前先探一下：面板自己占的、SSH、数据库、别人占着的，当场拦住。
		// 端口没变就不探——它本来就在监听，探了会把自己当成"占用者"。
		if p != oldPort {
			if why := checkSitePortUsable(p); why != "" {
				failJSON(w, why, 1)
				return Site{}, Site{}, false
			}
		}
		s.Port = p
	}
	if v, ok := m["php_enabled"]; ok {
		s.PHPEnabled = intFromAny(v, 0)
		if s.PHPEnabled > 1 {
			s.PHPEnabled = 1
		}
		if s.PHPEnabled == 0 {
			s.PHPVersion = ""
		}
	}
	if _, ok := m["php_version"]; ok {
		ver := strings.TrimSpace(strVal(m, "php_version"))
		if ver != "" {
			if why := checkPHPVersionUsable(ver); why != "" {
				failJSON(w, why, 1)
				return Site{}, Site{}, false
			}
			s.PHPVersion = ver
		}
	}
	// 开 PHP 的站必须有版本，改站时发现空值立刻拦，别等 reload 后白屏
	if s.PHPEnabled == 1 && s.PHPVersion == "" {
		failJSON(w, "这个站点开着 PHP 但没定版本，先挑一个 PHP 版本", 1)
		return Site{}, Site{}, false
	}
	// 独立运行身份建好之后也得能改：以前这一段只认识 php_enabled，用户把「独立」
	// 关掉再打开，面板嘴上说改了，机器上什么都没动（台账里那个 1 从头到尾没变过）。
	// 跟建站同一条规矩：只有开 PHP 的站才有意义。
	if v, ok := m["isolated"]; ok {
		want := intFromAny(v, 0)
		if want > 0 && s.PHPEnabled == 1 {
			s.Isolated = 1
		} else {
			s.Isolated = 0
		}
	}
	// 关了 PHP 也只撤池，勾选本身留着：用户关一下 PHP 再打开，不该把这个站的
	// 隔离设置顺手丢掉。池要不要撤由后面按"现在跑不跑 PHP"决定。
	if v, ok := m["force_https"]; ok {
		want := intFromAny(v, s.ForceHTTPS)
		if want > 1 {
			want = 1
		}
		// 没证书就开「只让 https 访问」等于把站关掉一大半：80 一跳过去，
		// 浏览器先甩一串安全警告。宁可现在拦住，也别让用户点完自己猜。
		if want == 1 {
			if strings.TrimSpace(s.Domain) == "" {
				failJSON(w, "这个站还没绑域名，https 只能按域名签证书。先去绑个域名，再回来打开这个开关", 1)
				return Site{}, Site{}, false
			}
			if cp, kp := siteCertFor(s.Domain); cp == "" || kp == "" {
				failJSON(w, "这个站还没有能用的 https 证书。先去「安全证书」给它申请一张，再回来打开这个开关", 1)
				return Site{}, Site{}, false
			}
		}
		s.ForceHTTPS = want
	}
	// 地址归一：0 不归一 / 1 www 当主 / 2 裸域当主。
	// 开之前先看有没有能覆盖两个名字的证书——只覆盖一个名字就开，
	// 跳过去浏览器报不安全，比不开还糟。
	if v, ok := m["prefer_www"]; ok {
		want := intFromAny(v, s.PreferWWW)
		if want < 0 || want > 2 {
			want = 0
		}
		// 只在「方向变了」时拦。已经开着、这次没动这个开关的
		// （比如只改备注），别拿证书的事把整张表单挡回来。
		if want != 0 && want != s.PreferWWW {
			if why := checkPreferWWW(*s, want); why != "" {
				failJSON(w, why, 1)
				return Site{}, Site{}, false
			}
		}
		s.PreferWWW = want
	}
	// 进阶三项：防盗链、下载限速、自定义响应头。传了才改，没传保持原值——
	// 这样老页面、脚本、MCP 只改个备注时，不会把用户设过的防盗链顺手清空。
	if v, ok := m["adv_anti_leech"]; ok {
		want := intFromAny(v, s.Adv.AntiLeech)
		if want > 1 {
			want = 1
		}
		if want == 1 && strings.TrimSpace(s.Domain) == "" {
			failJSON(w, "这个站还没绑域名，防盗链会把你自己的页面也挡住（用 IP 打开时认不出是自己）。先绑上域名再开", 1)
			return Site{}, Site{}, false
		}
		s.Adv.AntiLeech = want
	}
	if _, ok := m["adv_leech_allow"]; ok {
		s.Adv.LeechAllow = strings.TrimSpace(strVal(m, "adv_leech_allow"))
	}
	if v, ok := m["adv_rate_kb"]; ok {
		s.Adv.RateKB = intFromAny(v, s.Adv.RateKB)
	}
	if _, ok := m["adv_headers"]; ok {
		s.Adv.Headers = strings.TrimSpace(strings.ReplaceAll(strVal(m, "adv_headers"), "\r\n", "\n"))
	}
	if _, ok := m["adv_rewrite"]; ok {
		s.Adv.Rewrite = strings.TrimSpace(strings.ReplaceAll(strVal(m, "adv_rewrite"), "\r\n", "\n"))
	}
	// 站点自动备份：开关、周期、留几份。三项都只在传了的时候改，
	// 老页面、脚本只改个备注时不会把已经设好的自动备份顺手关掉。
	if v, ok := m["adv_auto_backup"]; ok {
		want := intFromAny(v, s.Adv.AutoBackup)
		if want != 1 {
			want = 0
		}
		s.Adv.AutoBackup = want
	}
	if _, ok := m["adv_auto_backup_timing"]; ok {
		s.Adv.AutoBackupTiming = strings.TrimSpace(strVal(m, "adv_auto_backup_timing"))
	}
	if v, ok := m["adv_auto_backup_keep"]; ok {
		s.Adv.AutoBackupKeep = intFromAny(v, s.Adv.AutoBackupKeep)
	}
	// 只在这站真的打开自动备份时才校验周期和份数：关着的站不该因为这两项
	// 把用户改备注、改伪静态的表单一起挡回来。
	if s.Adv.AutoBackup == 1 {
		if why := siteAutoCheck(siteAutoTiming(s.Adv), siteAutoKeep(s.Adv)); why != "" {
			failJSON(w, why, 1)
			return Site{}, Site{}, false
		}
	}
	// 三项一起预检：不合格现在就说人话，别等发布到 nginx 才回一句看不懂的错。
	// 这一步还没落账，改坏了也不进台账。
	if _, _, aerr := siteAdvConf(s.Adv, strings.TrimSpace(s.Domain)); aerr != nil {
		failJSON(w, aerr.Error(), 1)
		return Site{}, Site{}, false
	}
	// 改归属：把站点分给某个站点管理员，或者收回自己名下（传 0）。
	// 只管台账里的归属关系，不碰网站本身，改完对方刷新就能看见。
	if v, ok := m["owner_id"]; ok {
		o := intFromAny(v, s.OwnerID)
		if o > 0 && db.userByID(o) == nil {
			failJSON(w, "指定的站点归属人不存在", 1)
			return Site{}, Site{}, false
		}
		s.OwnerID = o
	}
	// 以前没域名、现在绑上域名了：端口要是当初面板自动分的（8081 起），
	// 顺手改回 80。否则用户以为绑完域名就能直接输域名，结果还得加个 :8081。
	// 用户自己显式改过端口的，尊重他的选择，不动。
	if oldDomain == "" && strings.TrimSpace(s.Domain) != "" &&
		sitePortOf(*s) >= 8081 && sitePortOf(*s) == oldPort {
		s.Port = 80
	}
	// 没域名的站全靠端口区分。80 的默认位被别的"没域名"站占着时，
	// 这里自动挑个空端口：两个 server_name _ 撞在一起，nginx 会报警告，
	// 后改的那个"看着在跑、其实不生效"，是这套东西里最难查的毛病之一。
	if strings.TrimSpace(s.Domain) == "" && sitePortOf(*s) == 80 && !shouldBeDefault80(s.Name) {
		if p := pickFreeSitePort(); p > 0 {
			s.Port = p
		}
	}
	// 两个都没域名、还用同一个端口，后改的那个会把先来的顶掉，
	// 页面看着在跑其实打不开——直接拦下说清楚。
	if strings.TrimSpace(s.Domain) == "" {
		for _, other := range db.Sites {
			if other.ID == s.ID || other.Status != 1 || strings.TrimSpace(other.Domain) != "" {
				continue
			}
			if sitePortOf(other) == sitePortOf(*s) {
				failJSON(w, "端口 "+itoa(sitePortOf(*s))+" 已经给网站「"+other.Name+"」用了（它也没绑域名）。换个端口，或者给其中一个绑上域名", 1)
				return Site{}, Site{}, false
			}
		}
	}
	return next, orig, true
}

// rebindBackOnPublishFail 配置没发出去时，把刚搬到新版本上的池搬回旧版本。
//
// 为什么要这一步：换版本的顺序是"先搬池、再发配置、最后落账"。配置这一步失败
// （nginx -t 不过、默认位被占），台账和配置都还指着旧版本的 socket，而池已经被
// 搬到新版、旧 socket 已经没了——站点下一个请求就是 502，界面只说"上游不可用"，
// 从页面完全看不出是换版本换到一半。
func rebindBackOnPublishFail(next Site, fromVersion, user string) {
	if fromVersion == "" || fromVersion == next.PHPVersion {
		return
	}
	if err := sisoRebind(next.Name, siteDocRoot(next), next.PHPVersion, fromVersion); err != nil {
		// 搬不回去也是事实，留在操作记录里，别让它只活在这一次请求里。
		storeMu.Lock()
		db.logOp(user, "换版本回滚失败",
			next.Name+"：配置没发出去，池也没搬回 "+fromVersion+"（"+firstLine(err.Error())+"）")
		db.save()
		storeMu.Unlock()
	}
}

// publishSiteEdit 把改好的草稿发布到 nginx。全程不碰台账，所以跑在全局写锁外面：
// 写配置、nginx -t、reload、再等 400ms 确认真生效，都在这里。
// 失败时把面板目录那份配置退回原样、写好回话，返回 false。
func publishSiteEdit(w http.ResponseWriter, next Site) bool {
	if err := publishSiteEditErr(next); err != nil {
		failJSON(w, err.Error(), 1)
		return false
	}
	return true
}

// publishSiteEditErr 跟上面那条一模一样，只是把"出错写给人看"换成"把错交出去"。
// 拆出来是因为 MCP 那边没有 http.ResponseWriter 可写，它需要一个能返回 error 的版本。
func publishSiteEditErr(next Site) error {
	// 改成"没域名 + 80"、位子又被别人的配置占着：先给一句准话，别让发布撞出
	// 一句含糊的"配置校验没通过"。
	if why := defaultSlotConflict(next.Domain, sitePortOf(next), next.Name); why != "" {
		return fmt.Errorf("%s", why)
	}
	conf, cerr := renderNginxConf(next.Name, next.Domain, siteDocRoot(next), sitePortOf(next),
		next.PHPEnabled, next.PHPVersion, next.ForceHTTPS == 1, nginxOpts{PreferWWW: next.PreferWWW, Sock: sitePHPSock(next), Adv: next.Adv})
	if cerr != nil {
		return cerr
	}
	localConf := filepath.Join(nginxConfDir(), next.Name+".conf")
	prevConf, prevErr := os.ReadFile(localConf) // #nosec G304 -- localConf 由站点名拼出，站点名已过 safeToken
	_ = os.WriteFile(localConf, []byte(conf), 0o644)
	// 只有运行中的站点才同步到系统 nginx；停用的站点保持摘除状态。
	if next.Status != 1 {
		return nil
	}
	// 改成"没域名 + 80"就是要占默认位，兜底先让位，不然两个 default_server 打架
	if strings.TrimSpace(next.Domain) == "" && sitePortOf(next) == 80 && shouldBeDefault80(next.Name) {
		if err := yieldDefaultServer(); err != nil {
			restoreConfFile(localConf, prevConf, prevErr)
			return err
		}
	}
	if err := publishNginx(next.Name, localConf); err != nil {
		// 系统那份 publishNginx 自己撤了，面板目录这份也得退回去。
		restoreConfFile(localConf, prevConf, prevErr)
		return err
	}
	return nil
}

// unbound80Site 这个站是不是"没绑域名、占着 80、还开着"的那种——
// 只有这种站会影响 80 的默认位（兜底页要不要让位）。
func unbound80Site(s Site) bool {
	return strings.TrimSpace(s.Domain) == "" && sitePortOf(s) == 80 && s.Status == 1
}

// renderNginxConf 生成站点配置。
//
// phpVer 是站点指定的 PHP 版本（"8.3" 这种）。开 PHP 就必须给版本，
// 而且这个版本的 FPM socket 必须真的在——以前找不到就回退到 9000 端口，
// 但 php-fpm 默认根本不听 TCP，结果就是配置语法正确、建站显示成功、打开 502。
// 现在找不到直接报错，不生成一个必定失败的配置。
// siteDocRoot nginx 该把哪个目录当根。
// 普通站就是站点目录；框架站的根在子目录里（如 public），台账单独记着。
func siteDocRoot(s Site) string {
	if s.DocRoot != "" {
		return s.DocRoot
	}
	return s.RootPath
}

// sitePortOf 站点实际监听端口，台账里 0 当 80。
func sitePortOf(s Site) int {
	if s.Port <= 0 {
		return 80
	}
	return s.Port
}

// shouldBeDefault80 这个无域名站能不能占 80 的默认位。
// 台账里已经有一个无域名 80 站在跑，就不许第二个也抢——两个默认站只会打架，
// 后来那个必须走独立端口（建站时会自动分配）。
func shouldBeDefault80(name string) bool {
	if db == nil {
		return true
	}
	for _, s := range db.Sites {
		if s.Name == name {
			continue // 更新自己时忽略自己
		}
		if s.Status != 1 || strings.TrimSpace(s.Domain) != "" {
			continue
		}
		p := s.Port
		if p == 0 {
			p = 80
		}
		if p == 80 {
			return false
		}
	}
	return true
}

// forceHTTPSForSite 按站点名查"是不是只让 https 访问"。拿不到就当没开。
// WordPress 装完要重发配置，那条路上只有站点名，没有台账里的整条记录。
func forceHTTPSForSite(name string) bool {
	if db == nil {
		return false
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return s.ForceHTTPS == 1
		}
	}
	return false
}

// checkPreferWWW 能不能做地址归一。want：0 不归一 / 1 www 当主 / 2 裸域当主。
// 空串表示能开，否则是一句人话的拦人理由。
func checkPreferWWW(s Site, want int) string {
	if want != 1 && want != 2 {
		return ""
	}
	d := strings.ToLower(strings.TrimSpace(s.Domain))
	if d == "" {
		return "这个站还没绑域名，靠端口访问，用不上自动跳转。先绑个域名再来开"
	}
	if sitePortOf(s) != 80 {
		return "这个站走的是 " + itoa(sitePortOf(s)) + " 端口，别人是带端口号访问它的，自动跳转用不上"
	}
	hasWWW := strings.HasPrefix(d, "www.") && len(d) > 4
	apex := d
	if hasWWW {
		apex = strings.TrimPrefix(d, "www.")
	}
	canon := "www." + apex
	mainName := "www"
	if want == 2 {
		mainName = "不带 www 的那个"
	}
	if !certCoversHost(apex) && !certCoversHost(canon) {
		return "这个站还没有 https 证书。先去「网站加密锁」申请一张，申请时选「要：一张证书管两个名字」，再回来开这个开关"
	}
	if !certCoversHost(apex) || !certCoversHost(canon) {
		return "现在这张证书只管一个名字。要让" + mainName + "当主地址，得有一张同时管 " + apex + " 和 " + canon +
			" 的证书，不然跳过去会提示不安全。去「网站加密锁」再申请一次，选「要：一张证书管两个名字」"
	}
	return ""
}

// certCoversHost 台账里有没有一张证书能覆盖这个域名，而且文件真在盘上。
// 文件不在的不算——配置里写一个不存在的证书路径，nginx 当场起不来。
func certCoversHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || db == nil {
		return false
	}
	for _, c := range db.Certs {
		if !certCoversDomain(c, host) {
			continue
		}
		if c.CertPath == "" || c.KeyPath == "" {
			continue
		}
		if _, err := os.Stat(c.CertPath); err != nil {
			continue
		}
		if _, err := os.Stat(c.KeyPath); err != nil {
			continue
		}
		return true
	}
	return false
}

// preferWWWForSite 查这个站现在要哪种归一：0 不归一 / 1 www 为主 / 2 裸域为主。
// 拿不到就当没开。
func preferWWWForSite(name string) int {
	if db == nil {
		return 0
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return s.PreferWWW
		}
	}
	return 0
}

// renderNginxConf 生成一个站点的 nginx 配置。
// forceHTTPS 只在"这个域名真有证书"时才生效：没证书硬跳 https，用户点开就是
// 一串安全警告，比不跳还糟。
// nginxOpts 是配置生成的额外选项。用可变参数是为了不惊动一大票老调用点：
// 不传就是以前的行为，传了才多出对应能力。
type nginxOpts struct {
	// PreferWWW 地址归一方向：0 不归一（两个地址各开各的），
	// 1 让 www 当唯一主地址、裸域 301 过去，2 反过来让裸域当唯一主地址、www 301 过来。
	// 以前只有 0/1 两种，用户填的是裸域名时没法"裸域为主"——一条龙要做到
	// 填哪个就以哪个为准，所以这里扩成三态。
	PreferWWW int
	// Sock 这个站该用哪个 PHP socket。空 = 用全局那个（没隔离的站）。
	// 隔离的站必须传自己的：不传就静悄悄退回共享池，页面上还写着"独立"。
	Sock string
	// Adv 站点进阶三项（防盗链、限速、响应头）。不传 = 三项都不加，
	// 生成的配置与加这个能力之前一模一样。
	Adv SiteAdv
}

// siteConfVerMark 站点配置的版本标记，写在文件第一行。
//
// 模板每长一截（比如这次加静态缓存头），存量站那份还是老样子：它们不会自己
// 跟着变。启动自检拿这一行认版本，比"缺哪一段"的逐条判断可靠，也不用每次
// 模板一动就再加一个判据。
const siteConfVerMark = "# 三亿控云配置版本 20261231-c"

// staticCacheBlock 让浏览器把图片、样式、脚本存住，别再一遍遍回服务器拿。
//
// 这类文件是流量的大头：一个页面十几张图、几个 css/js，回头客还要再下一遍。
// 加了过期时间，第二次来直接从浏览器缓存读，一个字节都不走服务器。
//
// **但图片和样式脚本分两档**，这是真机想明白的：
//   - 图片、字体、视频（`.jpg/.png/.woff2/.mp4`…）：7 天。这些是流量的绝大头，
//     而且几乎不改，长缓存最划算。要换图就换文件名（换图不改名，访客看到旧的，
//     这是自己该知道的事）。
//   - 样式、脚本（`.css/.js`）：**1 小时**。站长最常干的事就是"改一下样式看看效果"，
//     给 7 天的话改完刷不出变化，第一反应是"面板坏了/没生效"，得让他清缓存才信。
//     1 小时既能把同一页面里反复请求的 css 挡住，又不会让改动看起来没生效。
//     WordPress 那种带 ?ver= 的本来改了就换地址，1 小时对它们没影响。
//
// 这里**不关 access_log**：按站流量就是从这行日志里累加出来的，图片又是流量
// 的大头，关掉等于让流量看板变瞎。省流量省的是出站带宽，不是那一行盘的字节。
const staticCacheBlock = `    # 图片、字体、视频让浏览器存 7 天：回头客不再下载，省流量也省带宽。
    location ~* \.(jpg|jpeg|png|gif|webp|avif|svg|ico|bmp|woff2?|ttf|otf|eot|mp4|webm|mp3|ogg)$ {
        expires 7d;
        try_files $uri =404;
    }
    # 样式和脚本只存 1 小时：改完样式立刻能看到变化，别让人以为没生效。
    location ~* \.(css|js)$ {
        expires 1h;
        try_files $uri =404;
    }
`

// phpLocationBlock 生成站点配置里处理 PHP 的那一段。
//
// sock 为空 = 这个站不开 PHP：所有 PHP 相关后缀一律 404。不挡的话 nginx 会把
// wp-config.php 当普通文件递出去，库密码和 .phtml 里的源码就都公开了。
// 只挡 .php 不够——换个后缀（.phtml/.phar）就能绕过去，所以这里一并收。
//
// 开 PHP 时有两条防线，缺一条就等于开门：
//  1. 上传目录里的脚本一律不跑。这些目录是"外面能写文件"的唯一入口，
//     传进来的东西哪怕叫 shell.php 也不许执行（图片马就栽在这）。
//  2. try_files $fastcgi_script_name =404：只处理盘上真实存在的那一个文件。
//     少了这一行，/uploads/a.jpg/x.php 会被当成 a.jpg 去执行——
//     cgi.fix_pathinfo 默认开启时会往上找一个存在的文件，图片马直接变 shell。
func phpLocationBlock(sock string) string {
	if sock == "" {
		return staticCacheBlock + `    location ~* \.(php|phtml|phar|php[0-9])$ {
        return 404;
    }
`
	}
	return staticCacheBlock + `    # 上传目录里的脚本一律不执行。这些目录是"外面能写文件"的唯一入口，
    # 传进来的东西哪怕叫 shell.php 也不许跑——WordPress 的图片马就栽在这。
    location ~* ^/(wp-content/uploads|uploads|upload|files|attachments|images|img)/.*\.(php|phtml|phar|php[0-9])$ {
        return 404;
    }
    # .php 只交给 FPM 处理"真实存在的那一个文件"。以前少了 try_files 这一行，
    # /uploads/a.jpg/x.php 这种路径信息请求会被当成 a.jpg 去执行（cgi.fix_pathinfo
    # 默认开启时会往上找一个存在的文件），传一张带 PHP 代码的图片就等于拿到 shell。
    # .phtml/.phar 也交给 FPM，由池里的 security.limit_extensions 决定放不放——
    # 不给它们这条 location，nginx 会当静态文件下载，源码直接摊出去。
    # 用 ~*：.PHP 这种大写后缀落到 location / 会被当静态文件递出去，源码直接摊开。
    location ~* [^/]\.(php|phtml|phar|php[0-9])$ {
        try_files $fastcgi_script_name =404;
        fastcgi_pass unix:` + sock + `;
        fastcgi_index index.php;
        fastcgi_param SCRIPT_FILENAME $document_root$fastcgi_script_name;
        include fastcgi_params;
    }
`
}

func renderNginxConf(name, domain, root string, port int, php int, phpVer string, forceHTTPS bool, opts ...nginxOpts) (string, error) {
	preferWWW := 0
	if len(opts) > 0 {
		preferWWW = opts[0].PreferWWW
	}
	// 域名写成中文 nginx 认不出来（server_name 里放中文，等于谁都不匹配）。
	// 台账里存的本来就是 ASCII，这里再兜一次：从备份导入的旧数据可能带中文。
	domain = strings.TrimSpace(domain)
	if domain != "" {
		if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
			domain = ascii
		}
	}
	// 进阶三项（防盗链、限速、响应头）在这里一次算好：哪项没设就是空串，
	// 下面拼装时加进去等于没加。校验也在这里——配置要 reload 进系统，
	// 少校验一处，坏的那一行就是整台机器 nginx -t 失败、所有站一起起不来。
	advHead, advLoc := "", ""
	if len(opts) > 0 {
		h, l, aerr := siteAdvConf(opts[0].Adv, domain)
		if aerr != nil {
			return "", aerr
		}
		advHead, advLoc = h, l
	}
	phpBlock := ""
	// 开了 PHP 时，找不到文件回退给 index.php，WordPress 伪静态才能用。
	fallback := "=404"
	if php == 1 {
		sock := ""
		if len(opts) > 0 {
			sock = opts[0].Sock
		}
		// 传了自己的 socket 就不用再问本机有没有那个版本的 FPM：
		// 那个 socket 是面板刚为这个站建的，机器上"现在"有没有它不该挡住建站。
		// 反过来，池真没起来的时候，建站那一步 reload 就会失败并当场撤回，
		// 不会留下一个"配置写着 socket、实际没人听"的站。
		if sock == "" {
			if why := checkPHPVersionUsable(phpVer); why != "" {
				return "", fmt.Errorf("%s", why)
			}
			sock = phpSocketFor(phpVer)
		}
		fallback = "/index.php?$args"
		phpBlock = phpLocationBlock(sock)
	} else {
		// 没开 PHP 的站，PHP 相关后缀必须挡住（phpLocationBlock 传空 sock 就是这段）。
		phpBlock = phpLocationBlock("")
	}
	// 域名带不带 www 都写上，两个都能访问；本来就带 www 就别再加一层 www.www
	serverName := domain + " www." + domain
	if strings.HasPrefix(domain, "www.") {
		serverName = domain + " " + strings.TrimPrefix(domain, "www.")
	}
	plainServerName := serverName

	// 「只留一个地址」：主 server 只认主地址，另一个另开一个 server 专门挪过去。
	// 方向跟着 preferWWW 走：1 = www 当主（裸域跳过去），2 = 裸域当主（www 跳过来）。
	// 只对绑了域名、走 80 的站有意义——靠端口访问的站没人用域名找它。
	canonHost, otherHost := "", ""
	if preferWWW != 0 && domain != "" && port == 80 {
		hasWWW := strings.HasPrefix(domain, "www.") && len(domain) > 4
		apex := domain
		if hasWWW {
			apex = strings.TrimPrefix(domain, "www.")
		}
		if preferWWW == 1 {
			canonHost = "www." + apex
			if hasWWW {
				canonHost = domain
			}
			otherHost = apex
		} else {
			canonHost = apex
			otherHost = "www." + apex
		}
		if otherHost == "" || canonHost == otherHost {
			canonHost, otherHost = "", ""
		}
	}
	if canonHost != "" {
		serverName = canonHost
	}
	listen := "    listen " + itoa(port) + ";\n"
	// 没有域名的小白站：靠 server_name _ 吃掉所有 Host，再用 80 的默认位
	// 让"直接输 IP"也能打开。台账里第一个无域名 80 站占默认位，后来的站走独立端口。
	if strings.TrimSpace(domain) == "" {
		serverName = "_"
		if port == 80 && shouldBeDefault80(name) {
			listen = "    listen 80 default_server;\n"
		}
	}
	// 开 PHP 的站让 index.php 先走：建站时生成的占位 index.html
	// 要是排在前面，用户传了自己的程序首页还是那个"站点已就绪"。
	idx := "index index.html index.php;"
	if php == 1 {
		idx = "index index.php index.html;"
	}
	cp, kp := siteCertFor(domain)
	useHTTPS := cp != "" && kp != ""

	// 兜底：要做地址归一，但手上这张证书并不覆盖主地址（改了域名、证书被换掉、
	// 台账被外部改过都可能这样）。这时候还跳过去，浏览器只会甩一串证书警告，
	// 比不跳更糟。宁可按老样子两个名字都认，等证书补上来自动恢复。
	if canonHost != "" && useHTTPS && !certCoversHost(canonHost) {
		canonHost, otherHost = "", ""
		serverName = plainServerName
	}

	// 站点根下自己放了 404.html 的，就用它当找不到页面时给的那个页。
	// 只对不跑 PHP 的站生效：WordPress 的 404 是它自己算出来渲染的，
	// 这里再塞一个 html 会把人家那只顶掉。
	notFound := ""
	if php == 0 && strings.TrimSpace(root) != "" {
		if fi, statErr := os.Stat(filepath.Join(root, "404.html")); statErr == nil && !fi.IsDir() {
			notFound = "    error_page 404 /404.html;\n"
		}
	}

	// 另一个地址那一个 server（归一到 www 时是裸域，归一到裸域时是 www）：
	// 只干两件事——放行证书续期验证、把访问挪到主地址。
	// 验证路径一定要留：acme 是往站点根写文件再从 80 取回来，这边
	// 全跳走，续期就抓不到文件，三个月后证书到期全站打不开。
	jump80, jump443 := "", ""
	if canonHost != "" {
		scheme := "http"
		if forceHTTPS && useHTTPS {
			scheme = "https"
		}
		jump80 = "# 三亿控云生成 - 站点 " + name + "（" + otherHost + " 挪到 " + canonHost + "）\n" +
			"server {\n" +
			"    listen 80;\n" +
			"    server_name " + otherHost + ";\n" +
			"    location ^~ /.well-known/acme-challenge/ {\n" +
			"        root " + root + ";\n" +
			"        default_type text/plain;\n" +
			"        try_files $uri =404;\n" +
			"    }\n" +
			"    location / {\n" +
			"        return 301 " + scheme + "://" + canonHost + "$request_uri;\n" +
			"    }\n" +
			"}\n"
		if useHTTPS {
			jump443 = "# 三亿控云生成 - 站点 " + name + "（" + otherHost + " 的 https 也挪到 " + canonHost + "）\n" +
				"server {\n" +
				"    listen 443 ssl;\n" +
				"    server_name " + otherHost + ";\n" +
				"    ssl_certificate     " + cp + ";\n" +
				"    ssl_certificate_key " + kp + ";\n" +
				"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
				"    ssl_session_cache shared:SSL:10m;\n" +
				"    return 301 https://" + canonHost + "$request_uri;\n" +
				"}\n"
		}
	}

	var out string
	if forceHTTPS && useHTTPS {
		// 只让 https 访问：80 上只干两件事——把续期验证放过去，其余全推到 https。
		// 验证那一节必须留着：acme 续期是往站点根写文件、再从 80 取回来，
		// 80 全改成 301 以后，续期要么跟丢、要么撞上一张快过期的证书。
		out = "# 三亿控云生成 - 站点 " + name + "（80 只负责推去 https）\n" +
			"server {\n" +
			"    listen " + itoa(port) + ";\n" +
			"    server_name " + serverName + ";\n" +
			"    location ^~ /.well-known/acme-challenge/ {\n" +
			"        root " + root + ";\n" +
			"        default_type text/plain;\n" +
			"        try_files $uri =404;\n" +
			"    }\n" +
			"    location / {\n" +
			"        return 301 https://$host$request_uri;\n" +
			"    }\n" +
			"}\n"
	} else {
		out = "# 三亿控云生成 - 站点 " + name + "\n" +
			"server {\n" +
			listen +
			"    server_name " + serverName + ";\n" +
			"    root " + root + ";\n" +
			logDirective(name) +
			"    " + idx + "\n" +
			"    client_max_body_size 100m;\n" +
			notFound +
			advHead +
			"    location / {\n" +
			"        try_files $uri $uri/ " + fallback + ";\n" +
			"    }\n" +
			phpBlock +
			advLoc +
			"}\n"
	}

	// 这个域名有证书、证书文件也都在，就再起一个 443 的 server。
	// 只把证书登记进台账而不改站点配置的话，用户点完「申请证书」再打开
	// https:// 是连不上的——证书躺在那儿，谁也没用它。
	if useHTTPS {
		out += "# 三亿控云生成 - 站点 " + name + "（HTTPS）\n" +
			"server {\n" +
			"    listen 443 ssl;\n" +
			"    server_name " + serverName + ";\n" +
			"    root " + root + ";\n" +
			logDirective(name) +
			"    ssl_certificate     " + cp + ";\n" +
			"    ssl_certificate_key " + kp + ";\n" +
			"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
			"    ssl_session_cache shared:SSL:10m;\n" +
			"    " + idx + "\n" +
			"    client_max_body_size 100m;\n" +
			notFound +
			advHead +
			"    location / {\n" +
			"        try_files $uri $uri/ " + fallback + ";\n" +
			"    }\n" +
			phpBlock +
			advLoc +
			"}\n"
	}
	return siteConfVerMark + "\n" + jump80 + jump443 + out, nil
}

// certCoversDomain 这张证书管不管这个域名。老记录没有 Domains 字段，
// 就只有 Domain 一个名字，不能把 nil 当成"什么都能管"。
func certCoversDomain(c SSLCert, domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return false
	}
	if strings.ToLower(strings.TrimSpace(c.Domain)) == d {
		return true
	}
	for _, n := range c.Domains {
		if strings.ToLower(strings.TrimSpace(n)) == d {
			return true
		}
	}
	return false
}

// siteCertFor 找这个域名能用的证书：台账里有、两个文件都真在盘上。
// 文件不在就返回空——配置里只要写上一个不存在的证书路径，
// nginx -t 当场失败，这台机器上所有站点一起起不来。
func siteCertFor(domain string) (certPath, keyPath string) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" || db == nil {
		return "", ""
	}
	for i := len(db.Certs) - 1; i >= 0; i-- {
		c := db.Certs[i]
		// 先看"就是这个名字"的老记录；再看"这张证书覆盖了它没有"——
		// 只认完全相等的话，一张 example.com + www.example.com 的证书
		// 拿给 www 那个站用时就找不到，等于白申请。
		if !certCoversDomain(c, d) {
			continue
		}
		if c.CertPath == "" || c.KeyPath == "" {
			continue
		}
		if _, err := os.Stat(c.CertPath); err != nil {
			continue
		}
		if _, err := os.Stat(c.KeyPath); err != nil {
			continue
		}
		return c.CertPath, c.KeyPath
	}
	return "", ""
}

// siteCertBrief 给网站列表算那一格"加密锁"：现在到底有没有锁、锁到哪天。
// 判据和真正下发配置用的是同一套（siteCertFor 会核台账 + 核两个文件在不在），
// 不另立一套"看着像有"的判断——列表上绿的、实际打不开，比不显示更糟。
func siteCertBrief(domain string) (state, text string) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return "nohost", "没域名"
	}
	if cp, kp := siteCertFor(d); cp == "" || kp == "" {
		return "none", "没有"
	}
	// 台账里最后一条覆盖这个名字的记录，就是现在生效的那张证书
	rec, ok := SSLCert{}, false
	if db != nil {
		for i := len(db.Certs) - 1; i >= 0; i-- {
			if certCoversDomain(db.Certs[i], d) {
				rec, ok = db.Certs[i], true
				break
			}
		}
	}
	if !ok {
		// 文件在、台账没这条：说不出到期日，但锁确实是好的
		return "ok", "已装好"
	}
	t := certExpiryTime(rec.ValidTo)
	if t.IsZero() {
		return "ok", "已装好"
	}
	now := time.Now()
	if now.After(t) {
		return "expired", "已过期"
	}
	// 按"还剩几天"给，小白看得懂；离得远就直接说到期日
	days := int(t.Sub(now) / (24 * time.Hour))
	if days <= 14 {
		if days <= 0 {
			return "soon", "今天到期"
		}
		return "soon", "还剩 " + itoa(days) + " 天"
	}
	return "ok", "有效至 " + t.Format("01-02")
}

// certExpiryTime 按本机时区解析到期时间。parseCertDate 用的是 time.Parse（按 UTC 算），
// 拿它跟 time.Now() 比会差出 8 小时，"还剩 1 天"可能被算成"今天到期"。
func certExpiryTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, l := range []string{"2006-01-02 15:04:05", "2006-01-02", time.RFC3339} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t
		}
	}
	return parseCertDate(s)
}

// siteOwnHomepage 判断站点根里有没有"用户自己的首页"，返回命中的文件名。
//
// 建站时面板会写一份占位 index.html（内容里明写"站点 X 已就绪"+"三亿控云"），
// 那份不算——它本来就是空的，装 WordPress 顶掉它天经地义。
// 除它之外的 index.html / index.htm / index.php 都算用户的网页：
// WordPress 铺进同一个目录，首页立刻换成 WordPress 的，原来的站再也打不开。
func siteOwnHomepage(root string) string {
	for _, n := range []string{"index.html", "index.htm", "index.php"} {
		p := filepath.Join(root, n)
		fi, err := os.Stat(p) // #nosec G703 -- 文件名写死（index.html/htm/php），root 是站点目录
		if err != nil || fi.IsDir() {
			continue
		}
		// 只读开头几 KB 判断，别把几十兆的首页整个读进内存
		head := ""
		if f, e := os.Open(p); e == nil { // #nosec G304,G703 -- 站点根目录下的固定文件名 index.html/htm/php
			b := make([]byte, 4096)
			k, _ := f.Read(b)
			f.Close()
			head = string(b[:k])
		}
		if n != "index.php" && strings.Contains(head, "三亿控云") && strings.Contains(head, "已就绪") {
			continue
		}
		return n
	}
	return ""
}

// wpSiteAddr 算 WordPress 库里该记成什么地址，返回「访问地址」和「邮箱用的主机名」。
//
// 带不带端口这件事很要命：WordPress 把 siteurl 记进库，之后每次打开都拿它跟当前访问地址比，
// 不一致就 301 跳过去。所以 8081 端口的站如果记成 http://IP，访客一律被甩到 80——
// 而那上面是别人的站，用户只会得出一个结论："WordPress 装错了"。
func wpSiteAddr(domain string, port int) (addr, mailHost string) {
	host := strings.TrimSpace(domain)
	if host == "" {
		if ip := publicIP(); ip != "" {
			host = ip
		} else {
			host = "127.0.0.1"
		}
	}
	// 用户自己在域名里写了端口的，照原样用，不再叠一层
	if strings.Contains(host, ":") {
		return host, host
	}
	if port > 0 && port != 80 && port != 443 {
		return host + ":" + itoa(port), host
	}
	return host, host
}

func defaultIndex(name, domain string) string {
	return "<!DOCTYPE html>\n<html lang=\"zh-CN\"><head><meta charset=\"UTF-8\">" +
		"<title>" + name + "</title><style>body{font-family:sans-serif;background:#f5f7fa;" +
		"display:flex;align-items:center;justify-content:center;height:100vh;margin:0;color:#333}" +
		".card{background:#fff;border-radius:12px;box-shadow:0 8px 30px rgba(0,0,0,.08);" +
		"padding:48px;text-align:center}h1{color:#16a085}</style></head><body>" +
		"<div class=\"card\"><h1>站点 " + name + " 已就绪</h1>" +
		"<p>该站点由 <b>三亿控云</b> 创建。</p></div></body></html>\n"
}

// ---------- 数据库 ----------
func apiDatabasesList(w http.ResponseWriter, r *http.Request) {
	// 抹掉密码再发：这个接口只读钥匙就能调，密码不能跟着出去
	okJSON(w, paginate(r, redactDatabases(db.Dbs)), "ok")
}

func apiDatabasesDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// 这条路径不在全局锁里跑（见 pathSelfLocked）：大库导出要几十秒到几分钟、
	// DROP 也是外部命令，整段占着写锁就是全站陪着等。锁自己拿，分三段：
	// 读锁取记录 → 锁外干活 → 写锁落账。
	storeMu.RLock()
	var rec Database
	found := false
	for _, d := range db.Dbs {
		if d.ID == id {
			rec, found = d, true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		failJSON(w, "数据库不存在", 1)
		return
	}

	// 外部库：只把这条记录忘掉，人家的库一根手指都不碰。
	// 文案必须说透，不然用户会以为面板把云上的库删了，吓得不敢用。
	if rec.External {
		storeMu.Lock()
		idx := -1
		for i := range db.Dbs {
			if db.Dbs[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			storeMu.Unlock()
			failJSON(w, "这个库刚刚已经被删掉了", 1)
			return
		}
		db.Dbs = append(db.Dbs[:idx], db.Dbs[idx+1:]...)
		db.logOp(sessionOf(r).Username, "忘掉外部数据库", rec.Host+"/"+rec.Name)
		db.save()
		storeMu.Unlock()
		okJSON(w, nil, "已经忘掉了。那台机器上的库还在，面板只是不再记着它")
		return
	}

	// 这个库在真实的 MariaDB 上还在不在？客户可能手删过库，也可能刚从别的机器恢复过来。
	// 不在就别卡在"导出失败"上：那样这条记录用户永远删不掉，页面上一直挂着一个不存在的库。
	// 也不做备份——没东西可备，硬备出来是个空包。
	exists := dbExistsOnServerFn(rec.Name)

	// 第一步先导出一份放回收站。导不出来就到此为止——
	// 宁可这次删不掉，也不能删完发现没备份。这一步可能要跑几十秒，
	// 大库慢一点是正常的，前端得给个"正在删"的状态。
	var snap *DbTrashItem
	if exists {
		s, serr := takeDbSnapshot(rec, sessionOf(r).Username)
		if serr != nil {
			failJSON(w, serr.Error(), 1)
			return
		}
		snap = s
	}

	// 第二步才在 MariaDB 里真正删掉。分两段：先删库本身（不可逆的分界），再清账号。
	// 库删失败 → 台账不动，避免"看着没了其实还在"。
	// 库删成了、账号没清干净 → 台账照样摘掉，只说"账号没清干净"：
	// 这时候还报"数据库没删掉"就是假话，页面上会留一条其实不存在的库。
	var accountLeft bool
	if exists {
		if _, code, err := runRootStdinText("mariadb", nil,
			fmt.Sprintf("DROP DATABASE IF EXISTS `%s`;", rec.Name), acmeOtherTimeout); err != nil || code != 0 {
			// 库还在，这份备份就是废的：清掉，别在回收站里留一个"活库的备份"
			if snap != nil {
				_ = os.Remove(snap.File)
			}
			failJSON(w, "数据库没删掉，确认 MariaDB 正常运行", 1)
			return
		}
		if strings.TrimSpace(rec.Account) != "" {
			if _, code, err := runRootStdinText("mariadb", nil,
				fmt.Sprintf("DROP USER IF EXISTS '%s'@'localhost';", rec.Account), acmeOtherTimeout); err != nil || code != 0 {
				accountLeft = true
			}
		}
		if _, code, err := runRootStdinText("mariadb", nil, "FLUSH PRIVILEGES;", acmeOtherTimeout); err != nil || code != 0 {
			accountLeft = true
		}
	}

	// 第三段：写锁里只做内存台账和一次存盘。
	storeMu.Lock()
	idx := -1
	for i := range db.Dbs {
		if db.Dbs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		storeMu.Unlock()
		if snap != nil {
			_ = os.Remove(snap.File) // 库里那份记录已经没了，备份跟着清掉，别留孤儿
		}
		failJSON(w, "这个库刚刚已经被删掉了", 1)
		return
	}
	db.Dbs = append(db.Dbs[:idx], db.Dbs[idx+1:]...)
	if snap != nil {
		db.DbTrash = append(db.DbTrash, *snap)
	}
	user := sessionOf(r).Username
	if snap != nil {
		db.logOp(user, "删除数据库", rec.Name+"（备份已放进「删掉的库」）")
	} else {
		db.logOp(user, "删除数据库记录（库里已经没有这个库）", rec.Name)
	}
	db.save()
	storeMu.Unlock()

	if !exists {
		okJSON(w, nil, "这个库在服务器上已经没有了（可能被人在命令行里删过，或者是从别的机器只搬了台账）。"+
			"面板把这条记录删掉了，没有做备份——也没东西可备")
		return
	}
	msg := "库删了。备份在「删掉的库」里留着，" + itoa(dbTrashKeepDays) + " 天内能捞回来，占 " + humanSize(snap.Size)
	if accountLeft {
		msg += "。不过那个数据库账号（" + rec.Account + "）没清干净，它在系统里还能连——不影响用，介意的话去命令行删一下"
	}
	okJSON(w, map[string]any{"trash_id": snap.ID, "size": snap.Size}, msg)
}

// ---------- 工具 ----------
func pathID(r *http.Request, key string) int {
	return intFromAny(r.PathValue(key), 0)
}

// safeToken 白名单校验：站点名/域名只允许字母、数字、点、横线、下划线，杜绝路径穿越与配置注入
func safeToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	// 纯点号（如 ".."）虽然字符合法，但拼进路径就是上级目录，单独拒绝
	if strings.Trim(s, ".") == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func intFromAny(v any, def int) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		// 空串才是"没传"。注意 "0" 是合法值，必须原样返回：
		// 把 0 当成"没传"会让"停用账号""把站点收回自己名下"这类操作静默失效。
		if t == "" {
			return def
		}
		n := 0
		for _, c := range t {
			if c < '0' || c > '9' {
				return def
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	return def
}

// siteHasWPConfig 这个站的根目录下有没有 WordPress 的配置文件。
// 判断"装没装过 WordPress"只认这个：台账里的库记录建得比文件早，装到一半
// 被打断时库在、文件不在，拿库记录当依据就会把用户锁在"已经装过"里。
func siteHasWPConfig(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(root, "wp-config.php"))
	return err == nil && !fi.IsDir()
}

// dbBySiteName 台账里挂在这个站名下的库记录（外键是站名，不是站点 ID）。
func dbBySiteName(name string) *Database {
	if name == "" {
		return nil
	}
	for i := range db.Dbs {
		if db.Dbs[i].SiteName == name {
			cp := db.Dbs[i]
			return &cp
		}
	}
	return nil
}

// dbOrphanNote 删站后还有库留在台账里时说一句。库里的数据是网站的内容，
// 跟着站一起删等于替用户做主删数据，所以只点出来、不替他删。
func dbOrphanNote(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "。这个站的数据库 " + strings.Join(names, "、") + " 还留着（里头是网站数据）。要删去「数据库」页；要留，下次建同名站装 WordPress 会接着用它"
}
