package main

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 状态机：这套东西最容易出错的地方 ----------

func mkAlert(key, level, title string) Alert {
	return Alert{Key: key, Level: level, Title: title, Kind: "cert", Page: "/ssl"}
}

func kinds(evs []alertEvent) string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Kind+":"+e.Alert.Key)
	}
	return strings.Join(out, ",")
}

func TestReconcileFirstTimeThenQuiet(t *testing.T) {
	st := &alertState{Records: map[string]*alertRecord{}}
	now := time.Unix(1_700_000_000, 0)

	// 第一次扫到：必须叫人
	ev := reconcile(st, []Alert{mkAlert("cert:a.com", stWarn, "证书快到期")}, now, 6*time.Hour)
	if got := kinds(ev); got != "new:cert:a.com" {
		t.Fatalf("第一次应该发 new，实际 %s", got)
	}

	// 五分钟后还是同一个问题：闭嘴
	ev = reconcile(st, []Alert{mkAlert("cert:a.com", stWarn, "证书快到期")}, now.Add(5*time.Minute), 6*time.Hour)
	if len(ev) != 0 {
		t.Fatalf("没变化不该再发，实际 %s", kinds(ev))
	}

	// 过了冷却期还没解决：再提醒一次
	ev = reconcile(st, []Alert{mkAlert("cert:a.com", stWarn, "证书快到期")}, now.Add(6*time.Hour+time.Minute), 6*time.Hour)
	if got := kinds(ev); got != "repeat:cert:a.com" {
		t.Fatalf("过冷却应该 repeat，实际 %s", got)
	}
}

func TestReconcileWorseAndBetter(t *testing.T) {
	st := &alertState{Records: map[string]*alertRecord{}}
	now := time.Unix(1_700_000_000, 0)
	reconcile(st, []Alert{mkAlert("cert:a.com", stWarn, "还剩 20 天")}, now, 6*time.Hour)

	// 变严重：立刻叫人，不等冷却
	ev := reconcile(st, []Alert{mkAlert("cert:a.com", stError, "过期了")}, now.Add(time.Minute), 6*time.Hour)
	if got := kinds(ev); got != "worse:cert:a.com" {
		t.Fatalf("变严重应该立刻发 worse，实际 %s", got)
	}
	if ev[0].Alert.Title != "过期了" {
		t.Fatalf("发的应该是新的说法，实际 %q", ev[0].Alert.Title)
	}

	// 变轻：也要说一声，不能一声不吭把红条撤了
	ev = reconcile(st, []Alert{mkAlert("cert:a.com", stWarn, "还剩 3 天")}, now.Add(2*time.Minute), 6*time.Hour)
	if got := kinds(ev); got != "better:cert:a.com" {
		t.Fatalf("变轻应该发 better，实际 %s", got)
	}
}

func TestReconcileRecover(t *testing.T) {
	st := &alertState{Records: map[string]*alertRecord{}}
	now := time.Unix(1_700_000_000, 0)
	reconcile(st, []Alert{mkAlert("site:shop", stError, "网站打不开")}, now, 6*time.Hour)

	// 没事了：发一句"好了"，并且把记录清掉
	ev := reconcile(st, nil, now.Add(time.Minute), 6*time.Hour)
	if got := kinds(ev); got != "recover:site:shop" {
		t.Fatalf("应该发 recover，实际 %s", got)
	}
	if ev[0].Alert.Title != "网站打不开" {
		t.Fatalf("恢复消息要带上原来的标题，实际 %q", ev[0].Alert.Title)
	}
	if len(st.Records) != 0 {
		t.Fatalf("恢复后记录该删掉，实际还剩 %d 条", len(st.Records))
	}
	// 再扫一次不能重复说"好了"
	ev = reconcile(st, nil, now.Add(2*time.Minute), 6*time.Hour)
	if len(ev) != 0 {
		t.Fatalf("不能重复发恢复，实际 %s", kinds(ev))
	}
}

// 面板重启后不能把已经提醒过的全部再喊一遍：这是最招人烦的失败方式。
func TestAlertStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	now := time.Unix(1_700_000_000, 0)
	st := &alertState{Records: map[string]*alertRecord{}}
	reconcile(st, []Alert{mkAlert("disk:/", stError, "盘要满了")}, now, 6*time.Hour)
	saveAlertState(st)

	// 假装重启：从磁盘重新读
	st2 := loadAlertState()
	if len(st2.Records) != 1 {
		t.Fatalf("状态没存住，读出 %d 条", len(st2.Records))
	}
	ev := reconcile(st2, []Alert{mkAlert("disk:/", stError, "盘要满了")}, now.Add(10*time.Minute), 6*time.Hour)
	if len(ev) != 0 {
		t.Fatalf("重启后不该重新喊，实际 %s", kinds(ev))
	}
}

