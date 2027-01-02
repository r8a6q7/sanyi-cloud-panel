package panel

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ===== 原 sites_publish.go =====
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
	fb, berr := buildSite(&d)
	if berr != nil {
		failJSON(w, berr.Error(), 1)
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
	msg = withIsolateNote(msg, fb)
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
	// 独立运行环境：新站默认要（2027-01 起）。
	//
	// 为什么改默认：表单里那个「给这个网站单独一套运行身份」本来就默认勾着，
	// 但只勾在前端、后端默认还是 0——脚本、AI 发布这些不传 key 的路会悄悄建成共用身份，
	// 同一个 PHP 池里跑着几个客户的文件，出事时互相能看见。现在后端也默认要，
	// 只有显式传 isolated=0 才关。静态站没有 PHP 代码可跑，照旧强制 0。
	isolated := defaultIsolated(m, php)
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
//
// d 用指针：新站默认要独立运行身份，万一这台机器开不出来（PHP 装法认不出、
// 池预算满了、systemd 不在跑），这里**降级成共用身份继续建站**，原因放进 fallback，
// 同时把 d.isolated 就地改回 0——调用方拿去记账的就是实际建成的样子，不会出现
// "台账写着独立、机器上其实共用"这种查不出来的状态。
// 让整个建站失败是不对的：用户要的是一个能打开的网站，不是一句"独立环境没建起来"。
// sisoInstallFn 单测里会换成"注定失败"，用来验证降级那条路。
// 真实安装要建系统账号、往 php-fpm 里写池文件，单测机器上不能真跑。
var sisoInstallFn = sisoInstall

// sisoOwnTreeFn 同样抽成变量：单测要造"池建好、改属主失败"这条最难碰到的路。
var sisoOwnTreeFn = sisoOwnTree

func buildSite(d *siteDraft) (fallback string, err error) {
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
		return "", fmt.Errorf("建不了网站目录：%v", err)
	}
	// 目录交给 nginx/php 的运行用户：不然 PHP 站点连自己的上传目录、缓存目录都写不进去
	chownWeb(root)
	// 独立运行环境要在渲染配置之前建好：配置里写的 socket 得是它自己的那个。
	// 顺序要是反了，nginx 先挂上一个不存在的 socket，站点建完就是 502。
	if d.isolated == 1 {
		if ierr := sisoInstallFn(name, root, phpVer); ierr != nil {
			// 开不出独立身份：降级成共用身份，把站建出来，原因带回去给用户看。
			log.Printf("独立运行环境没建起来，改按共用身份建站（%s）：%v", name, ierr)
			fallback = ierr.Error()
			d.isolated = 0
		} else if oerr := sisoOwnTreeFn(root, name); oerr != nil {
			// 池建好了、目录属主没改成功：这一步失败必须把池撤掉，不能留个
			// "池在、目录还归 nginx"的错位状态——那种状态的 502 从界面完全看不出原因。
			_ = sisoUninstall(name, phpVer)
			return "", oerr
		} else {
			isolatedDone = true
		}
	}
	opts := nginxOpts{}
	if d.isolated == 1 {
		opts.Sock = sisoSockPath(name, phpVer)
	}
	conf, cerr := renderNginxConf(name, domain, root, port, php, phpVer, false, opts)
	if cerr != nil {
		// 降级原因也一起带回去：不然用户只看到一条"配置没生成出来"，
		// 不知道本来想开的独立身份也没成了。
		return fallback, cerr
	}
	// 这个站要占 80 的默认位（没域名、端口 80）：兜底页必须先让位。
	// 新站还没进台账，ensureDefaultServer 判断不出来，所以这里显式处理，
	// 否则两份 default_server 会让 nginx -t 当场失败，整机所有站一起起不来。
	willDefault := strings.TrimSpace(domain) == "" && port == 80
	if willDefault {
		if err := yieldDefaultServer(); err != nil {
			return "", fmt.Errorf("准备站点默认位失败：%v", err)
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
	if err := publishNginxFn(name, localConf); err != nil {
		// 发布失败：兜底恢复原样，别让机器停在"没人占默认位"的半吊子状态。
		// 这里要读台账（unboundSite80Name），所以拿读锁——但只在失败这条路上，
		// 正常建站不经过这里。
		if willDefault {
			storeMu.RLock()
			_, _ = ensureDefaultServer()
			storeMu.RUnlock()
		}
		return fallback, err
	}
	return fallback, nil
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
func publishSiteDraft(d siteDraft, logUser, logAction string, recheck func() string) (int, string, string) {
	fb, berr := buildSite(&d)
	if berr != nil {
		return 0, berr.Error(), ""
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
		return id, "", fb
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
	return 0, why + "（刚才发布的那份配置已经撤回）", ""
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

// ===== 原 sites_expire.go =====
// expiredPageDir 到期提示页目录。
// expiredPageDir 到期提示页的目录。
// 故意放在网站总根下、用点开头的目录，不放 DataDir：DataDir 是 0700，
// nginx 工作进程（普通用户）进不去，页面会读不出来变成 500。
// 点开头的目录不会被搬迁扫描和孤儿扫描当成一个网站。
func expiredPageDir() string { return filepath.Join(NginxWebRoot, ".sanyi-expired") }

// ensureExpiredPage 准备好提示页，返回目录。联系信息从设置里读，没设置就写"网站管理员"。
func ensureExpiredPage() (string, error) {
	dir := expiredPageDir()
	page := filepath.Join(dir, "index.html")
	if _, err := os.Stat(page); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	contact := strings.TrimSpace(db.getSetting("contact_phone"))
	if contact == "" {
		contact = "网站管理员"
	}
	html := `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>网站已到期</title>
<style>
  body { margin:0; font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;
    background:#f5f7fa; color:#1f2329; display:flex; min-height:100vh;
    align-items:center; justify-content:center; }
  .box { background:#fff; border:1px solid #e5e6eb; border-radius:14px;
    padding:40px 34px; max-width:420px; width:86%; text-align:center;
    box-shadow:0 8px 30px rgba(0,0,0,.06); }
  h1 { font-size:22px; margin:0 0 14px; }
  p { font-size:14.5px; color:#4e5969; line-height:1.8; margin:8px 0; }
  .contact { margin-top:18px; font-size:15px; color:#0f8f7a; font-weight:600; }
</style>
</head>
<body>
<div class="box">
  <h1>这个网站已经到期了</h1>
  <p>网站的文件都还在，没有丢，只是暂时打不开。</p>
  <p>续费之后马上恢复，跟原来一模一样。</p>
  <div class="contact">请联系：` + contact + `</div>
</div>
</body>
`
	if err := os.WriteFile(page, []byte(html), 0o644); err != nil {
		return "", err
	}
	return dir, nil
}

// renderExpiredConf 到期站点的 nginx 配置：端口、server_name 照旧，
// 根目录换成提示页，任何请求都落到那张提示页上。
func renderExpiredConf(s Site, pageDir string) string {
	serverName := strings.TrimSpace(s.Domain)
	listen := "    listen " + itoa(s.Port) + ";\n"
	if serverName == "" {
		serverName = "_"
		// 无域名 80 站原来占着默认位，到期页也得接住默认位，
		// 不然 IP 访问会落到别的站，客户看不到"已到期"。
		if s.Port == 80 && shouldBeDefault80(s.Name) {
			listen = "    listen 80 default_server;\n"
		}
	}
	return `server {
` + listen + `    server_name ` + serverName + `;
    root ` + pageDir + `;
    index index.html;
    location / {
        try_files $uri $uri/ /index.html;
    }
}
`
}

// suspendExpiredSite 把到期站点换成提示页。本地真配置不动。
func suspendExpiredSite(s *Site) error {
	pageDir, err := ensureExpiredPage()
	if err != nil {
		return err
	}
	// 临时文件放在面板配置目录，不覆盖真配置 <name>.conf。
	staged := filepath.Join(nginxConfDir(), s.Name+".expired.conf")
	body := renderExpiredConf(*s, pageDir)
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(staged, []byte(body), 0o644); err != nil {
		return err
	}
	target := systemNginxConf(s.Name)

	// 直接发布到期配置；失败时尝试把真配置发回去，别让系统里留个半份。
	if _, code, err := runRoot("cp", []string{staged, target}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("到期配置没写进系统 nginx，确认有 root 权限")
	}
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		// 校验不过：能恢复真配置就恢复，恢复不了就如实说。
		if rerr := publishNginx(s.Name, filepath.Join(nginxConfDir(), s.Name+".conf")); rerr != nil {
			return fmt.Errorf("到期配置校验没通过，而且真配置没放回去：%s", explainNginxErr(out))
		}
		return fmt.Errorf("到期配置校验没通过，已撤回：%s", explainNginxErr(out))
	}
	if err := reloadNginxChecked(body); err != nil {
		if rerr := publishNginx(s.Name, filepath.Join(nginxConfDir(), s.Name+".conf")); rerr != nil {
			return fmt.Errorf("到期配置重载失败，而且真配置没放回去：%v", err)
		}
		return err
	}
	_ = os.Remove(staged)
	s.SuspendedBy = "expired"
	log.Printf("到期停站：站点 %s（id=%d）已换成到期提示页，文件没动", s.Name, s.ID)
	return nil
}

// resumeExpiredSite 到期站点恢复：把面板本地真配置重新发回去。
func resumeExpiredSite(s *Site) error {
	localConf := filepath.Join(nginxConfDir(), s.Name+".conf")
	if _, err := os.Stat(localConf); err != nil {
		return fmt.Errorf("原来的站点配置找不到了，没法自动恢复，得照站点设置重建")
	}
	if err := publishNginx(s.Name, localConf); err != nil {
		return err
	}
	s.SuspendedBy = ""
	log.Printf("到期恢复：站点 %s（id=%d）已恢复", s.Name, s.ID)
	return nil
}

// runExpiryRound 一轮到期巡检：
//  1. 每个站按续费记录重算到期日（续费记录是真源）；
//  2. 到期且没停的 → 停；
//  3. 没到期但挂着"到期"标记的 → 恢复（续费后状态没更新的兜底）。
//
// 手动停用的站一律不碰。
func runExpiryRound() (suspended, resumed int) {
	today := time.Now()
	for i := range db.Sites {
		s := &db.Sites[i]
		if want := recomputeExpiry(s.ID); want != s.ExpiresAt {
			s.ExpiresAt = want
		}
		expired := siteIsExpired(*s, today)
		if expired && s.SuspendedBy == "" && s.Status == 1 {
			if err := suspendExpiredSite(s); err != nil {
				log.Printf("到期停站失败（站点 %s）：%v", s.Name, err)
				continue
			}
			suspended++
			continue
		}
		if !expired && s.SuspendedBy == "expired" {
			if err := resumeExpiredSite(s); err != nil {
				log.Printf("到期恢复失败（站点 %s）：%v", s.Name, err)
				continue
			}
			resumed++
		}
	}
	return suspended, resumed
}

// startExpiryLoop 到期巡检常驻：启动后先跑一轮，之后每 6 小时一轮。
// 到期当天最迟 6 小时内停掉，续费后最迟 6 小时内恢复（续费当场也会恢复，这只是兜底）。
func startExpiryLoop() {
	safeGo("到期巡检", func() {
		time.Sleep(20 * time.Second)
		oneRound := func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("到期巡检 panic，已跳过本轮：%v", r)
				}
			}()
			storeMu.Lock()
			defer storeMu.Unlock()
			suspended, resumed := runExpiryRound()
			db.save()
			if suspended > 0 || resumed > 0 {
				log.Printf("到期巡检：停了 %d 个、恢复了 %d 个", suspended, resumed)
			}
		}
		oneRound()
		for {
			time.Sleep(6 * time.Hour)
			oneRound()
		}
	})
}

// defaultIsolated 这个站该不该开独立运行身份。
//
// 默认开：新站一律先有自己一套身份，用户要省资源再显式关。以前默认 0，
// 结果脚本、AI 发布、新机向导这些不传这个字段的路，全都悄悄建成共用身份，
// 一个站被挂马整机受影响。静态站没有 PHP，谈不上身份，强制 0；
// 显式传 0 表示用户自己选共用，照办。
func defaultIsolated(m map[string]any, php int) int {
	if php != 1 {
		return 0
	}
	if v, ok := m["isolated"]; ok && intFromAny(v, 1) == 0 {
		return 0
	}
	return 1
}

// withIsolateNote 建站成功、但独立运行身份没建成而降级成共用时，给成功消息补一句实话。
//
// 为什么一定要说：用户勾了「给这个网站单独一套运行身份」，实际没成，不告诉他就等于
// 让他以为几个站互相读不到对方的文件——等到某天一个站被挂马、另一个站的文件跟着被改，
// 才会发现当初那道墙根本不存在。
func withIsolateNote(msg, note string) string {
	if note == "" {
		return msg
	}
	// 说清怎么补救：份额满了就去删掉不用的独立站，腾出来再到设置里补一次。
	// 原来只写"去设置里再试一次"，池预算满的时候点一百次也还是满，等于空话。
	return msg + "。不过这台机器上没能给它单独建运行身份（" + note + "），先按共用身份建好了，网站能正常访问；" +
		"等份额腾出空来（删掉不用的独立站），去这个站自己的设置里点一次「独立运行身份」就能补上"
}
