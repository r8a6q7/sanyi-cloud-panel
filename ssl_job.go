package main

import (
	"log"
	"net/http"
	"strings"
	"sync"
)

// 申请/续期证书要连 Let's Encrypt 跑 acme.sh，验 HTTP-01 文件、等签发，
// 十几秒到一分多钟都正常。以前这段整段跑在全局写锁里——用户点「申请证书」，
// 全站跟着转到签发完，别人连页面都打不开。
//
// 现在改成后台任务：点一下立刻返回，前端轮询进度。慢的签发在锁外跑，
// 只有「把证书写进台账 + 重发站点配置」这一小段才拿写锁。

type sslJobState struct {
	mu         sync.Mutex
	running    bool
	domain     string
	stage      string
	step       int // 1 准备 2 申请 3 装配置 4 完成，前端拿它画进度条
	names      []string
	fail       string
	lastDomain string
	lastMsg    string
	finishedAt string
}

var sslJob = &sslJobState{}

func (b *sslJobState) begin(domain string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return false
	}
	b.running = true
	b.domain = domain
	b.stage = "准备中"
	b.step = 1
	b.fail = ""
	b.lastDomain = ""
	b.lastMsg = ""
	b.finishedAt = ""
	return true
}

func (b *sslJobState) setStage(s string) {
	b.mu.Lock()
	b.stage = s
	b.mu.Unlock()
}

// setStep 同时更新阶段文字和进度序号。进度条靠它，别让用户盯着不动的页面等一分钟。
func (b *sslJobState) setStep(step int, s string) {
	b.mu.Lock()
	b.step = step
	b.stage = s
	b.mu.Unlock()
}

func (b *sslJobState) failWith(domain, s string) {
	b.mu.Lock()
	b.fail = s
	b.lastDomain = domain
	b.running = false
	b.finishedAt = now()
	b.mu.Unlock()
}

func (b *sslJobState) succeed(domain, msg string) {
	b.mu.Lock()
	b.lastDomain = domain
	b.lastMsg = msg
	b.running = false
	b.step = 4
	b.stage = "完成"
	b.finishedAt = now()
	b.mu.Unlock()
}

func (b *sslJobState) snapshot() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return map[string]any{
		"running":     b.running,
		"domain":      b.domain,
		"stage":       b.stage,
		"step":        b.step,
		"fail":        b.fail,
		"last_domain": b.lastDomain,
		"last_msg":    b.lastMsg,
		"finished_at": b.finishedAt,
	}
}

// apiSSLStatus 给前端轮询。
func apiSSLStatus(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到证书申请的进度")
		return
	}
	okJSON(w, sslJob.snapshot(), "")
}

// runSSLApply 后台申请证书。
func runSSLApply(domain string, names []string, email, user string) {
	// 后台 goroutine 要自己接住 panic，否则进程崩、sslJob 状态卡死
	defer func() {
		if r := recover(); r != nil {
			log.Printf("证书申请任务 panic（%s）: %v", domain, r)
			sslJob.failWith(domain, "证书申请出了内部错误，已自动停下，看面板日志排查")
		}
	}()
	sslJob.setStep(2, "正在向 Let's Encrypt 申请（要连外网，可能要等一会儿）")
	if len(names) == 0 {
		names = []string{domain}
	}
	cert, err := issueCertificateFilesMulti(names, email)
	if err != nil {
		storeMu.Lock()
		db.logOp(user, "申请证书失败", domain)
		storeMu.Unlock()
		sslJob.failWith(domain, err.Error())
		return
	}

	sslJob.setStep(3, "证书拿到了，正在装到面板并重发站点配置")
	storeMu.Lock()
	upsertCert(cert)
	db.logOp(user, "申请证书", domain)
	// 证书可能同时覆盖几个名字，每个名字下面的站都要重发配置：
	// 只刷主域名的话，绑 www 的那个站还拿着旧配置，https 照样打不开。
	var rerr error
	for _, d := range cert.Domains {
		if e := refreshSiteConfsForDomain(d); e != nil && rerr == nil {
			rerr = e
		}
	}
	if len(cert.Domains) == 0 {
		rerr = refreshSiteConfsForDomain(cert.Domain)
	}
	storeMu.Unlock()

	if rerr != nil {
		sslJob.failWith(domain, "证书申请成功、文件也装好了，但站点配置重发失败（"+rerr.Error()+"）。去「我的网站」把这个站保存一次，或重启面板，就会接上")
		return
	}
	done := cert.Domain
	if len(cert.Domains) > 1 {
		done = strings.Join(cert.Domains, " 和 ")
	}
	tail := " 现在能访问了"
	if len(cert.Domains) > 1 {
		tail = " 现在都能访问了"
	}
	sslJob.succeed(domain, "证书申请成功，已经装好。https://"+done+tail)
}

// runSSLRenew 后台续期。
func runSSLRenew(domain string, force bool, user string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("证书续期任务 panic（%s）: %v", domain, r)
			sslJob.failWith(domain, "证书续期出了内部错误，已自动停下，看面板日志排查")
		}
	}()
	sslJob.setStage("正在续期（要连外网）")
	skipped, err := renewCertificateFiles(domain, force)
	if err != nil {
		storeMu.Lock()
		db.logOp(user, "续期证书失败", domain)
		storeMu.Unlock()
		sslJob.failWith(domain, err.Error())
		return
	}
	if skipped {
		// 证书还没到期，acme 按规矩不续。这不是失败，别让用户以为出事了
		storeMu.Lock()
		until := ""
		for _, c := range db.Certs {
			if strings.EqualFold(c.Domain, domain) {
				until = c.ValidTo
			}
		}
		storeMu.Unlock()
		msg := "这张证书还没到该续的时候，面板和 acme 都没动它。"
		if until != "" {
			msg += "现在这张有效期到 " + until + "，到期前 30 天左右会自动续。"
		}
		msg += "想现在就换一张新的，点「强制续期」。"
		sslJob.succeed(domain, msg)
		return
	}
	sslJob.setStage("续好了，正在重发站点配置")
	storeMu.Lock()
	_ = upsertRenewedCert(domain)
	db.logOp(user, "续期证书", domain)
	// 续期后的名单可能比上次更全（比如这次才带上 www），
	// 名单里的名字都要重发一遍，绑 www 的那个站才会接上新证书。
	renewNames := []string{domain}
	for _, c := range db.Certs {
		if strings.EqualFold(c.Domain, domain) && len(c.Domains) > 0 {
			renewNames = append([]string{domain}, c.Domains...)
			break
		}
	}
	var rerr error
	for _, n := range renewNames {
		if e := refreshSiteConfsForDomain(n); e != nil && rerr == nil {
			rerr = e
		}
	}
	storeMu.Unlock()
	if rerr != nil {
		sslJob.failWith(domain, "证书续期成功了，但站点配置重发失败（"+rerr.Error()+"），重载一次 nginx 就好")
		return
	}
	sslJob.succeed(domain, "证书已续期。新证书有效期已经更新")
}
