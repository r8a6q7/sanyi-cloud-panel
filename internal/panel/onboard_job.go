package panel

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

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
