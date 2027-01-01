package panel

import (
	"encoding/json"
	"errors"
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

// 申请/续期证书要连 Let's Encrypt 跑 acme.sh，验 HTTP-01 文件、等签发，
// 十几秒到一分多钟都正常。以前这段整段跑在全局写锁里——用户点「申请证书」，
// 全站跟着转到签发完，别人连页面都打不开。
//
// 现在改成后台任务：点一下立刻返回，前端轮询进度。慢的签发在锁外跑，
// 只有「把证书写进台账 + 重发站点配置」这一小段才拿写锁。
//
// 进度和结果都落盘（data/ssl_job.json）：以前只在内存里，用户点完就把页面关了，
// 过一会儿回来什么也看不到；面板一重启（升级就是重启）更是连"上次成没成"都查不到。

// 五个步骤的固定顺序。前端照这个顺序画小圆点，key 用来对上号，
// 用户看到的每一步都有明确的"没开始 / 正在做 / 成了 / 没成"。
var sslStepDefs = []struct{ Key, Title string }{
	{"dns", "查域名解析"},
	{"issue", "向 Let's Encrypt 申请"},
	{"fetch", "拿回证书"},
	{"record", "记进面板台账"},
	{"reload", "让网站用上新证书"},
}

const (
	stepWait = "wait"
	stepRun  = "run"
	stepOK   = "ok"
	stepFail = "fail"
	stepSkip = "skip"
)

type sslStepState struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
	At    string `json:"at,omitempty"`
}

type sslJobState struct {
	mu         sync.Mutex
	running    bool
	domain     string
	stage      string
	step       int // 1..5，正在做第几步（前端画进度条用）
	names      []string
	fail       string
	lastDomain string
	lastMsg    string
	finishedAt string
	startedAt  string
	taskID     string
	expiresAt  string // 这次签下来的证书到期日，结果卡片直接显示
	ok         int    // 1 成功 / -1 失败 / 0 还没有结果
	steps      []sslStepState
	// 手动 TXT 验证（80 端口连不进来时才用）：
	// phase 为空是正常流程；"dns" 表示已经要到 TXT 记录，正等用户去域名后台加上。
	// 这时候 running 是 false——我们没在跑，是在等人家动手。
	phase      string
	dnsRecords []dnsTxtRecord
	email      string
}

var sslJob = &sslJobState{}

// 落盘用的结构。只存该跨进程活下来的东西：结果、每步状态、生成的 id。
type sslJobFile struct {
	TaskID     string         `json:"task_id"`
	Running    bool           `json:"running"`
	Domain     string         `json:"domain"`
	Names      []string       `json:"names,omitempty"`
	Step       int            `json:"step"`
	Steps      []sslStepState `json:"steps"`
	OK         int            `json:"ok"`
	Fail       string         `json:"fail,omitempty"`
	LastDomain string         `json:"last_domain,omitempty"`
	LastMsg    string         `json:"last_msg,omitempty"`
	StartedAt  string         `json:"started_at,omitempty"`
	FinishedAt string         `json:"finished_at,omitempty"`
	ExpiresAt  string         `json:"expires_at,omitempty"`
	// 手动 TXT 模式：等用户加记录时要跨重启活着，否则一升级就得重新要记录
	Phase      string         `json:"phase,omitempty"`
	DNSRecords []dnsTxtRecord `json:"dns_records,omitempty"`
	Email      string         `json:"email,omitempty"`
}

const sslJobFileName = "ssl_job.json"

// 写盘串行化：状态变化很密（每步一次），两次写盘可能撞在一起，
// 靠 seq 只让最新的一份落地，避免"后写的内容先落、旧内容把新内容盖回去"。
var (
	sslPersistMu  sync.Mutex
	sslPersistSeq atomic.Int64
	sslWrittenSeq atomic.Int64
)

func sslJobPath() string { return filepath.Join(DataDir, sslJobFileName) }

func newSSLSteps() []sslStepState {
	out := make([]sslStepState, 0, len(sslStepDefs))
	for _, d := range sslStepDefs {
		out = append(out, sslStepState{Key: d.Key, Title: d.Title, State: stepWait})
	}
	return out
}

