package panel

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

func runOnboard(req onboardRequest, user string) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("一条龙任务 panic（%s）: %v", req.Domain, rec)
			onboardJob.finish(-1, "建站过程中出了内部错误，已自动停下。已经建好的部分还在，看面板日志排查")
		}
	}()

	// 1) 再核一次解析：向导页面可能开了一会儿，DNS 也许刚好生效
	onboardJob.setStage("正在核对域名解析")
	onboardJob.mark("dns", stepRun, "")
	apex, _, _ := splitMainHost(req.Domain)
	apexChk := onboardCheckHost("apex", apex)
	wwwChk := onboardCheckHost("www", "www."+apex)
	dnsNote := apexChk.HostCN + "：" + apexChk.Line + "；" + wwwChk.HostCN + "：" + wwwChk.Line
	onboardJob.mark("dns", stepOK, dnsNote)

	// 2) 建站（除非是给已有站补做）
	onboardJob.setStage("正在建网站")
	onboardJob.mark("build", stepRun, "")
	siteID := req.existingSiteID
	siteName := req.SiteName
	if siteID > 0 {
		onboardJob.mark("build", stepOK, "站已经有了（"+siteName+"），这次不重建")
	} else {
		root := filepath.Join(NginxWebRoot, siteName)
		// 建站最慢的是发布：写配置、nginx -t、reload，再等 400ms 确认真起来了。
		// 这半秒不能占着全局写锁——一条龙虽然跑在后台，可它一占锁，用户同时在
		// 面板上刷页面、点别的，全得在门口等着。
		// 做法跟手点建站一样：读锁里算归属人 → 锁外建目录发配置 → 写锁里记台账。
		storeMu.RLock()
		ownerID := ownerIDOf(user)
		storeMu.RUnlock()
		d := siteDraft{name: siteName, domain: req.Domain, root: root, port: 80, owner: ownerID}
		id, why := onboardBuildSite(d, user)
		if why != "" {
			onboardJob.mark("build", stepFail, why)
			onboardJob.finish(-1, "网站没建起来："+why)
			return
		}
		siteID = id
		onboardJob.setSite(id, siteName)
		onboardJob.mark("build", stepOK, "目录、配置、日志都就位了")
	}
	shown := domainDisplay(req.Domain)
	if shown == "" {
		shown = req.Domain
	}
	onboardJob.setResult("http://"+shown+"/", "", 0, "")

	// 3) 签证书：一张证书管两个名字，跳转才有意义
	certOK := false
	certSingle := "" // 只签了主名时，记下那句"为什么"
	if req.DoCert {
		onboardJob.setStage("正在申请证书（要连外网，通常十几秒到一分钟）")
		onboardJob.mark("cert", stepRun, "")
		cert, single, note, err := onboardSignCert(apex, req.MainHost, req.OtherHost, req.Email)
		if single {
			certSingle = note
		}
		if err != nil {
			storeMu.Lock()
			db.logOp(user, "一条龙申请证书失败", req.Domain)
			storeMu.Unlock()
			onboardJob.mark("cert", stepFail, err.Error())
		} else {
			storeMu.Lock()
			upsertCert(cert)
			db.logOp(user, "一条龙申请证书", req.Domain)
			for _, d := range cert.Domains {
				_ = refreshSiteConfsForDomain(d)
			}
			if len(cert.Domains) == 0 {
				_ = refreshSiteConfsForDomain(cert.Domain)
			}
			storeMu.Unlock()
			certOK = true
			okNote := "有效期到 " + cert.ValidTo
			if certSingle != "" {
				// 证书这一项算成了，但得让人知道"为什么只锁住一个地址"
				okNote = "有效期到 " + cert.ValidTo + "；只锁了 " + cnOr(req.MainHost, req.MainHost) + " 这一个地址"
			}
			onboardJob.mark("cert", stepOK, okNote)
			onboardJob.setResult("", cert.ValidTo, 0, "")
			onboardJob.setResult("https://"+req.MainHost, "", 0, "")

		}
	}

	// 4) 只留一个地址 + 强制 https。
	// 没证书不开：硬跳过去浏览器甩一串警告，比不跳还糟（跟站点开关一个口径）。
	redirectDone := false
	if req.DoRedirect {
		onboardJob.setStage("正在把两个地址合成一个")
		onboardJob.mark("redirect", stepRun, "")
		if !certOK {
			onboardJob.mark("redirect", stepSkip, "这次没签成证书，先不跳。没证书跳过去，浏览器会报不安全")
		} else if certSingle != "" {
			// 只签了主名：跳过去另一半没有锁，浏览器的"不安全"比不跳还吓人。
			// 这一步**故意不做**，而且要说清"补什么才能做"，不是含糊过去。
			onboardJob.mark("redirect", stepSkip, "这次证书只锁了 "+cnOr(req.MainHost, req.MainHost)+
				" 一个地址，跳过去另一半会提示不安全，所以先不归一。等另一条解析指过来，补一张管两个名字的证书再开")
		} else if !certCoversHost(req.MainHost) || !certCoversHost(req.OtherHost) {
			onboardJob.mark("redirect", stepSkip, "证书没同时管两个名字，跳过去另一半会提示不安全。先不跳")
		} else {
			dir := 1
			if !req.MainIsWWW() {
				dir = 2
			}
			// 发配置（nginx -t / reload / 等 400ms 验真）不在全局写锁里做：
			// 一条龙这会儿已经建完站了，用户在面板上到处点，不能让他陪着这半秒等。
			rerr := onboardApplyRedirect(siteID, dir, user)
			if rerr != nil {
				onboardJob.mark("redirect", stepFail, "没改成："+rerr.Error())
				onboardJob.setResult("", "", -1, "没改成："+rerr.Error())
			} else {
				time.Sleep(300 * time.Millisecond)
				ok, why := verifyRedirect(req.MainHost, req.OtherHost, 80)
				if ok {
					redirectDone = true
					msg := "访问 " + cnOr(req.OtherHost, req.OtherHost) + " 已经会自动跳到 " + cnOr(req.MainHost, req.MainHost) + "，http 也统一走 https"
					onboardJob.setResult("https://"+req.MainHost, "", 1, msg)
					onboardJob.mark("redirect", stepOK, "已经生效")
				} else {
					onboardJob.setResult("", "", -1, "配置写好了，但本机试跳没成功："+why)
					onboardJob.mark("redirect", stepFail, "本机试跳没成功："+why)
				}
			}
		}
	}

	// 4.5) 把 WordPress 库里记的站点地址对齐。
	// 一条龙把域名、https、地址归一这几样刚定下来，库里要是还记着 IP:端口，
	// 访客一打开就被 WordPress 301 甩回去——证书白签、归一白设。
	addrNote := ""
	storeMu.RLock()
	var siteSnap Site
	siteFound := false
	for i := range db.Sites {
		if db.Sites[i].ID == siteID {
			siteSnap = db.Sites[i]
			siteFound = true
			break
		}
	}
	storeMu.RUnlock()
	if siteFound {
		changed, note := syncWordPressForSite(siteSnap)
		if changed {
			storeMu.Lock()
			db.logOp(user, "同步 WordPress 地址", siteSnap.Name)
			storeMu.Unlock()
		} else if note != "" {
			addrNote = "另外：" + note
		}
	}

	// 5) 收尾
	storeMu.Lock()
	db.logOp(user, "一条龙建站", req.Domain+" → "+siteName)
	storeMu.Unlock()
	tail := ""
	if addrNote != "" {
		tail = "。" + addrNote
	}
	switch {
	case !certOK && req.DoCert:
		onboardJob.finish(-1, "网站建好了，但证书没签下来（原因在上面那一步）。站能访问，只是还是 http；去「网站加密锁」再点一次就行——要是老是说 80 端口连不上，那儿有个「换个方式签（加 TXT 记录）」的按钮，不碰 80 端口也能签"+tail)
	case certSingle != "" && req.DoRedirect:
		// 站已经能 https 打开了，只是两个地址没能合成一个：这不是故障，是缺一条解析。
		// 按"做成了"收尾，但把该补的那句话原样交出去，别让人以为归一悄悄成功了。
		onboardJob.finish(1, "网站和 https 都好了。地址归一这次先没做："+certSingle+tail)
	case !redirectDone && req.DoRedirect && certOK:
		onboardJob.finish(-1, "网站和证书都好了，只有地址归一没成（原因在上面那一步）。两个地址现在都能打开，不影响用"+tail)
	default:
		onboardJob.finish(1, tail)
	}
}

