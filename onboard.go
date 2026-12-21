package main

// 一条龙建站：域名解析过来以后，建站、签证书、只留一个地址，一次做完。
//
// 用户的原话是"解析过来后一条龙"，但每一步都得让他能说"这个先不做"：
// 证书签不下来不该挡住建站，跳转没准备好也不该硬跳。所以这里做成
// 「三步清单 + 逐项打勾」：勾了的做，没勾的跳过，失败的只那一项标红，
// 已经建好的站一律不拆。
//
// 进度和结果同样落盘（data/onboard_job.json）。用户最在意的一句是
// "点完就没反馈，关掉页面就不知道成没成"——这条对一条龙同样适用。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------- 第一步：认领域名 ----------

type onboardHostCheck struct {
	Key    string   `json:"key"`     // apex / www
	Host   string   `json:"host"`    // 实际查的那个名字
	HostCN string   `json:"host_cn"` // 页面上显示用：中文域名翻回中文，别甩 xn--
	State  string   `json:"state"`   // point / other / none / error
	IPs    []string `json:"ips,omitempty"`
	Line   string   `json:"line"` // 一句人话，页面上直接显示
}

type onboardCheck struct {
	Domain    string           `json:"domain"`    // 台账里存的那个（ASCII）
	DomainCN  string           `json:"domain_cn"` // 页面显示用，中文域名翻回来
	Input     string           `json:"input"`     // 用户原样填的
	MainHost  string           `json:"main_host"` // 用户填的那个（决定谁是主地址）
	OtherHost string           `json:"other_host"`
	MainIsWWW bool             `json:"main_is_www"`
	Apex      onboardHostCheck `json:"apex"`
	WWW       onboardHostCheck `json:"www"`
	ApexOK    bool             `json:"apex_ok"`
	WWWOK     bool             `json:"www_ok"`
	BothOK    bool             `json:"both_ok"`
	// 域名已经被别的站用了：向导到这儿就得停，别让用户白跑一趟。
	TakenSite   string `json:"taken_site,omitempty"`
	TakenSiteID int    `json:"taken_site_id,omitempty"`
	// 这个域名本来就属于某个站：那就不该"再建一个"，应该走"给它补证书/补跳转"
	OwnSite   string `json:"own_site,omitempty"`
	OwnSiteID int    `json:"own_site_id,omitempty"`
	// 本机 80 有没有人在听。只听本机，外面能不能连进来要看安全组和备案，
	// 面板在这儿不替用户下结论。
	Port80     bool   `json:"port80"`
	Port80Line string `json:"port80_line"`
	SiteName   string `json:"site_name"` // 建议的站名
	Advice     string `json:"advice"`    // 一句话总结，页面顶部显示
	// 能不能往下走：两条都不通就别往下走，先把解析弄对
	CanGo bool `json:"can_go"`
}

// cleanDomainInput 把用户可能粘进来的整条网址收拾成纯域名。
// 小白经常连 http:// 和结尾的斜杠一起粘进来，不收拾就会当成"域名不合法"。
func cleanDomainInput(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return ""
	}
	d = strings.TrimPrefix(d, "https://")
	d = strings.TrimPrefix(d, "http://")
	if i := strings.IndexAny(d, "/?#"); i >= 0 {
		d = d[:i]
	}
	if i := strings.Index(d, ":"); i >= 0 {
		d = d[:i]
	}
	d = strings.TrimSuffix(d, ".")
	if ascii, err := domainToASCII(d); err == nil && ascii != "" {
		d = ascii
	}
	if !validDomain(d) {
		return ""
	}
	return d
}

// splitMainHost 拆出"裸域"和"带 www 的那个"，并记住用户填的是哪一个。
// 用户填 www.example.com，就说明他希望 www 是主地址，反过来也一样。
func splitMainHost(d string) (apex, wwwHost string, mainIsWWW bool) {
	hasWWW := strings.HasPrefix(d, "www.") && len(d) > 4
	if hasWWW {
		return strings.TrimPrefix(d, "www."), d, true
	}
	return d, "www." + d, false
}

// cnOr 把 xn-- 形式翻回中文，用于页面显示；翻不出来就原样给回去，绝不给空串。
func cnOr(host, fallback string) string {
	if s := domainDisplay(host); s != "" {
		return s
	}
	return fallback
}