func (b *sslJobState) begin(domain string) bool {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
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
	b.expiresAt = ""
	b.ok = 0
	b.startedAt = now()
	b.taskID = randomToken()
	b.names = nil
	b.steps = newSSLSteps()
	b.phase = ""
	b.dnsRecords = nil
	if len(b.steps) > 0 {
		b.steps[0].State = stepRun
		b.steps[0].At = b.startedAt
	}
	b.mu.Unlock()
	b.persist()
	return true
}

func (b *sslJobState) setStage(s string) {
	b.mu.Lock()
	b.stage = s
	b.mu.Unlock()
	b.persist()
}

// setStep 同时更新阶段文字和进度序号。进度条靠它，别让用户盯着不动的页面等一分钟。
func (b *sslJobState) setStep(step int, s string) {
	b.mu.Lock()
	b.step = step
	b.stage = s
	if len(b.steps) > 0 {
		for i := range b.steps {
			if b.steps[i].State == stepRun {
				b.steps[i].State = stepOK
				if b.steps[i].At == "" {
					b.steps[i].At = now()
				}
			}
		}
		if step >= 1 && step <= len(b.steps) {
			if b.steps[step-1].State != stepOK {
				b.steps[step-1].State = stepRun
				b.steps[step-1].At = now()
			}
		}
	}
	b.mu.Unlock()
	b.persist()
}

// markStep 单独给某一步打状态和说明。查解析那步不阻断流程，
// 只把"看到了什么"记下来，失败时用户才知道该看哪儿。
func (b *sslJobState) markStep(step int, state, note string) {
	b.mu.Lock()
	if step >= 1 && step <= len(b.steps) {
		b.steps[step-1].State = state
		b.steps[step-1].Note = note
		if state == stepOK || state == stepFail {
			b.steps[step-1].At = now()
		}
	}
	b.mu.Unlock()
	b.persist()
}

// setExpiry 记下这次签下来的证书到期日。
func (b *sslJobState) setExpiry(s string) {
	b.mu.Lock()
	b.expiresAt = s
	b.mu.Unlock()
	b.persist()
}

func (b *sslJobState) failWith(domain, s string) {
	b.mu.Lock()
	b.fail = s
	b.lastDomain = domain
	b.running = false
	b.finishedAt = now()
	b.ok = -1
	for i := range b.steps {
		if b.steps[i].State == stepRun {
			b.steps[i].State = stepFail
			b.steps[i].At = b.finishedAt
		}
	}
	b.step = 0
	b.mu.Unlock()
	b.persist()
}

func (b *sslJobState) succeed(domain, msg string) {
	b.mu.Lock()
	b.lastDomain = domain
	b.lastMsg = msg
	b.running = false
	b.step = len(b.steps)
	b.stage = "完成"
	b.finishedAt = now()
	b.ok = 1
	for i := range b.steps {
		if b.steps[i].State != stepOK {
			b.steps[i].State = stepOK
			b.steps[i].At = b.finishedAt
		}
	}
	b.mu.Unlock()
	b.persist()
}

func (b *sslJobState) fileLocked() sslJobFile {
	steps := make([]sslStepState, len(b.steps))
	copy(steps, b.steps)
	names := make([]string, len(b.names))
	copy(names, b.names)
	return sslJobFile{
		TaskID: b.taskID, Running: b.running, Domain: b.domain, Names: names,
		Step: b.step, Steps: steps, OK: b.ok, Fail: b.fail,
		LastDomain: b.lastDomain, LastMsg: b.lastMsg,
		StartedAt: b.startedAt, FinishedAt: b.finishedAt, ExpiresAt: b.expiresAt,
		Phase: b.phase, DNSRecords: b.dnsRecords, Email: b.email,
	}
}