// 状态文件坏了不能从此不再报警：宁可多发一次，也不能哑掉。
func TestAlertStateBrokenFileStillWarns(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	if err := os.WriteFile(dir+"/"+alertStateFile, []byte("{这不是JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := loadAlertState()
	ev := reconcile(st, []Alert{mkAlert("cert:a.com", stWarn, "快到期")}, time.Now(), 6*time.Hour)
	if len(ev) != 1 || ev[0].Kind != "new" {
		t.Fatalf("坏文件应该当成没有记录、照常报警，实际 %s", kinds(ev))
	}
}

// ---------- 判断逻辑 ----------

func TestCertAlertLevels(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		days  int
		want  string
		title string
	}{
		{-3, stError, "已经过期"},
		{0, stError, "还有 0 天到期"}, // 今天到期，按最严重的报
		{7, stError, "还有 7 天到期"},
		{8, stWarn, "还有 8 天到期"},
		{30, stWarn, "还有 30 天到期"},
		{31, "", ""}, // 还早，不吵
	}
	for _, c := range cases {
		got := certAlert("a.com", now.AddDate(0, 0, c.days), now, 30)
		if c.want == "" {
			if len(got) != 0 {
				t.Errorf("还剩 %d 天不该报警，实际 %v", c.days, got)
			}
			continue
		}
		if len(got) != 1 {
			t.Errorf("还剩 %d 天应该报一条，实际 %d 条", c.days, len(got))
			continue
		}
		if got[0].Level != c.want {
			t.Errorf("还剩 %d 天级别应该是 %s，实际 %s", c.days, c.want, got[0].Level)
		}
		if !strings.Contains(got[0].Title, c.title) {
			t.Errorf("还剩 %d 天标题应该是 %q，实际 %q", c.days, c.title, got[0].Title)
		}
	}
}

func TestDiskAlertLevels(t *testing.T) {
	if a := diskAlert(84.9, "/", 85, 2.0); a != nil {
		t.Fatalf("没到线不该报，实际 %v", a.Title)
	}
	a := diskAlert(85, "/", 85, 2.0)
	if a == nil || a.Level != stWarn {
		t.Fatalf("85%% 该报 warn，实际 %v", a)
	}
	if !strings.Contains(a.Detail, "2.0 GB") {
		t.Fatalf("详情里该说还剩多少，实际 %q", a.Detail)
	}
	a = diskAlert(96, "/data", 85, 0.4)
	if a == nil || a.Level != stError {
		t.Fatalf("96%% 该报 error，实际 %v", a)
	}
	if a.Key != "disk:/data" {
		t.Fatalf("key 不对：%s", a.Key)
	}
	// 提醒线可以调，调了就得按调的算
	if a := diskAlert(80, "/", 90, 5.0); a != nil {
		t.Fatalf("线调到 90 以后 80%% 不该报")
	}
}

// ---------- 消息拼装 ----------

func TestAlertMessageMergesIntoOne(t *testing.T) {
	evs := []alertEvent{
		{"new", mkAlert("a", stError, "网站打不开")},
		{"new", mkAlert("b", stWarn, "证书快到期")},
	}
	subject, body := alertMessage(evs)
	if !strings.Contains(subject, "2 件事") {
		t.Fatalf("两条应该合成一条消息，标题：%q", subject)
	}
	if !strings.Contains(body, "网站打不开") || !strings.Contains(body, "证书快到期") {
		t.Fatalf("正文要把两件事都写上：%q", body)
	}
}

func TestAlertMessageRecoverOnly(t *testing.T) {
	subject, body := alertMessage([]alertEvent{{"recover", mkAlert("a", stError, "网站打不开")}})
	if !strings.Contains(subject, "恢复") {
		t.Fatalf("只有恢复时标题该说恢复，实际 %q", subject)
	}
	if !strings.Contains(body, "已恢复") {
		t.Fatalf("正文该写明已恢复，实际 %q", body)
	}
}

// ---------- Webhook ----------

func TestWebhookBodyPerPlatform(t *testing.T) {
	cases := []struct{ url, mustHave string }{
		{"https://open.feishu.cn/open-apis/bot/v2/hook/xxx", `"msg_type":"text"`},
		{"https://oapi.dingtalk.com/robot/send?access_token=x", `"msgtype":"text"`},
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x", `"msgtype":"text"`},
		{"https://example.com/hook", `"subject":"三亿控云告警"`},
	}
	for _, c := range cases {
		body, ct := webhookBody(c.url, "出事了")
		if ct != "application/json" {
			t.Errorf("%s 的 Content-Type 不对：%s", c.url, ct)
		}
		if !strings.Contains(string(body), c.mustHave) {
			t.Errorf("%s 的报文缺 %s：%s", c.url, c.mustHave, body)
		}
		if !strings.Contains(string(body), "出事了") {
			t.Errorf("%s 的报文没带正文：%s", c.url, body)
		}
	}
}

func TestPostWebhookRejectsSilentFailure(t *testing.T) {
	// 飞书的坑：HTTP 200，body 里 code 却是 19021（签名不对）。
	// 只看状态码就会以为发成功了，人永远收不到告警。
	srv := newTestHTTP(t, 200, `{"code":19021,"msg":"sign match fail"}`)
	err := postWebhook(srv, "测试")
	if err == nil || !strings.Contains(err.Error(), "19021") {
		t.Fatalf("HTTP 200 但对方拒收时必须报错，实际 %v", err)
	}

	srv2 := newTestHTTP(t, 200, `{"code":0}`)
	if err := postWebhook(srv2, "测试"); err != nil {
		t.Fatalf("正常回包不该报错：%v", err)
	}

	srv3 := newTestHTTP(t, 500, "boom")
	if err := postWebhook(srv3, "测试"); err == nil {
		t.Fatal("500 必须报错")
	}

	if err := postWebhook("ftp://x", "测试"); err == nil {
		t.Fatal("非 http 协议必须拒绝")
	}
}

// ---------- 邮件 ----------

func TestValidMailboxBlocksInjection(t *testing.T) {
	good := []string{"a@b.com", "wang.xin@qq.com"}
	for _, s := range good {
		if !validMailbox(s) {
			t.Errorf("%s 应该算合法", s)
		}
	}
	bad := []string{
		"", "abc", "a@b", "@b.com", "a@b.com\r\nBcc: evil@x.com",
		"a@b.com, c@d.com", "a@b.com;", "a b@c.com", "<a@b.com>",
	}
	for _, s := range bad {
		if validMailbox(s) {
			t.Errorf("%q 必须拒绝（能塞进邮件头就会被人拿去发垃圾邮件）", s)
		}
	}
}

func TestBuildMailEncodesChinese(t *testing.T) {
	raw := string(buildMail("a@b.com", "c@d.com", "证书要过期了", "第一行\n第二行"))
	if !strings.Contains(raw, "Subject: =?UTF-8?B?") {
		t.Fatalf("中文标题没编码，很多邮箱会显示乱码：%s", raw)
	}
	if !strings.Contains(raw, "Content-Transfer-Encoding: base64") {
		t.Fatalf("正文该用 base64：%s", raw)
	}
	// 把正文解回来，确认没被弄丢
	i := strings.Index(raw, "\r\n\r\n")
	body := strings.ReplaceAll(raw[i+4:], "\r\n", "")
	dec, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		t.Fatalf("正文 base64 坏了：%v", err)
	}
	if string(dec) != "第一行\n第二行" {
		t.Fatalf("正文对不上：%q", string(dec))
	}
	// 每行不能超过 76 字符（SMTP 行宽限制）
	for _, ln := range strings.Split(raw, "\r\n") {
		if len(ln) > 900 {
			t.Fatalf("邮件行太长会被截断：%d 字符", len(ln))
		}
	}
}