func onboardCheckHost(key, host string) onboardHostCheck {
	it := onboardHostCheck{Key: key, Host: host, HostCN: cnOr(host, host), State: "none"}
	ips, err := resolveOnce(host, 5*time.Second)
	points := domainPointsToMe(ips, cachedPublicIP())
	it.IPs = ips
	it.State = dnsState(ips, err, points)
	switch it.State {
	case "point":
		it.Line = "已经指到这台机器，没问题"
	case "none":
		it.Line = "还查不到解析记录，这条还没加"
	case "error":
		it.Line = "查不动（DNS 没响应或超时），过一会儿再查一次"
	default:
		it.Line = "指到了 " + strings.Join(ips, "、") + "，不是这台机器"
	}
	return it
}

// port80Listening 只问"本机上 80 有没有人在听"。外面能否连进来，
// 取决于云厂商安全组、备案、CDN，面板从里面测不出来，也不该乱猜。
func port80Listening() bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:80", 800*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func siteNameExists(name string) bool {
	for _, s := range db.Sites {
		if strings.EqualFold(s.Name, name) {
			return true
		}
	}
	return false
}

// suggestSiteName 从域名推一个站名：example.com → example-com。
// 用户不用再想"站名叫啥"，想改也能改。
func suggestSiteName(apex string) string {
	// 中文域名在这里是一串 xn--，截断会截出半截乱码，不如直接给个干净短名
	if strings.Contains(strings.ToLower(apex), "xn--") {
		for i := 101; i < 999; i++ {
			cand := "web" + itoa(i)
			if !siteNameExists(cand) {
				return cand
			}
		}
		return "web"
	}
	n := strings.ToLower(strings.TrimSpace(apex))
	var b strings.Builder
	for _, c := range n {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	n = b.String()
	for strings.Contains(n, "..") {
		n = strings.ReplaceAll(n, "..", ".")
	}
	n = strings.Trim(n, ".-_")
	if len(n) > 32 {
		n = n[:32]
	}
	n = strings.Trim(n, ".-_")
	allDigit := true
	for _, c := range n {
		if c < '0' || c > '9' {
			allDigit = false
			break
		}
	}
	if n == "" {
		n = "site"
	} else if allDigit {
		n = "web" + n
	}
	if !siteNameExists(n) {
		return n
	}
	for i := 2; i < 200; i++ {
		cand := n + "-" + itoa(i)
		if len(cand) > 32 {
			cand = n[:32-len(itoa(i))-1] + "-" + itoa(i)
		}
		if !siteNameExists(cand) {
			return cand
		}
	}
	return n
}

// apiOnboardCheck 向导第一步：查两条解析、看域名有没有被占、本机 80 通不通。
func apiOnboardCheck(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("domain"))
	if raw == "" {
		errJSON(w, http.StatusBadRequest, codeBizGeneral, "先填一下域名")
		return
	}
	d := cleanDomainInput(raw)
	if d == "" {
		errJSON(w, http.StatusBadRequest, codeBizGeneral, "域名看着不对："+raw+"。只填域名本身，比如 example.com，别带 http:// 和斜杠")
		return
	}
	okJSON(w, buildOnboardCheck(d, raw), "")
}