// persist 把当前状态写进 data/ssl_job.json。写不进去只记日志：
// 结果丢了最多让用户多点一次，不能因为磁盘问题把整个申请流程打断。
func (b *sslJobState) persist() {
	b.mu.Lock()
	f := b.fileLocked()
	b.mu.Unlock()
	data, err := json.Marshal(f)
	if err != nil {
		log.Printf("证书进度存不下来（%v）", err)
		return
	}
	seq := sslPersistSeq.Add(1)
	sslPersistMu.Lock()
	defer sslPersistMu.Unlock()
	if seq < sslWrittenSeq.Load() {
		return
	}
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		log.Printf("证书进度存不下来（%v）", err)
		return
	}
	if err := atomicWritePlain(sslJobPath(), data, 0o600); err != nil {
		log.Printf("证书进度存不下来（%v）", err)
		return
	}
	sslWrittenSeq.Store(seq)
}

// loadSSLJob 启动时把上次的结果读回来。上一个进程跑到一半被打断（升级、重启、
// 断电）时，内存里的 running 已经不存在了，这里必须把它标成"被打断"，
// 否则页面上永远停在一个不动的进度条，用户以为还在跑。
func loadSSLJob() {
	data, err := os.ReadFile(sslJobPath())
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("上次的证书申请结果读不出来（%v）", err)
		}
		return
	}
	var f sslJobFile
	if err := json.Unmarshal(data, &f); err != nil {
		log.Printf("上次的证书申请结果格式不对，忽略（%v）", err)
		return
	}
	sslJob.mu.Lock()
	sslJob.taskID = f.TaskID
	sslJob.domain = f.Domain
	sslJob.names = f.Names
	sslJob.step = f.Step
	sslJob.steps = f.Steps
	sslJob.ok = f.OK
	sslJob.fail = f.Fail
	sslJob.lastDomain = f.LastDomain
	sslJob.lastMsg = f.LastMsg
	sslJob.startedAt = f.StartedAt
	sslJob.finishedAt = f.FinishedAt
	sslJob.expiresAt = f.ExpiresAt
	sslJob.phase = f.Phase
	sslJob.dnsRecords = f.DNSRecords
	sslJob.email = f.Email
	sslJob.running = false
	if len(sslJob.steps) == 0 {
		sslJob.steps = newSSLSteps()
	}
	interrupted := f.Running
	if interrupted {
		sslJob.ok = -1
		sslJob.fail = "面板重启（升级或机器重启）把这次申请打断了，没跑完。再点一次「申请证书」就行"
		sslJob.finishedAt = now()
		sslJob.stage = "被打断"
		sslJob.phase = ""
		sslJob.dnsRecords = nil
		for i := range sslJob.steps {
			if sslJob.steps[i].State == stepRun {
				sslJob.steps[i].State = stepFail
				sslJob.steps[i].Note = "面板重启，这一步没做完"
			}
		}
	}
	sslJob.mu.Unlock()
	if interrupted {
		log.Printf("上次的证书申请（%s）被重启打断，已标成失败", f.Domain)
		sslJob.persist()
	}
}

func (b *sslJobState) snapshot() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	steps := make([]map[string]any, 0, len(b.steps))
	for _, s := range b.steps {
		steps = append(steps, map[string]any{
			"key": s.Key, "title": s.Title, "state": s.State, "note": s.Note, "at": s.At,
		})
	}
	return map[string]any{
		"running":        b.running,
		"task_id":        b.taskID,
		"domain":         b.domain,
		"domain_cn":      cnOr(b.domain, b.domain),
		"stage":          b.stage,
		"step":           b.step,
		"steps":          steps,
		"ok":             b.ok,
		"fail":           b.fail,
		"next_hint":      sslNextHint(b.fail),
		"last_domain":    b.lastDomain,
		"last_domain_cn": cnOr(b.lastDomain, b.lastDomain),
		"last_msg":       b.lastMsg,
		"started_at":     b.startedAt,
		"finished_at":    b.finishedAt,
		"expires_at":     b.expiresAt,
		"phase":          b.phase,
		"dns_records":    b.dnsRecords,
	}
}

