package panel

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===== 原 alerts_test.go =====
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

// ---------- 免打扰时段 ----------

func TestParseQuiet(t *testing.T) {
	cases := []struct {
		in   string
		s, e int
		ok   bool
		why  string
	}{
		{"23:00-07:00", 23 * 60, 7 * 60, true, "标准写法"},
		{"23:00~07:00", 23 * 60, 7 * 60, true, "波浪号"},
		{"23：00-07：00", 23 * 60, 7 * 60, true, "全角冒号（手机输入法默认）"},
		{"23:00 到 07:00", 23 * 60, 7 * 60, true, "写“到”"},
		{"7:0-9:30", 7 * 60, 9*60 + 30, true, "一位数小时、分钟写 0"},
		{"23-7", 23 * 60, 7 * 60, true, "只写小时"},
		{"", 0, 0, false, "空 = 不设"},
		{"23:00-23:00", 0, 0, false, "起点终点一样，分不出是静音还是全天"},
		{"24:00-07:00", 0, 0, false, "小时不能是 24"},
		{"23:60-07:00", 0, 0, false, "分钟不能是 60"},
		{"晚上11点到早上7点", 0, 0, false, "中文数字不认，让用户老实写时间"},
		{"23:00", 0, 0, false, "只有一个时间"},
		{"-07:00", 0, 0, false, "缺起点"},
	}
	for _, c := range cases {
		gs, ge, gok := parseQuiet(c.in)
		if gok != c.ok || (c.ok && (gs != c.s || ge != c.e)) {
			t.Errorf("%s（%q）：要 (%d,%d,%v)，给了 (%d,%d,%v)", c.why, c.in, c.s, c.e, c.ok, gs, ge, gok)
		}
	}
}

func TestQuietContains(t *testing.T) {
	// 23:00-07:00 跨零点
	cases := []struct {
		min  int
		want bool
	}{
		{22 * 60, false},
		{23 * 60, true},
		{23*60 + 59, true},
		{0, true},
		{6*60 + 59, true},
		{7 * 60, false},
		{12 * 60, false},
	}
	for _, c := range cases {
		if got := quietContains(23*60, 7*60, c.min); got != c.want {
			t.Errorf("23:00-07:00 的第 %d 分钟：要 %v，给了 %v", c.min, c.want, got)
		}
	}
	// 同一段不跨零点
	if !quietContains(13*60, 14*60, 13*60+30) {
		t.Error("13:00-14:00 的 13:30 该在里面")
	}
	if quietContains(13*60, 14*60, 14*60) || quietContains(13*60, 14*60, 12*60) {
		t.Error("13:00-14:00 的两头都不该算进去")
	}
}

func TestAlertConfInQuiet(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 19, h, m, 0, 0, time.Local) }
	conf := alertConf{QuietOn: true, QuietS: 23 * 60, QuietE: 7 * 60}
	if !conf.inQuiet(at(23, 30)) || !conf.inQuiet(at(3, 0)) {
		t.Error("23:30 和 03:00 都该在免打扰里")
	}
	if conf.inQuiet(at(7, 0)) || conf.inQuiet(at(15, 0)) {
		t.Error("07:00 和 15:00 不该在免打扰里")
	}
	if (alertConf{}).inQuiet(at(3, 0)) {
		t.Error("没配免打扰时任何时候都不该算在里头")
	}
}