// buildOnboardCheck 是向导第一步的判断本体，抽出来是为了能单独测：
// 两条记录分开查、分开说明，域名被占 / 已经属于某个站要分得清。
func buildOnboardCheck(d, raw string) onboardCheck {
	out := onboardCheck{Input: raw, Domain: d, DomainCN: domainDisplay(d)}
	apex, wwwHost, mainIsWWW := splitMainHost(d)
	out.MainHost, out.OtherHost, out.MainIsWWW = d, "www."+apex, mainIsWWW
	if mainIsWWW {
		out.OtherHost = apex
	}

	out.Apex = onboardCheckHost("apex", apex)
	out.WWW = onboardCheckHost("www", wwwHost)
	out.ApexOK = out.Apex.State == "point"
	out.WWWOK = out.WWW.State == "point"
	out.BothOK = out.ApexOK && out.WWWOK

	// 这两个名字有没有已经被别的站占着
	for i := range db.Sites {
		s := &db.Sites[i]
		sd := strings.ToLower(strings.TrimSpace(s.Domain))
		if sd == "" {
			continue
		}
		if strings.EqualFold(sd, d) {
			out.OwnSite, out.OwnSiteID = s.Name, s.ID
			continue
		}
		if strings.EqualFold(sd, apex) || strings.EqualFold(sd, wwwHost) {
			if s.ID != out.OwnSiteID && out.TakenSite == "" {
				out.TakenSite, out.TakenSiteID = s.Name, s.ID
			}
		}
	}

	out.Port80 = port80Listening()
	if out.Port80 {
		out.Port80Line = "本机 80 端口有服务在听（一般是 nginx），这边没问题"
	} else {
		out.Port80Line = "本机 80 端口没人听，签证书和网站访问都会打不开。先确认 nginx 起来了"
	}
	out.SiteName = suggestSiteName(apex)

	// 页面上给中文域名的人看中文，别甩一串 xn--
	apexShow, wwwShow := domainDisplay(apex), domainDisplay(wwwHost)
	if apexShow == "" {
		apexShow = apex
	}
	if wwwShow == "" {
		wwwShow = wwwHost
	}
	switch {
	case out.TakenSite != "":
		out.Advice = "这个域名已经绑在「" + out.TakenSite + "」上了。同一个域名不能给两个站用，先去那边处理，或者换个域名"
	case out.OwnSite != "":
		out.Advice = "这个域名已经属于「" + out.OwnSite + "」了，不用再建一次。直接给它补证书和地址归一就行"
	case out.BothOK:
		out.Advice = "两个名字都指过来了，可以往下走：建站、签一张管两个名字的证书、再把 www 和裸域统一成一个"
		out.CanGo = true
	case out.ApexOK || out.WWWOK:
		missing := apexShow
		if out.ApexOK {
			missing = wwwShow
		}
		out.Advice = "只指过来一个。" + missing + " 还没加解析，等会儿这条打不开、也跳不过去。可以先去加上，也可以这次先不做归一"
		out.CanGo = true
	default:
		out.Advice = "两个名字都还没指到这台机器。先去买域名的地方加两条 A 记录：" +
			apexShow + " 和 " + wwwShow + "，都填这台机器的公网 IP，等几分钟生效再来"
	}
	return out
}

// ---------- 第二步以后：真正干活 ----------

type onboardStep struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	State string `json:"state"` // wait / run / ok / fail / skip
	Note  string `json:"note,omitempty"`
	At    string `json:"at,omitempty"`
}

type onboardJobState struct {
	mu         sync.Mutex
	running    bool
	taskID     string
	domain     string
	siteName   string
	siteID     int
	mainHost   string
	otherHost  string
	doCert     bool
	doRedirect bool
	steps      []onboardStep
	ok         int // 1 全部做完 / 0 没有结果 / -1 有项没成
	stage      string
	fail       string
	startedAt  string
	finishedAt string
	// 结果
	mainURL     string
	certExpires string
	redirectOK  int // 1 生效 / 0 没做 / -1 没成
	redirectMsg string
}

type onboardJobFile struct {
	TaskID      string        `json:"task_id"`
	Running     bool          `json:"running"`
	Domain      string        `json:"domain"`
	SiteName    string        `json:"site_name"`
	SiteID      int           `json:"site_id"`
	MainHost    string        `json:"main_host"`
	OtherHost   string        `json:"other_host"`
	DoCert      bool          `json:"do_cert"`
	DoRedirect  bool          `json:"do_redirect"`
	Steps       []onboardStep `json:"steps"`
	OK          int           `json:"ok"`
	Stage       string        `json:"stage"`
	Fail        string        `json:"fail,omitempty"`
	StartedAt   string        `json:"started_at,omitempty"`
	FinishedAt  string        `json:"finished_at,omitempty"`
	MainURL     string        `json:"main_url,omitempty"`
	CertExpires string        `json:"cert_expires,omitempty"`
	RedirectOK  int           `json:"redirect_ok"`
	RedirectMsg string        `json:"redirect_msg,omitempty"`
}

const onboardJobFileName = "onboard_job.json"