// sslNextHint 失败时给一句"接下来怎么办"。只按失败原因里出现的关键字给方向，
// 不替用户断定原因——真正的原因在 fail 原文里，用户和客服都看得到。
func sslNextHint(fail string) string {
	f := strings.ToLower(fail)
	switch {
	case fail == "":
		return ""
	case strings.Contains(fail, "80"), strings.Contains(f, "timeout"), strings.Contains(f, "超时"),
		strings.Contains(f, "拒绝"), strings.Contains(f, "connect"), strings.Contains(f, "connection"):
		return "多半是 80 端口外面连不进来（安全组没放行、云厂商拦了未备案的 80，或者域名接在 CDN 上）。先放行 80 再点一次；放不开就点下面那个「换个方式签（加 TXT 记录）」，那条路不碰 80 端口。"
	case strings.Contains(f, "dns"), strings.Contains(fail, "解析"), strings.Contains(f, "nxdomain"):
		return "域名解析还没指到这台机器。去买域名的地方加一条 A 记录，等几分钟生效后再点一次。"
	case strings.Contains(fail, "被拒"), strings.Contains(f, "rate"), strings.Contains(f, "too many"),
		strings.Contains(fail, "次数"):
		return "Let's Encrypt 对同一个域名一天内有次数限制。等几个小时再试，别连着点。"
	case strings.Contains(fail, "台账"), strings.Contains(fail, "站点配置"), strings.Contains(fail, "重发"):
		return "证书本身已经签下来了，只是没接上网站。去「我的网站」把那个站保存一次，或者重启面板，就会接上。"
	}
	return ""
}

// apiSSLStatus 给前端轮询。
func apiSSLStatus(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到证书申请的进度")
		return
	}
	okJSON(w, sslJob.snapshot(), "")
}

// sslCheckDNS 第一步：查一遍解析，只写说明不拦路。
// 域名接在 CDN 上时解析本来就不指向本机，硬拦下来会把能签的场景也挡掉。
func sslCheckDNS(domain string) string {
	ips, err := resolveOnce(domain, 5*time.Second)
	points := domainPointsToMe(ips, cachedPublicIP())
	switch dnsState(ips, err, points) {
	case "point":
		return "解析已经指到本机"
	case "none":
		return "现在查不到这个域名的解析记录"
	case "error":
		return "解析没查动（DNS 超时或被拦）"
	default:
		return "解析指向 " + strings.Join(ips, "、") + "，不是本机（域名接在 CDN 上时正常）"
	}
}

// certNameResolves 查一个名字的解析。做成变量是为了测试里换替身——
// 单测不能真去敲公网 DNS：既慢又不稳，还会因为这台机器网络不通误剔名字。
var certNameResolves = func(name string) ([]string, error) {
	return resolveOnce(name, 5*time.Second)
}

// nameHasNoDNSRecord 这个查询结果算不算"域名压根没有解析记录"。
// 只有这一种才剔名字：超时、被拦（err 不是 NotFound）都不算——
// 那可能只是这台机器这一会儿查不动 DNS，拿它当"没解析"会白白少签一个名字。
func nameHasNoDNSRecord(ips []string, err error) bool {
	if err == nil {
		return len(ips) == 0
	}
	var de *net.DNSError
	return errors.As(err, &de) && de.IsNotFound
}

// pruneUnresolvedCertNames 把"完全查不到解析记录"的名字从申请名单里剔掉。
//
// 主域名永远留着——证书按它存、按它续，剔掉等于什么都没申请。
// 指向别处（域名接在 CDN 上）不剔：那种情况本来就不指本机，证书照样能签。
func pruneUnresolvedCertNames(names []string) (kept, dropped []string) {
	if len(names) <= 1 {
		return names, nil
	}
	kept = []string{names[0]}
	for _, n := range names[1:] {
		// 查 DNS 一定用 xn-- 形态：中文名直接查，解析器会当"查不到"，把好名字剔掉
		ips, err := certNameResolves(certNameKey(n))
		if nameHasNoDNSRecord(ips, err) {
			dropped = append(dropped, n)
			continue
		}
		kept = append(kept, n)
	}
	return kept, dropped
}

