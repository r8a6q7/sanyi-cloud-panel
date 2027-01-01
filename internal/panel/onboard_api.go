package panel

import (
	"net/http"
	"strings"
)

type onboardRequest struct {
	Domain     string
	SiteName   string
	MainHost   string
	OtherHost  string
	DoCert     bool
	DoRedirect bool
	Email      string
	// existingSiteID 大于 0 表示"给已有站补做证书/归一"，不重建站
	existingSiteID int
}

func apiOnboardStatus(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到建站进度")
		return
	}
	okJSON(w, onboardJob.snapshot(), "")
}

func apiOnboardRun(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := cleanDomainInput(strVal(m, "domain"))
	if domain == "" {
		failJSON(w, "域名看着不对，只填域名本身，比如 example.com", 1)
		return
	}
	name := strings.TrimSpace(strVal(m, "site_name"))
	if name == "" {
		name = suggestSiteName(strings.TrimPrefix(domain, "www."))
	}
	if !safeToken(name) || strings.HasPrefix(name, ".") || strings.Contains(name, "..") || len([]rune(name)) > 32 {
		failJSON(w, "网站名只能用字母、数字、点、横线、下划线，32 个字以内", 1)
		return
	}
	apex, _, mainIsWWW := splitMainHost(domain)
	other := "www." + apex
	if mainIsWWW {
		other = apex
	}

	doCert := boolFromAny(m["do_cert"], true)
	doRedirect := boolFromAny(m["do_redirect"], true)
	email := strings.TrimSpace(strVal(m, "email"))
	if email != "" {
		if !strings.Contains(email, "@") {
			failJSON(w, "邮箱格式不对："+email, 1)
			return
		}
	}

	// 域名占用再核一次：向导页面开着的时候，别的地方可能已经把域名绑走了
	if why := domainTaken(domain, 0); why != "" {
		failJSON(w, why, 1)
		return
	}
	if name != "" && siteNameExists(name) {
		failJSON(w, "网站名「"+name+"」已经用过了，换一个", 1)
		return
	}

	// 证书那边正在跑就先等着：两路同时跑 acme.sh 会互相踩验证文件
	sslJob.mu.Lock()
	sslBusy := sslJob.running
	sslJob.mu.Unlock()
	if sslBusy {
		failJSON(w, "「网站加密锁」那边正在申请证书，等它跑完再来（大概一分钟）", 1)
		return
	}

	req := onboardRequest{
		Domain: domain, SiteName: name, MainHost: domain, OtherHost: other,
		DoCert: doCert, DoRedirect: doRedirect, Email: email,
	}
	if !onboardJob.begin(req) {
		failJSON(w, "已经有一条龙任务在跑了，等它完事再来", 1)
		return
	}
	user := sessionOf(r).Username
	go runOnboard(req, user)
	okJSON(w, map[string]any{"job": true, "domain": domain, "site_name": name},
		"开始了。整个过程会在页面上一步一步打勾，不用守着")
}

// apiOnboardRepair 给"域名已经属于某个站"的情况补做证书/归一，
// 不再重复建站。域名已在台账里是老用户最常遇到的场景。
func apiOnboardRepair(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := cleanDomainInput(strVal(m, "domain"))
	if domain == "" {
		failJSON(w, "域名看着不对", 1)
		return
	}
	var site *Site
	for i := range db.Sites {
		if strings.EqualFold(strings.TrimSpace(db.Sites[i].Domain), domain) {
			site = &db.Sites[i]
			break
		}
	}
	if site == nil {
		failJSON(w, "台账里没有绑这个域名的站，先走一遍建站", 1)
		return
	}
	apex, _, mainIsWWW := splitMainHost(domain)
	other := "www." + apex
	if mainIsWWW {
		other = apex
	}
	req := onboardRequest{
		Domain: domain, SiteName: site.Name, MainHost: domain, OtherHost: other,
		DoCert: boolFromAny(m["do_cert"], true), DoRedirect: boolFromAny(m["do_redirect"], true),
		Email: strings.TrimSpace(strVal(m, "email")), existingSiteID: site.ID,
	}
	sslJob.mu.Lock()
	sslBusy := sslJob.running
	sslJob.mu.Unlock()
	if sslBusy {
		failJSON(w, "「网站加密锁」那边正在申请证书，等它跑完再来", 1)
		return
	}
	if !onboardJob.begin(req) {
		failJSON(w, "已经有一条龙任务在跑了，等它完事再来", 1)
		return
	}
	onboardJob.setSite(site.ID, site.Name)
	user := sessionOf(r).Username
	go runOnboard(req, user)
	okJSON(w, map[string]any{"job": true, "domain": domain, "site_name": site.Name},
		"开始了，这次只补证书和地址归一，不会动网站内容")
}