var (
	onboardJob = &onboardJobState{}
	// 写盘同样串行化 + 只让最新的一份落地
	// onboardIssueCert 真正去签这张证书。测试里换成假实现：一条龙这块要验的是
	// "两个名字签不下来时怎么退"，不是 ACME 通不通。
	onboardIssueCert = issueCertificateFilesMulti

	onboardPersistMu  sync.Mutex
	onboardPersistSeq atomic.Int64
	onboardWrittenSeq atomic.Int64
)

func onboardJobPath() string { return filepath.Join(DataDir, onboardJobFileName) }

func newOnboardSteps(doCert, doRedirect bool) []onboardStep {
	steps := []onboardStep{
		{Key: "dns", Title: "再看一眼域名解析", State: stepWait},
		{Key: "build", Title: "把网站建起来", State: stepWait},
		{Key: "cert", Title: "签一张免费证书，只走 https", State: stepWait},
		{Key: "redirect", Title: "www 和不带 www 只留一个地址", State: stepWait},
	}
	if !doCert {
		steps[2].State = stepSkip
		steps[2].Note = "这次先不做，回头在「网站加密锁」里能补"
	}
	if !doRedirect {
		steps[3].State = stepSkip
		steps[3].Note = "这次先不做，回头在网站设置里能补"
	}
	return steps
}

func (b *onboardJobState) begin(req onboardRequest) bool {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return false
	}
	b.running = true
	b.taskID = randomToken()
	b.domain = req.Domain
	b.siteName = req.SiteName
	b.siteID = 0
	b.mainHost = req.MainHost
	b.otherHost = req.OtherHost
	b.doCert = req.DoCert
	b.doRedirect = req.DoRedirect
	b.steps = newOnboardSteps(req.DoCert, req.DoRedirect)
	b.ok = 0
	b.stage = "准备中"
	b.fail = ""
	b.startedAt = now()
	b.finishedAt = ""
	b.mainURL = ""
	b.certExpires = ""
	b.redirectOK = 0
	b.redirectMsg = ""
	if len(b.steps) > 0 {
		b.steps[0].State = stepRun
		b.steps[0].At = b.startedAt
	}
	b.mu.Unlock()
	b.persist()
	return true
}

func (b *onboardJobState) mark(key, state, note string) {
	b.mu.Lock()
	for i := range b.steps {
		if b.steps[i].Key == key {
			b.steps[i].State = state
			if note != "" {
				b.steps[i].Note = note
			}
			if state == stepRun || state == stepOK || state == stepFail {
				b.steps[i].At = now()
			}
			break
		}
	}
	b.mu.Unlock()
	b.persist()
}

func (b *onboardJobState) setStage(s string) {
	b.mu.Lock()
	b.stage = s
	b.mu.Unlock()
	b.persist()
}

func (b *onboardJobState) setSite(id int, name string) {
	b.mu.Lock()
	b.siteID = id
	if name != "" {
		b.siteName = name
	}
	b.mu.Unlock()
	b.persist()
}

func (b *onboardJobState) setResult(mainURL, certExpires string, redirectOK int, redirectMsg string) {
	b.mu.Lock()
	if mainURL != "" {
		b.mainURL = mainURL
	}
	if certExpires != "" {
		b.certExpires = certExpires
	}
	b.redirectOK = redirectOK
	if redirectMsg != "" {
		b.redirectMsg = redirectMsg
	}
	b.mu.Unlock()
	b.persist()
}

func (b *onboardJobState) finish(ok int, failMsg string) {
	b.mu.Lock()
	b.running = false
	b.ok = ok
	b.fail = failMsg
	b.stage = "完成"
	b.finishedAt = now()
	for i := range b.steps {
		if b.steps[i].State == stepRun {
			b.steps[i].State = stepOK
			b.steps[i].At = b.finishedAt
		}
	}
	b.mu.Unlock()
	b.persist()
}

func (b *onboardJobState) fileLocked() onboardJobFile {
	steps := make([]onboardStep, len(b.steps))
	copy(steps, b.steps)
	return onboardJobFile{
		TaskID: b.taskID, Running: b.running, Domain: b.domain, SiteName: b.siteName,
		SiteID: b.siteID, MainHost: b.mainHost, OtherHost: b.otherHost,
		DoCert: b.doCert, DoRedirect: b.doRedirect, Steps: steps, OK: b.ok,
		Stage: b.stage, Fail: b.fail, StartedAt: b.startedAt, FinishedAt: b.finishedAt,
		MainURL: b.mainURL, CertExpires: b.certExpires,
		RedirectOK: b.redirectOK, RedirectMsg: b.redirectMsg,
	}
}