// certWantedNames 这次申请本来要哪几个名字（剔除后的实际名单）。
func certWantedNames() []string {
	sslJob.mu.Lock()
	defer sslJob.mu.Unlock()
	return append([]string(nil), sslJob.names...)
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
	if len(names) == 0 {
		names = []string{domain}
	}
	// 申请前先把"完全查不到解析记录"的名字剔掉再落进任务状态：
	// 一张证书里有一个名字验证不过，acme.sh 整单失败，用户白等一场。
	// 前端"正在申请这几个名字"和最后的差集比对，也一律以实际申请名单为准。
	kept, dropped := pruneUnresolvedCertNames(names)
	names = kept
	sslJob.mu.Lock()
	sslJob.names = names
	sslJob.mu.Unlock()

	sslJob.setStep(1, "正在查域名解析指没指过来")
	note := sslCheckDNS(domain)
	if len(dropped) > 0 {
		note += "；" + strings.Join(dropped, "、") + " 现在查不到解析记录，这次只签 " + strings.Join(names, "、")
	}
	sslJob.markStep(1, stepOK, note)

	sslJob.setStep(2, "正在向 Let's Encrypt 申请（要连外网验证域名，通常十几秒到一分钟）")
	cert, err := issueCertificateFilesMulti(names, email)
	if err != nil {
		storeMu.Lock()
		db.logOp(user, "申请证书失败", domain)
		storeMu.Unlock()
		sslJob.failWith(domain, err.Error())
		return
	}
	sslJob.markStep(2, stepOK, "")
	if cert.ValidTo != "" {
		sslJob.setExpiry(cert.ValidTo)
	}

	sslJob.setStep(3, "证书拿到了，正在装到面板并重发站点配置")
	finishCertInstall(cert, domain, user)
}

// finishCertInstall 签发成功之后的那半段：记台账、重发站点配置、写结果。
// 普通申请和手动 TXT 验证都走这一段，保证两条路的收尾完全一样。
func finishCertInstall(cert *SSLCert, domain, user string) {
	storeMu.Lock()
	upsertCert(cert)
	db.logOp(user, "申请证书", domain)
	sslJob.markStep(3, stepOK, "有效期到 "+cert.ValidTo)
	sslJob.markStep(4, stepOK, "证书已经记进面板")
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
	sslJob.markStep(5, stepOK, "网站已经用上新证书")
	// 证书一装好，这个站"该有的地址"就从 http 变成 https。
	// WordPress 库里还记着 http:// 的话，访客打开 https 会被 WP 301 甩回 http，
	// 看着像证书没生效。这一步顺手把库里的地址对齐。
	addrNote := syncWordPressForDomain(cert.Domain)
	// 证书管的名字可能有两个，给用户看中文，别甩一串 xn--
	done := cnOr(cert.Domain, cert.Domain)
	if len(cert.Domains) > 1 {
		shown := make([]string, 0, len(cert.Domains))
		for _, d := range cert.Domains {
			shown = append(shown, cnOr(d, d))
		}
		done = strings.Join(shown, " 和 ")
	}
	tail := " 现在能访问了"
	if len(cert.Domains) > 1 {
		tail = " 现在都能访问了"
	}
	msg := "证书申请成功，已经装好。" + done + tail
	// 申请名单跟证书里真实的名字对一遍：少签了的当场说清。
	// 否则用户以为 www 也有锁，等访客被浏览器拦下来才发现——那时候他只会骂面板。
	if miss := missingCertNames(certWantedNames(), cert.Domains); len(miss) > 0 {
		msg += "。这次没签上 " + strings.Join(miss, "、") + "（多半是它没解析到这台机器），拿它打开会提示证书不对"
	}
	if addrNote != "" {
		msg += "。另外，" + addrNote
	}
	sslJob.succeed(domain, msg)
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
			sslJob.setExpiry(until)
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
	until := ""
	for _, c := range db.Certs {
		if strings.EqualFold(c.Domain, domain) {
			until = c.ValidTo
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
	if until != "" {
		sslJob.setExpiry(until)
	}
	msg := "证书已续期。新证书有效期已经更新"
	// 续期后同样对一遍 WordPress 地址：这次可能才把 www 带进来，
	// 站点从"只有 http"变成"有 https"的情况也在这一句里收口。
	if note := syncWordPressForDomain(domain); note != "" {
		msg += "。另外，" + note
	}
	sslJob.succeed(domain, msg)
}