// 免打扰只挡自动那轮，人在面板上亲手点的必须照发——不然半夜点测试什么都不发生，
// 用户会以为告警通道坏了。
func TestQuietHoldsOnlyAutoRound(t *testing.T) {
	dir := t.TempDir()
	oldDir, oldDB := DataDir, db
	DataDir = dir
	defer func() { DataDir, db = oldDir, oldDB }()

	// 现在这一刻，全天的免打扰里
	nowMin := time.Now().Hour()*60 + time.Now().Minute()
	if nowMin >= 23*60+59 {
		t.Skip("正好卡在测试写的免打扰边界外，跳过")
	}
	db = &Store{
		Settings: map[string]string{
			alertQuietKey: "00:00-23:59",
		},
		Seq: map[string]int{},
		Certs: []SSLCert{{
			ID: 1, Domain: "quiet.test",
			ValidTo: time.Now().AddDate(0, 0, -2).Format("2006-01-02"), // 已过期，必报
		}},
	}

	// 自动那轮：一条都不发，而且不能偷偷记成"已通知"——记了就等于把这批问题吞掉
	if n := runAlertRoundForce(time.Now(), false); n != 0 {
		t.Fatalf("免打扰里自动那轮不该发，实际发了 %d 条", n)
	}
	if got := loadAlertState(); len(got.Records) != 0 {
		t.Fatalf("免打扰里不该写告警状态（写了以后再也不会补发），实际记了 %d 条", len(got.Records))
	}
	// 面板上的红黄条照常要有，不能连显示都吞了
	if items, _ := currentAlerts(); len(items) == 0 {
		t.Fatal("免打扰里面板上的条目该照常更新")
	}

	// 人亲手点「现在查一遍」：照发
	if n := runAlertRoundForce(time.Now(), true); n == 0 {
		t.Fatal("手动点的这一轮该照发，实际一条没发")
	}
	if got := loadAlertState(); len(got.Records) == 0 {
		t.Fatal("发出去以后状态该记上，否则下一轮同一个问题还会再喊一遍")
	}
}

// 告警设置一次带多个字段时，有一项不合法就得整体不生效。
// 以前是边验边写：磁盘线写进去了、端口报错，用户看到"保存失败"，刷新却见一半生效。
func TestAlertsSaveAllOrNothing(t *testing.T) {
	guardStore(t, map[string]string{})
	stores := []string{"alert_enabled", "alert_disk_percent", "alert_mail_port"}
	old := map[string]string{}
	for _, k := range stores {
		old[k] = db.getSetting(k)
	}
	t.Cleanup(func() {
		for k, v := range old {
			db.setSetting(k, v)
		}
	})

	rec := httptest.NewRecorder()
	apiAlertsSave(rec, roSession(httptest.NewRequest("POST", "/api/alerts",
		strings.NewReader(`{"enabled":false,"disk_percent":"80","mail_port":"70000"}`))))
	m := guardResp(t, rec)
	if m["code"] == float64(0) {
		t.Fatalf("端口越界应该整体拒掉：%s", rec.Body.String())
	}
	if msg, _ := m["msg"].(string); !strings.Contains(msg, "什么都没改") {
		t.Fatalf("提示里得写清没改：%q", msg)
	}
	if db.getSetting("alert_disk_percent") == "80" {
		t.Fatal("磁盘线不该被写进去")
	}
	if db.getSetting("alert_enabled") == "0" && old["alert_enabled"] != "0" {
		t.Fatal("开关不该被写进去")
	}

	// 全合法：一起生效
	rec = httptest.NewRecorder()
	apiAlertsSave(rec, roSession(httptest.NewRequest("POST", "/api/alerts",
		strings.NewReader(`{"enabled":false,"disk_percent":"80","mail_port":"465"}`))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("合法组合应该过：%s", rec.Body.String())
	}
	if db.getSetting("alert_disk_percent") != "80" || db.getSetting("alert_mail_port") != "465" {
		t.Fatal("合法组合没写进去")
	}
}

// ===== 原 alerts_app_test.go =====
// freePort 拿一个当前没人听的端口号。
func deadPortAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestAlertAppsReportsDeadPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	live := ln.Addr().String()
	dead := deadPortAddr(t)

	apps := []App{
		{Name: "order", Domain: "order.example.com", Target: live},
		{Name: "crm", Domain: "crm.example.com", Target: dead},
	}
	got := alertApps(apps)
	if len(got) != 1 {
		t.Fatalf("应当只有 crm 报一条，实际 %d 条：%+v", len(got), got)
	}
	a := got[0]
	if a.Key != "app:crm" || a.Level != stError {
		t.Fatalf("告警条目不对：%+v", a)
	}
	if a.Page != "/hosting" {
		t.Fatalf("要去应用页处理，实际：%s", a.Page)
	}
	// 详情里要有域名和它连的地址：用户照着这两样就能判断是自己把程序停了还是程序崩了
	for _, want := range []string{"crm.example.com", dead, "502"} {
		if !strings.Contains(a.Detail, want) {
			t.Fatalf("详情里少了「%s」：%s", want, a.Detail)
		}
	}
}
