package panel

// 一条龙建站 + 证书进度落盘的测试。
//
// 要守住的东西（都是用户明确提过的）：
//  1. 域名收拾干净：粘进来带 http://、斜杠、端口的都得认；
//  2. 两条记录（裸域 / www）分开判、分开说，不能混成一句；
//  3. 清单里点"先不做"的项真的不执行，站照样建起来；
//  4. 进度和结果落盘，面板重启回来还看得见；跑一半被重启要标成"被打断"；
//  5. 跳转"生效"是试出来的，不是嘴上说的。

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func withTestDataDir(t *testing.T, fn func()) {
	t.Helper()
	old := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = old }()
	fn()
}

func TestCleanDomainInput(t *testing.T) {
	cases := []struct{ in, want string }{
		{"example.com", "example.com"},
		{"  Example.COM  ", "example.com"},
		{"http://example.com/", "example.com"},
		{"https://www.example.com/index.html", "www.example.com"},
		{"example.com:8080", "example.com"},
		{"example.com.", "example.com"},
		{"", ""},
		{"这不是域名", ""},
		{"http://", ""},
	}
	for _, c := range cases {
		if got := cleanDomainInput(c.in); got != c.want {
			t.Fatalf("cleanDomainInput(%q) = %q，应该是 %q", c.in, got, c.want)
		}
	}
}

func TestSplitMainHost(t *testing.T) {
	apex, www, mainIsWWW := splitMainHost("example.com")
	if apex != "example.com" || www != "www.example.com" || mainIsWWW {
		t.Fatalf("填裸域：拿到 %q %q %v", apex, www, mainIsWWW)
	}
	apex, www, mainIsWWW = splitMainHost("www.example.com")
	if apex != "example.com" || www != "www.example.com" || !mainIsWWW {
		t.Fatalf("填 www：拿到 %q %q %v", apex, www, mainIsWWW)
	}
}

func TestOnboardCheckSeparatesTwoRecords(t *testing.T) {
	withTestDataDir(t, func() {
		withTestDBPath(t, func() {
			withTestDB(t, func() {
				db.Sites = nil
				out := buildOnboardCheck("example.com", "example.com")
				// 这两个字段必须各在各的槽里，页面上是两行分开显示的
				if !strings.EqualFold(out.Apex.Host, "example.com") {
					t.Fatalf("裸域槽里是 %q", out.Apex.Host)
				}
				if !strings.EqualFold(out.WWW.Host, "www.example.com") {
					t.Fatalf("www 槽里是 %q", out.WWW.Host)
				}
				if out.Apex.Line == "" || out.WWW.Line == "" {
					t.Fatal("两条记录都得有一句人话，不能空着")
				}
				if out.SiteName == "" {
					t.Fatal("得给出一个建议站名")
				}
			})
		})
	})
}

func TestOnboardCheckDetectsTakenDomain(t *testing.T) {
	withTestDataDir(t, func() {
		withTestDBPath(t, func() {
			withTestDB(t, func() {
				db.Sites = []Site{{ID: 7, Name: "oldsite", Domain: "example.com", Port: 80, Status: 1}}
				out := buildOnboardCheck("www.example.com", "www.example.com")
				if out.TakenSite != "oldsite" {
					t.Fatalf("应该认出 www.example.com 已经被 oldsite 占了，实际 %q", out.TakenSite)
				}
				if out.CanGo {
					t.Fatal("域名被占了还允许往下走")
				}
			})
		})
	})
}

func TestOnboardCheckMarksOwnSite(t *testing.T) {
	withTestDataDir(t, func() {
		withTestDBPath(t, func() {
			withTestDB(t, func() {
				db.Sites = []Site{{ID: 9, Name: "mysite", Domain: "example.com", Port: 80, Status: 1}}
				out := buildOnboardCheck("example.com", "example.com")
				if out.OwnSite != "mysite" || out.OwnSiteID != 9 {
					t.Fatalf("应该认出域名已经属于 mysite，实际 %q/%d", out.OwnSite, out.OwnSiteID)
				}
			})
		})
	})
}