func (b *onboardJobState) persist() {
	b.mu.Lock()
	f := b.fileLocked()
	b.mu.Unlock()
	data, err := json.Marshal(f)
	if err != nil {
		log.Printf("一条龙进度存不下来（%v）", err)
		return
	}
	seq := onboardPersistSeq.Add(1)
	onboardPersistMu.Lock()
	defer onboardPersistMu.Unlock()
	if seq < onboardWrittenSeq.Load() {
		return
	}
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		log.Printf("一条龙进度存不下来（%v）", err)
		return
	}
	if err := atomicWritePlain(onboardJobPath(), data, 0o600); err != nil {
		log.Printf("一条龙进度存不下来（%v）", err)
		return
	}
	onboardWrittenSeq.Store(seq)
}

func loadOnboardJob() {
	data, err := os.ReadFile(onboardJobPath())
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("上次的一条龙结果读不出来（%v）", err)
		}
		return
	}
	var f onboardJobFile
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("上次的一条龙结果格式不对，忽略（%v）", err)
		return
	}
	onboardJob.mu.Lock()
	onboardJob.taskID = f.TaskID
	onboardJob.domain = f.Domain
	onboardJob.siteName = f.SiteName
	onboardJob.siteID = f.SiteID
	onboardJob.mainHost = f.MainHost
	onboardJob.otherHost = f.OtherHost
	onboardJob.doCert = f.DoCert
	onboardJob.doRedirect = f.DoRedirect
	onboardJob.steps = f.Steps
	onboardJob.ok = f.OK
	onboardJob.stage = f.Stage
	onboardJob.fail = f.Fail
	onboardJob.startedAt = f.StartedAt
	onboardJob.finishedAt = f.FinishedAt
	onboardJob.mainURL = f.MainURL
	onboardJob.certExpires = f.CertExpires
	onboardJob.redirectOK = f.RedirectOK
	onboardJob.redirectMsg = f.RedirectMsg
	onboardJob.running = false
	interrupted := f.Running
	if interrupted {
		onboardJob.ok = -1
		onboardJob.fail = "面板重启（升级或机器重启）把这次任务打断了，没跑完。已经建好的站还在，再点一次就行"
		onboardJob.finishedAt = now()
		for i := range onboardJob.steps {
			if onboardJob.steps[i].State == stepRun {
				onboardJob.steps[i].State = stepFail
				onboardJob.steps[i].Note = "面板重启，这一步没做完"
			}
		}
	}
	onboardJob.mu.Unlock()
	if interrupted {
		log.Printf("上次的一条龙任务（%s）被重启打断，已标成失败", f.Domain)
		onboardJob.persist()
	}
}

func (b *onboardJobState) snapshot() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	steps := make([]map[string]any, 0, len(b.steps))
	for _, s := range b.steps {
		steps = append(steps, map[string]any{
			"key": s.Key, "title": s.Title, "state": s.State, "note": s.Note, "at": s.At,
		})
	}
	return map[string]any{
		"running":      b.running,
		"task_id":      b.taskID,
		"domain":       b.domain,
		"domain_cn":    cnOr(b.domain, b.domain),
		"site_name":    b.siteName,
		"site_id":      b.siteID,
		"main_host":    b.mainHost,
		"main_host_cn": cnOr(b.mainHost, b.mainHost),
		"other_host":   b.otherHost,
		"do_cert":      b.doCert,
		"do_redirect":  b.doRedirect,
		"steps":        steps,
		"ok":           b.ok,
		"stage":        b.stage,
		"fail":         b.fail,
		"started_at":   b.startedAt,
		"finished_at":  b.finishedAt,
		"main_url":     b.mainURL,
		"cert_expires": b.certExpires,
		"redirect_ok":  b.redirectOK,
		"redirect_msg": b.redirectMsg,
	}
}

// ---------- 接口 ----------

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

// ---------- 后台执行 ----------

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