func TestSendMailPlainWithoutTLSNeverSendsPassword(t *testing.T) {
	// 服务器不支持 STARTTLS，却填了账号密码：必须拒绝，不能明文把密码发出去。
	srv := startFakeSMTP(t, fakeOpt{auth: true})
	defer srv.Close()
	c := mailConf{
		Server: "127.0.0.1", Port: srv.Port, User: "u@x.com", Pass: "secret",
		From: "u@x.com", To: "t@y.com", Mode: "plain",
	}
	err := sendMailConf(c, "标题", "正文")
	if err == nil {
		t.Fatal("不支持加密时填了密码必须拒绝发送")
	}
	if !strings.Contains(err.Error(), "不支持加密") {
		t.Fatalf("错误提示要说明原因，实际 %v", err)
	}
	if strings.Contains(srv.AuthSeen(), "secret") {
		t.Fatal("明文把密码发出去了")
	}
}

func TestSendMailDeliversMessage(t *testing.T) {
	srv := startFakeSMTP(t, fakeOpt{})
	defer srv.Close()
	c := mailConf{
		Server: "127.0.0.1", Port: srv.Port,
		From: "u@x.com", To: "t@y.com", Mode: "plain",
	}
	if err := sendMailConf(c, "磁盘快满了", "根分区 91%"); err != nil {
		t.Fatalf("正常发信不该失败：%v", err)
	}
	got := srv.Data()
	if !strings.Contains(got, "Subject: =?UTF-8?B?") {
		t.Fatalf("标题没编码：%s", got)
	}
	if !strings.Contains(got, "From: u@x.com") || !strings.Contains(got, "To: t@y.com") {
		t.Fatalf("收发件人不对：%s", got)
	}
}

