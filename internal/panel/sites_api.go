package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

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