func TestOnboardStepsHonorSkip(t *testing.T) {
	steps := newOnboardSteps(false, false)
	byKey := map[string]onboardStep{}
	for _, s := range steps {
		byKey[s.Key] = s
	}
	if byKey["build"].State == stepSkip {
		t.Fatal("建站是必做项，不该能跳过")
	}
	if byKey["cert"].State != stepSkip || byKey["redirect"].State != stepSkip {
		t.Fatal("没勾的两项要标成 skip，不能看着像还在排队")
	}
	if !strings.Contains(byKey["cert"].Note, "补") {
		t.Fatal("跳过的那项要告诉用户去哪儿补")
	}

	steps = newOnboardSteps(true, true)
	for _, s := range steps {
		if s.State == stepSkip {
			t.Fatalf("%s 勾了却被标成跳过", s.Key)
		}
	}
}

func TestOnboardJobPersistsAndReloads(t *testing.T) {
	withTestDataDir(t, func() {
		onboardJob = &onboardJobState{}
		req := onboardRequest{Domain: "example.com", SiteName: "example-com", MainHost: "example.com", OtherHost: "www.example.com", DoCert: true, DoRedirect: true}
		if !onboardJob.begin(req) {
			t.Fatal("第一次不该被拒")
		}
		onboardJob.mark("build", stepOK, "建好了")
		onboardJob.finish(1, "")
		if _, err := os.Stat(filepath.Join(DataDir, onboardJobFileName)); err != nil {
			t.Fatalf("结果没落盘：%v", err)
		}

		// 模拟重启：清空内存再从盘上读
		onboardJob = &onboardJobState{}
		loadOnboardJob()
		s := onboardJob.snapshot()
		if s["domain"] != "example.com" || s["ok"] != 1 {
			t.Fatalf("重启后结果丢了：%+v", s)
		}
		steps, _ := s["steps"].([]map[string]any)
		if len(steps) != 4 || steps[1]["state"] != stepOK {
			t.Fatalf("步骤状态没恢复：%+v", steps)
		}
	})
}

func TestOnboardJobInterruptedMarkedFailed(t *testing.T) {
	withTestDataDir(t, func() {
		onboardJob = &onboardJobState{}
		req := onboardRequest{Domain: "example.com", SiteName: "x", MainHost: "example.com", OtherHost: "www.example.com", DoCert: true, DoRedirect: true}
		onboardJob.begin(req)
		onboardJob.mark("build", stepRun, "")

		// 面板在"建站"这一步被重启：内存没了，盘上还写着 running
		onboardJob = &onboardJobState{}
		loadOnboardJob()
		s := onboardJob.snapshot()
		if s["running"] == true {
			t.Fatal("重启后还显示在跑，用户会一直等下去")
		}
		if s["ok"] != -1 {
			t.Fatalf("被打断应该标失败，实际 ok=%v", s["ok"])
		}
		if !strings.Contains(s["fail"].(string), "重启") {
			t.Fatalf("失败原因要说清是被重启打断的，实际 %q", s["fail"])
		}
	})
}

func TestSSLJobPersistsAndReloads(t *testing.T) {
	withTestDataDir(t, func() {
		sslJob = &sslJobState{}
		if !sslJob.begin("example.com") {
			t.Fatal("第一次不该被拒")
		}
		sslJob.markStep(1, stepOK, "解析指向本机")
		sslJob.setExpiry("2027-03-01")
		sslJob.succeed("example.com", "签好了")

		sslJob = &sslJobState{}
		loadSSLJob()
		s := sslJob.snapshot()
		if s["ok"] != 1 || s["expires_at"] != "2027-03-01" {
			t.Fatalf("证书结果没恢复：%+v", s)
		}
		if s["next_hint"] != "" {
			t.Fatal("成功的时候不该给「接下来怎么办」的提示")
		}
	})
}

func TestSSLJobInterruptedMarkedFailed(t *testing.T) {
	withTestDataDir(t, func() {
		sslJob = &sslJobState{}
		sslJob.begin("example.com")
		sslJob.setStep(2, "正在申请")

		sslJob = &sslJobState{}
		loadSSLJob()
		s := sslJob.snapshot()
		if s["running"] == true || s["ok"] != -1 {
			t.Fatalf("被打断的证书任务没标失败：%+v", s)
		}
	})
}