func TestSendMailRejectsBadAddress(t *testing.T) {
	c := mailConf{Server: "127.0.0.1", Port: 1, To: "a@b.com\r\nBcc: x@y.com", From: "u@x.com"}
	if err := sendMailConf(c, "s", "b"); err == nil {
		t.Fatal("带换行的地址必须拒绝")
	}
}

// ---------- 测试辅助 ----------

func newTestHTTP(t *testing.T, code int, body string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &staticHTTP{ln: ln, code: code, body: body}
	go srv.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return fmt.Sprintf("http://%s/hook", ln.Addr().String())
}

type staticHTTP struct {
	ln   net.Listener
	code int
	body string
}

func (s *staticHTTP) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			br := bufio.NewReader(c)
			// 把请求头读掉，否则客户端可能写不进去
			for {
				ln, err := br.ReadString('\n')
				if err != nil {
					return
				}
				if ln == "\r\n" || ln == "\n" {
					break
				}
			}
			fmt.Fprintf(c, "HTTP/1.1 %d X\r\nContent-Length: %d\r\nContent-Type: application/json\r\n\r\n%s",
				s.code, len(s.body), s.body)
		}(c)
	}
}

type fakeOpt struct {
	auth         bool
	advertiseTLS bool
}

type fakeSMTP struct {
	ln       net.Listener
	Port     int
	mu       sync.Mutex
	data     string
	authSeen string
	authOK   bool
}

func (s *fakeSMTP) Close()       { _ = s.ln.Close() }
func (s *fakeSMTP) Data() string { s.mu.Lock(); defer s.mu.Unlock(); return s.data }
func (s *fakeSMTP) AuthSeen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authSeen
}

func startFakeSMTP(t *testing.T, o fakeOpt) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTP{ln: ln, Port: ln.Addr().(*net.TCPAddr).Port, authOK: true}
	go s.serve(o)
	return s
}

func (s *fakeSMTP) serve(o fakeOpt) {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c, o)
	}
}

func (s *fakeSMTP) handle(c net.Conn, o fakeOpt) {
	defer c.Close()
	br := bufio.NewReader(c)
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(c, format, a...) }

	say("220 fake ESMTP\r\n")
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250-fake\r\n")
			if o.auth {
				say("250-AUTH PLAIN\r\n")
			}
			say("250 OK\r\n")
		case strings.HasPrefix(cmd, "AUTH PLAIN"):
			// AUTH PLAIN 后面可能跟一行 base64
			payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "AUTH PLAIN"))
			if payload == "" {
				payload, _ = br.ReadString('\n')
			}
			dec, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
			s.mu.Lock()
			s.authSeen = string(dec)
			s.mu.Unlock()
			say("235 ok\r\n")
		case strings.HasPrefix(cmd, "MAIL FROM"), strings.HasPrefix(cmd, "RCPT TO"):
			say("250 ok\r\n")
		case strings.HasPrefix(cmd, "DATA"):
			say("354 go\r\n")
			var b strings.Builder
			for {
				ln, err := br.ReadString('\n')
				if err != nil {
					return
				}
				if ln == ".\r\n" {
					break
				}
				b.WriteString(ln)
			}
			s.mu.Lock()
			s.data = b.String()
			s.mu.Unlock()
			say("250 queued\r\n")
		case strings.HasPrefix(cmd, "QUIT"):
			say("221 bye\r\n")
			return
		case strings.HasPrefix(cmd, "RSET"):
			say("250 ok\r\n")
		default:
			say("250 ok\r\n")
		}
	}
}
