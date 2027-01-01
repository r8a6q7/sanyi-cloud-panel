package panel

// 手动 TXT 验证的三个接口：
//   POST /api/ssl/dns/start   要一条 TXT 记录（不签发）
//   POST /api/ssl/dns/finish  用户加完记录，去验证并签发
//   GET  /api/ssl/dns/check    查这些记录眼下生效没有（只查，不动状态）
//
// 为什么单独开两个接口：中间夹着"人去域名后台加记录"这一步，可能隔几分钟、
// 也可能隔一天再回来。状态落在 data/ssl_job.json 里，面板重启也还在。

import (
	"net/http"
	"strings"
)

// sslDomainAndNames 从请求里取域名和要覆盖的名字，规矩跟普通申请完全一致：
// 认 site_id、认中文域名、单站点令牌不许越界。
func sslDomainAndNames(w http.ResponseWriter, r *http.Request, m map[string]any) (string, []string, bool) {
	domain := strings.TrimSpace(strVal(m, "domain"))
	if sid := intFromAny(m["site_id"], 0); sid > 0 && domain == "" {
		var site *Site
		for i := range db.Sites {
			if db.Sites[i].ID == sid {
				site = &db.Sites[i]
				break
			}
		}
		if site == nil {
			failJSON(w, "选的那个网站已经不在了，刷新页面重选一次", 1)
			return "", nil, false
		}
		if !canTouchSite(r, site) {
			failJSON(w, "这个网站不归你管，不能给它申请证书", 1)
			return "", nil, false
		}
		if strings.TrimSpace(site.Domain) == "" {
			failJSON(w, "这个网站还没绑域名。先去「网站」里给它绑个域名，再来申请证书", 1)
			return "", nil, false
		}
		domain = site.Domain
	}
	if domain == "" {
		failJSON(w, "域名不能为空", 1)
		return "", nil, false
	}
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		failJSON(w, "域名不合法："+domain, 1)
		return "", nil, false
	}
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		if bound == "" {
			failJSON(w, "绑定的站点已经不在了，这串令牌没法用", 1)
			return "", nil, false
		}
		if !strings.EqualFold(bound, domain) {
			failJSON(w, "这串令牌只能给它绑定的站点（"+bound+"）申请证书", 1)
			return "", nil, false
		}
	}
	withWWW := true
	if v, ok := m["with_www"]; ok {
		withWWW = boolFromAny(v, true)
	}
	names := certNames(domain, withWWW)
	if bound, scoped := siteTokenBoundDomain(r); scoped {
		kept := []string{}
		for _, n := range names {
			if strings.EqualFold(n, bound) || strings.EqualFold(n, "www."+strings.ToLower(bound)) ||
				strings.EqualFold("www."+n, bound) {
				kept = append(kept, n)
			}
		}
		if len(kept) == 0 {
			kept = []string{domain}
		}
		names = kept
	}
	return domain, names, true
}

func apiSSLApplyDNS(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain, names, ok := sslDomainAndNames(w, r, m)
	if !ok {
		return
	}
	if !sslJob.begin(domain) {
		failJSON(w, "已经有一个证书在申请/续期了（"+sslJob.currentDomain()+"），等它完事再来", 1)
		return
	}
	email := strings.TrimSpace(strVal(m, "email"))
	user := sessionOf(r).Username
	go runSSLApplyDNS(domain, names, email, user)
	okJSON(w, map[string]any{"job": true, "domain": domain, "names": names},
		"正在跟 Let's Encrypt 要 TXT 记录，要回来我摆在页面上")
}

func apiSSLApplyDNSFinish(w http.ResponseWriter, r *http.Request) {
	domain, phase, running := sslJob.dnsPending()
	if domain == "" {
		failJSON(w, "现在没有在等 TXT 记录，先点一次「申请证书」", 1)
		return
	}
	if phase != "dns" && phase != "dns-failed" {
		failJSON(w, "这次申请不是 TXT 方式，等它自己跑完就行", 1)
		return
	}
	if running {
		failJSON(w, "正在验证，稍等一会儿看进度", 1)
		return
	}
	sslJob.resumeDNS()
	user := sessionOf(r).Username
	go runSSLApplyDNSFinish(domain, user)
	okJSON(w, map[string]any{"job": true, "domain": domain}, "开始验证 TXT 记录，通常十几秒到一分钟")
}

// dnsRecordsNow 抄一份"现在等的是哪几条记录"。没有记录时返回 nil。
func dnsRecordsNow() (string, string, []dnsTxtRecord) {
	sslJob.mu.Lock()
	defer sslJob.mu.Unlock()
	recs := make([]dnsTxtRecord, len(sslJob.dnsRecords))
	copy(recs, sslJob.dnsRecords)
	return sslJob.domain, sslJob.phase, recs
}

// apiSSLDNSCheck 让用户"加完先查一下生效没有"，别拿每小时只有 5 次的验证机会去盲试。
//
// 只回"我们这边查到什么"，不给结论性的"一定能过"：面板查的 DNS 跟发证机构走的
// 不一定同一条线，缓存也未必同步。真签发还是 acme.sh 说了算。
func apiSSLDNSCheck(w http.ResponseWriter, r *http.Request) {
	domain, phase, recs := dnsRecordsNow()
	if domain == "" || len(recs) == 0 {
		failJSON(w, "现在没有在等 TXT 记录。先点一次「申请免费证书」（或「换个方式签」）再查", 1)
		return
	}
	if phase != "dns" && phase != "dns-failed" {
		failJSON(w, "这次申请不是 TXT 方式，不用加记录；看上面的进度就行", 1)
		return
	}
	checks, allOK := checkDNSRecords(recs)
	msg := "两条记录都查到了，可以点「加好了，继续」"
	if !allOK {
		msg = "还没全查到。刚加完一般要等一两分钟，稍等再点一次「查一下生效了没」"
	}
	if len(checks) == 1 && allOK {
		msg = "记录查到了，可以点「加好了，继续」"
	}
	okJSON(w, map[string]any{
		"domain":       domain,
		"domain_cn":    cnOr(domain, domain),
		"phase":        phase,
		"records":      checks,
		"all_ok":       allOK,
		"checked_at":   now(),
		"msg":          msg,
		"acme_hint_zh": "面板查到不等于发证机构一定看得到，真要签发还是点「加好了，继续」",
	}, "")
}