func TestSSLNextHint(t *testing.T) {
	cases := []struct{ fail, want string }{
		{"连接 80 端口被拒", "80"},
		{"域名解析不对：NXDOMAIN", "解析"},
		{"", ""},
		{"证书申请成功、文件也装好了，但站点配置重发失败（x）", "保存一次"},
	}
	for _, c := range cases {
		got := sslNextHint(c.fail)
		if c.want == "" {
			if got != "" {
				t.Fatalf("没有失败原因却给了提示：%q", got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Fatalf("失败原因 %q 给的提示是 %q，应该包含 %q", c.fail, got, c.want)
		}
	}
}

func TestVerifyRedirectReal(t *testing.T) {
	// 测试里把重试节奏调小，别为了一个用例干等三秒
	oldTries, oldDelay := verifyRedirectTries, verifyRedirectDelay
	verifyRedirectTries, verifyRedirectDelay = 3, 10*time.Millisecond
	defer func() { verifyRedirectTries, verifyRedirectDelay = oldTries, oldDelay }()
	// 一个真的会 301 到主地址的服务：模拟 nginx 那边"www 跳裸域"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "example.com" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "https://example.com"+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer srv.Close()
	port, err := strconv.Atoi(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatalf("取不到测试端口：%v", err)
	}

	ok, why := verifyRedirect("example.com", "www.example.com", port)
	if !ok {
		t.Fatalf("跳转明明生效了，却判成没成：%s", why)
	}

	ok, why = verifyRedirect("example.com", "example.com", port)
	if ok {
		t.Fatalf("主地址自己不该被判成「跳转过来了」")
	}
	if why == "" {
		t.Fatal("没跳成得说清原因")
	}
}

// 刚写完配置那一小会儿，nginx 老 worker 还在按旧配置应答（回 200）。
// 这种情况不能急着判失败——真机上就是这么误报的。前两次给旧结果、第三次给 301，
// 必须能判成"生效"。
func TestVerifyRedirectRetriesPastOldWorker(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) < 3 {
			w.WriteHeader(http.StatusOK) // 旧配置：直接给页面
			return
		}
		http.Redirect(w, r, "https://example.com"+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer srv.Close()
	port, err := strconv.Atoi(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatalf("取不到测试端口：%v", err)
	}

	oldDelay := verifyRedirectDelay
	verifyRedirectDelay = 10 * time.Millisecond
	defer func() { verifyRedirectDelay = oldDelay }()

	ok, why := verifyRedirect("example.com", "www.example.com", port)
	if !ok {
		t.Fatalf("前两次旧结果、第三次已经跳了，应当判成生效：%s", why)
	}
	if n < 3 {
		t.Fatalf("应该试了不止一次，实际只试了 %d 次", n)
	}
}

// 一直不跳就得如实说没成，不能无限等下去。
func TestVerifyRedirectGivesUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	port, err := strconv.Atoi(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatalf("取不到测试端口：%v", err)
	}
	oldTries, oldDelay := verifyRedirectTries, verifyRedirectDelay
	verifyRedirectTries, verifyRedirectDelay = 3, 5*time.Millisecond
	defer func() { verifyRedirectTries, verifyRedirectDelay = oldTries, oldDelay }()

	ok, why := verifyRedirect("example.com", "www.example.com", port)
	if ok {
		t.Fatal("一直没跳，不该判成生效")
	}
	if !strings.Contains(why, "200") {
		t.Fatalf("原因里要说清返回了什么：%q", why)
	}
}

// 一条龙的证书降级：另一条解析没指过来时，两个名字的证书会整张失败。
// 用户等了一分钟要是只拿到"没签成"，站就成了纯 http——比不签还气人。
// 所以整单失败时必须退一步只签主名，而且要把"为什么只锁了一个地址"说清楚。
func TestOnboardSignCertFallsBackToMainName(t *testing.T) {
	old := onboardIssueCert
	defer func() { onboardIssueCert = old }()

	var calls [][]string
	onboardIssueCert = func(names []string, email string) (*SSLCert, error) {
		calls = append(calls, append([]string{}, names...))
		if len(names) > 1 {
			return nil, errors.New("www.example.com 验证失败：抓不到验证文件")
		}
		return &SSLCert{Domain: names[0], Domains: names, ValidTo: "2027-03-20"}, nil
	}

	cert, single, note, err := onboardSignCert("example.com", "example.com", "www.example.com", "")
	if err != nil {
		t.Fatalf("该退回只签主名并且成功，实际报错：%v", err)
	}
	if cert == nil || cert.Domain != "example.com" {
		t.Fatalf("退回后签的应该是主名，实际 %+v", cert)
	}
	if !single {
		t.Fatal("该标明这是「只签了主名」")
	}
	if !strings.Contains(note, "只签了") || !strings.Contains(note, "www.example.com") {
		t.Fatalf("得说清为什么只锁了一个地址，实际：%s", note)
	}
	if len(calls) != 2 || len(calls[0]) != 2 || len(calls[1]) != 1 {
		t.Fatalf("该先签两个名字、失败了再签一个，实际调用 %v", calls)
	}
}

// 两个名字一次签成：不许去多签一次主名（多一次 ACME 订单，还可能被限流）。
func TestOnboardSignCertNoFallbackWhenBothOK(t *testing.T) {
	old := onboardIssueCert
	defer func() { onboardIssueCert = old }()
	n := 0
	onboardIssueCert = func(names []string, email string) (*SSLCert, error) {
		n++
		return &SSLCert{Domain: names[0], Domains: names, ValidTo: "2027-03-20"}, nil
	}
	cert, single, note, err := onboardSignCert("example.com", "example.com", "www.example.com", "")
	if err != nil || single || note != "" || cert == nil || n != 1 {
		t.Fatalf("一次签成就不该重试：err=%v single=%v note=%q 调用 %d 次", err, single, note, n)
	}
}

// 两个都签不下来：错误里得同时带上两句话，别把第一次的真原因吞掉。
func TestOnboardSignCertBothFailKeepsBothReasons(t *testing.T) {
	old := onboardIssueCert
	defer func() { onboardIssueCert = old }()
	onboardIssueCert = func(names []string, email string) (*SSLCert, error) {
		if len(names) > 1 {
			return nil, errors.New("80 端口连不上")
		}
		return nil, errors.New("域名没解析到本机")
	}
	cert, _, _, err := onboardSignCert("example.com", "example.com", "www.example.com", "")
	if err == nil || cert != nil {
		t.Fatalf("该报错，实际 cert=%+v err=%v", cert, err)
	}
	if !strings.Contains(err.Error(), "80 端口连不上") || !strings.Contains(err.Error(), "域名没解析到本机") {
		t.Fatalf("两句话都得留着，实际：%v", err)
	}
}

// 退回时签的必须是"用户填的那个名字"，不是裸域：
// 用户填 www.example.com 就是想以 www 为主，退回去签 example.com 等于换了个主地址。
func TestOnboardSignCertFallsBackToTheNameUserTyped(t *testing.T) {
	old := onboardIssueCert
	defer func() { onboardIssueCert = old }()
	var second []string
	onboardIssueCert = func(names []string, email string) (*SSLCert, error) {
		if len(names) > 1 {
			return nil, errors.New("example.com 验证失败")
		}
		second = append([]string{}, names...)
		return &SSLCert{Domain: names[0], Domains: names, ValidTo: "2027-03-20"}, nil
	}
	_, single, note, err := onboardSignCert("example.com", "www.example.com", "example.com", "")
	if err != nil || !single {
		t.Fatalf("该退回并成功：err=%v single=%v", err, single)
	}
	if len(second) != 1 || second[0] != "www.example.com" {
		t.Fatalf("退回该签用户填的 www 那个，实际 %v", second)
	}
	if !strings.Contains(note, "www.example.com") {
		t.Fatalf("提示里得点名锁住的是哪个地址：%s", note)
	}
}