// onboardSignCert 签一条龙这张证书。
//
// 正常情况下一次签两个名字（裸域 + www）：地址归一要用同一张证书，不然跳过去另一半会报不安全。
// 但 ACME 是把这张证书上的**每个名字都验一遍**，只要另一条解析还没指到这台机器，
// 整张证书会一起失败——用户等了一分钟，最后站还是纯 http，比不签还让人上火。
// 所以整单失败时退一步只签主名：站先能 https 打开，等解析补齐了再去补一张管两个名字的。
//
// 返回：证书、是不是"只签了主名"、只签主名时要原样告诉用户的那句话、错误。
func onboardSignCert(apex, mainHost, otherHost, email string) (*SSLCert, bool, string, error) {
	names := certNames(apex, true)
	cert, err := onboardIssueCert(names, email)
	if err == nil {
		return cert, false, "", nil
	}
	if len(names) <= 1 {
		return nil, false, "", err
	}
	one, err2 := onboardIssueCert([]string{mainHost}, email)
	if err2 != nil {
		return nil, false, "", errors.New("签两个名字没成：" + err.Error() + "；退回只签主名也没成：" + err2.Error())
	}
	note := "另一条解析（" + cnOr(otherHost, otherHost) + "）还没指到这台机器，这次只签了 " +
		cnOr(mainHost, mainHost) + "。等那条解析加好，去「网站加密锁」补一张管两个名字的，再回来开地址归一"
	return one, true, note, nil
}

// onboardBuildSite 是"一条龙"里的建站这一步。锁外建目录、发配置、等验真，
// 写锁里记台账——跟手点建站、一键 WordPress 是同一套（都走 publishSiteDraft）。
// 返回站点 id 和非空的失败原因。
func onboardBuildSite(d siteDraft, user string) (int, string) {
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()
	return publishSiteDraft(d, user, "新增站点", func() string {
		for _, site := range db.Sites {
			if strings.EqualFold(site.Name, d.name) {
				return "已经有一个叫「" + site.Name + "」的网站了，这次没重复建，去网站列表看看是不是已经好了"
			}
		}
		if d.domain != "" {
			if dw := domainTaken(d.domain, 0); dw != "" {
				return dw
			}
		}
		return ""
	})
}

// onboardApplyRedirect 把"强制 https + 只留一个地址"落进站点配置和台账。
// 发布那一段（nginx -t / reload / 等 400ms 验真）在全局写锁外面做，
// 锁里只做"复核这半秒没人动过 → 记两个开关"。
func onboardApplyRedirect(siteID, dir int, user string) error {
	storeMu.RLock()
	base := Site{}
	found := false
	for i := range db.Sites {
		if db.Sites[i].ID == siteID {
			base = db.Sites[i]
			found = true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		return fmt.Errorf("这个站刚才被删掉了，跳转设置没落账")
	}
	want := base
	want.ForceHTTPS = 1
	want.PreferWWW = dir
	siteCreateMu.Lock()
	rerr := republishSiteConf(want)
	conflictCur := Site{}
	if rerr == nil {
		storeMu.Lock()
		idx := -1
		for i := range db.Sites {
			if db.Sites[i].ID == siteID {
				idx = i
				break
			}
		}
		switch {
		case idx < 0:
			rerr = fmt.Errorf("这个站刚才被删掉了，跳转设置没落账")
		case db.Sites[idx] != base:
			// 这半秒有人改过它：我刚发的配置跟台账对不上，记下来，放锁后按台账重发一遍。
			conflictCur = db.Sites[idx]
			rerr = fmt.Errorf("这个站刚才在别处被改过，跳转设置没落账，刷新再点一次")
		default:
			db.Sites[idx].ForceHTTPS = 1
			db.Sites[idx].PreferWWW = dir
			db.save()
			db.logOp(user, "开强制https与地址归一", base.Name)
		}
		storeMu.Unlock()
	}
	siteCreateMu.Unlock()
	if conflictCur.Name != "" {
		_ = republishSiteConf(conflictCur)
	}
	return rerr
}

// MainIsWWW 用户填的是带 www 的那个，说明他希望 www 当主地址。
func (r onboardRequest) MainIsWWW() bool {
	return strings.HasPrefix(r.MainHost, "www.") && len(r.MainHost) > 4
}

// ownerIDOf 建站时把站归到操作人名下，跟手点建站一个口径。
func ownerIDOf(username string) int {
	if db == nil {
		return 0
	}
	for i := range db.Users {
		if db.Users[i].Username == username {
			return db.Users[i].ID
		}
	}
	return 0
}

// 试跳的重试节奏。测试里会调小，省得每个用例等三秒。
var (
	verifyRedirectTries = 8
	verifyRedirectDelay = 400 * time.Millisecond
)

// verifyRedirect 在本机试一下跳转灵不灵：直接连 127.0.0.1:80，带上"另一个名字"的
// Host，看回的是不是 301 到主地址。这样"跳转生效"不是我们嘴上说的，是真试过的。
//
// 为什么要试好几遍：nginx 平滑重载之后，老 worker 还会用旧配置接一小会儿请求。
// 配置刚写完就试，很可能读到"没跳"的旧结果——真机上就这么误报过一次：
// 面板说"本机试跳没成功"，其实过一秒再打开浏览器，跳得好好的。
// 所以第一次没成不算数，最多试 8 次、每次隔 400 毫秒。
func verifyRedirect(canonHost, otherHost string, port int) (bool, string) {
	if otherHost == "" || canonHost == "" {
		return false, "两个名字还没齐"
	}
	why := ""
	for i := 0; i < verifyRedirectTries; i++ {
		if i > 0 {
			time.Sleep(verifyRedirectDelay)
		}
		ok, w := verifyRedirectOnce(canonHost, otherHost, port)
		if ok {
			return true, ""
		}
		why = w
	}
	return false, why
}

// verifyRedirectOnce 试一次，见 verifyRedirect 的说明。
func verifyRedirectOnce(canonHost, otherHost string, port int) (bool, string) {
	if port <= 0 {
		port = 80
	}
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+itoa(port)+"/", nil)
	if err != nil {
		return false, "本机试跳没发出去（" + err.Error() + "）"
	}
	req.Host = otherHost
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, "本机 80 没回应（" + err.Error() + "）"
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return false, "访问 " + cnOr(otherHost, otherHost) + " 返回 " + itoa(resp.StatusCode) + "，没有跳"
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, canonHost) {
		return false, "跳到了 " + loc + "，不是 " + cnOr(canonHost, canonHost)
	}
	return true, ""
}
