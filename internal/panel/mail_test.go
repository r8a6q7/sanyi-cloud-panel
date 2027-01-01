package panel

// 邮件提醒审核：文案、什么时候发、只发一次、发不出去怎么办。

import (
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mailSetup 干净台账 + 一套能连上的假邮件服务器 + 发信配置。
func mailSetup(t *testing.T, on bool) *fakeSMTP {
	t.Helper()
	srv := startFakeSMTP(t, fakeOpt{})
	db.Settings["alert_mail_server"] = "127.0.0.1"
	db.Settings["alert_mail_port"] = itoa(srv.Port)
	db.Settings["alert_mail_mode"] = "plain"
	db.Settings["alert_mail_from"] = "panel@x.com"
	db.Settings["alert_mail_to"] = "boss@y.com"
	if on {
		db.Settings["mail_notify_on"] = "1"
	} else {
		db.Settings["mail_notify_on"] = "0"
	}
	mailCoolClear()
	return srv
}

func TestMailTextsAreHuman(t *testing.T) {
	c := Customer{Name: "张老板", Phone: "138-0000-0000"}
	s := Site{Name: "zhang", Domain: "zhang.com", ExpiresAt: "2026-12-25"}

	sub, body := mailExpiringText(c, s, 7)
	if !strings.Contains(sub, "zhang.com") || !strings.Contains(sub, "7 天后") {
		t.Fatalf("到期提醒标题不对：%q", sub)
	}
	if !strings.Contains(body, "2026-12-25") || !strings.Contains(body, "138-0000-0000") {
		t.Fatalf("到期提醒正文缺到期日或电话：%s", body)
	}
	if !strings.Contains(body, "一个都不删") {
		t.Fatalf("正文要说清网站文件不删，实际：%s", body)
	}

	sub, body = mailExpiredText(c, s)
	if !strings.Contains(sub, "暂停") || !strings.Contains(body, "一个都没删") {
		t.Fatalf("停站通知不对：%q / %s", sub, body)
	}

	sub, body = mailRenewalText(c, s)
	if !strings.Contains(sub, "2026-12-25") || !strings.Contains(body, "恢复正常") {
		t.Fatalf("续费通知不对：%q / %s", sub, body)
	}

	sub, body = mailCertText("zhang.com", "2026-12-25", 3)
	if !strings.Contains(sub, "3 天") || !strings.Contains(body, "一键续期") {
		t.Fatalf("证书提醒不对：%q / %s", sub, body)
	}

	// 没填电话时不能出现空白的"电话 "
	_, body = mailExpiringText(Customer{Name: "李姐"}, s, 1)
	if strings.Contains(body, "电话 \n") || strings.Contains(body, "续费联系：\n") {
		t.Fatalf("没电话时正文留了个空电话：%s", body)
	}
}

func TestPlanMailsExpiringOncePerDay(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()

			today := startOfDay(time.Now())
			c, _ := addCustomer("张老板", "138-0000-0000", "", "", "")
			if err := setCustomerEmail(c.ID, "zhang@x.com"); err != nil {
				t.Fatal(err)
			}
			db.Sites = []Site{{
				ID: 1, Name: "zhang", Domain: "zhang.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, 7).Format(dateLayout),
			}}

			tasks := planMails(today)
			if len(tasks) != 1 || tasks[0].Kind != "expiring7" {
				t.Fatalf("7 天前该出一封到期提醒，实际 %+v", tasks)
			}
			if tasks[0].To != "zhang@x.com" {
				t.Fatalf("该发给客户，实际 %s", tasks[0].To)
			}

			// 发过就记上，同一天再算不能再出
			db.Customers[0].MailSent = map[string]string{"mail_expiring7:1": today.Format(dateLayout)}
			if got := planMails(today); len(got) != 0 {
				t.Fatalf("发过了不该再发，实际 %+v", got)
			}

			// 明天再看：已经记过这一档，不再发第二封（记的是"发过没有"，不是"几号"）
			if got := planMails(today.AddDate(0, 0, 1)); len(got) != 0 {
				t.Fatalf("发过之后第二天不该再发，实际 %+v", got)
			}

			// 面板关机错过第 7 天：第 5 天才开机，没记过的站要补一封，不能就此哑掉
			db.Customers[0].MailSent = nil
			db.Sites[0].ExpiresAt = today.AddDate(0, 0, 5).Format(dateLayout)
			got := planMails(today)
			if len(got) != 1 || got[0].Kind != "expiring7" {
				t.Fatalf("错过第 7 天，剩 5 天该补一封，实际 %+v", got)
			}
			if !strings.Contains(got[0].Subject, "5 天") {
				t.Fatalf("补发的信该写还剩 5 天，实际标题 %q", got[0].Subject)
			}

			// 剩 1 天再来一封
			db.Sites[0].ExpiresAt = today.AddDate(0, 0, 1).Format(dateLayout)
			if got := planMails(today); len(got) != 1 || got[0].Kind != "expiring1" {
				t.Fatalf("剩 1 天该出一封，实际 %+v", got)
			}
		})
	})
}

func TestPlanMailsNoEmailNoMail(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			c, _ := addCustomer("没邮箱的客户", "", "", "", "")
			db.Sites = []Site{{
				ID: 1, Name: "s1", Domain: "s1.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, 7).Format(dateLayout),
			}}
			if got := planMails(today); len(got) != 0 {
				t.Fatalf("客户没邮箱就不该发，实际 %+v", got)
			}
		})
	})
}

func TestPlanMailsExpiredOnlyOnceEver(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			c, _ := addCustomer("张老板", "", "", "", "")
			setCustomerEmail(c.ID, "zhang@x.com")
			db.Sites = []Site{{
				ID: 1, Name: "zhang", Domain: "zhang.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, -1).Format(dateLayout),
			}}
			got := planMails(today)
			if len(got) != 1 || got[0].Kind != "expired" || got[0].MarkKey != "mail_expired:1" {
				t.Fatalf("过期站该出一封停站通知，实际 %+v", got)
			}
			db.Customers[0].MailSent = map[string]string{"mail_expired:1": today.Format(dateLayout)}
			// 停站通知一个站一辈子一封，隔一天也不该再发
			if again := planMails(today.AddDate(0, 0, 3)); len(again) != 0 {
				t.Fatalf("停站通知不该反复发，实际 %+v", again)
			}

			// 同一个老板的第二个站也到期了：按客户记的话这里就不吭声了，必须还发
			db.Sites = append(db.Sites, Site{
				ID: 2, Name: "zhang2", Domain: "zhang2.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, -1).Format(dateLayout),
			})
			again := planMails(today)
			if len(again) != 1 || again[0].Kind != "expired" || again[0].MarkKey != "mail_expired:2" {
				t.Fatalf("第二个站到期也该单独发一封，实际 %+v", again)
			}
		})
	})
}

func TestPlanMailsCertGates(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			db.Certs = []SSLCert{{ID: 1, Domain: "a.com", ValidTo: today.AddDate(0, 0, 10).Format(dateLayout)}}

			got := planMails(today)
			if len(got) != 1 || got[0].Kind != "cert" || got[0].To != "boss@y.com" {
				t.Fatalf("证书剩 10 天该给管理员发一封，实际 %+v", got)
			}
			// 记过之后同一天不再发
			db.Settings[got[0].GlobalKey] = today.Format(dateLayout)
			if again := planMails(today); len(again) != 0 {
				t.Fatalf("证书提醒发过不该再发，实际 %+v", again)
			}

			// 换一张新证书（到期时间不同），剩 2 天该走 3 天那一档
			db.Certs[0].ValidTo = today.AddDate(0, 0, 2).Format(dateLayout)
			got = planMails(today)
			if len(got) != 1 || !strings.Contains(got[0].Subject, "2 天") {
				t.Fatalf("新证书剩 2 天该出一封，实际 %+v", got)
			}
		})
	})
}

func TestRunMailRoundReallySends(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			c, _ := addCustomer("张老板", "138-0000-0000", "", "", "")
			setCustomerEmail(c.ID, "zhang@x.com")
			db.Sites = []Site{{
				ID: 1, Name: "zhang", Domain: "zhang.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, 7).Format(dateLayout),
			}}

			if n := runMailRound(time.Now()); n != 1 {
				t.Fatalf("该发出去 1 封，实际 %d", n)
			}
			raw := srv.Data()
			if !strings.Contains(raw, "To: zhang@x.com") {
				t.Fatalf("收件人不对：%s", raw)
			}
			if !strings.Contains(raw, "Subject: =?UTF-8?B?") {
				t.Fatalf("中文标题没编码：%s", raw)
			}
			if len(db.MailLogs) != 1 || !db.MailLogs[0].OK {
				t.Fatalf("台账该记一条成功，实际 %+v", db.MailLogs)
			}
			if db.Customers[0].MailSent["mail_expiring7:1"] != today.Format(dateLayout) {
				t.Fatalf("该记下今天发过，实际 %+v", db.Customers[0].MailSent)
			}

			// 再跑一轮不能重复发
			if n := runMailRound(time.Now()); n != 0 {
				t.Fatalf("第二轮不该再发，实际 %d", n)
			}
			if len(db.MailLogs) != 1 {
				t.Fatalf("台账不该多一条，实际 %d 条", len(db.MailLogs))
			}
		})
	})
}

func TestMailNotifyOffStops(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, false)
			defer srv.Close()
			today := startOfDay(time.Now())
			c, _ := addCustomer("张老板", "", "", "", "")
			setCustomerEmail(c.ID, "zhang@x.com")
			db.Sites = []Site{{
				ID: 1, Name: "zhang", Domain: "zhang.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, 7).Format(dateLayout),
			}}
			if got := planMails(today); len(got) != 0 {
				t.Fatalf("关掉以后不该算出发信任务，实际 %+v", got)
			}
			if n := runMailRound(time.Now()); n != 0 {
				t.Fatalf("关掉以后一封都不该发，实际 %d", n)
			}
		})
	})
}

func TestRenewalQueuesMailAndClearsMarks(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			c, _ := addCustomer("张老板", "138-0000-0000", "", "", "")
			setCustomerEmail(c.ID, "zhang@x.com")
			db.Customers[0].MailSent = map[string]string{"expired": today.Format(dateLayout)}
			db.Sites = []Site{{
				ID: 1, Name: "zhang", Domain: "zhang.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, -1).Format(dateLayout), SuspendedBy: "",
			}}

			if _, err := recordRenewal(1, 300, 12, "", "", time.Now()); err != nil {
				t.Fatalf("登记续费失败：%v", err)
			}
			if len(db.MailQueue) != 1 || db.MailQueue[0].Kind != "renewal" {
				t.Fatalf("续费后该往队列里塞一封，实际 %+v", db.MailQueue)
			}
			if db.Customers[0].MailSent != nil {
				t.Fatalf("续费后提醒记录该清空，实际 %+v", db.Customers[0].MailSent)
			}

			// 下一轮就该发出去，发完队列清空
			if n := runMailRound(time.Now()); n != 1 {
				t.Fatalf("队列里那封该发出去，实际 %d", n)
			}
			if len(db.MailQueue) != 0 {
				t.Fatalf("发成功后队列该清空，实际 %+v", db.MailQueue)
			}
			if !strings.Contains(mailPlainBody(srv.Data()), "续费已经记上") {
				t.Fatalf("发出去的信不对：%s", srv.Data())
			}
		})
	})
}

func TestMailQueueGivesUpAfterThreeTries(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			// 用一个保证解析不出来的域名（.invalid 是 RFC 保留的测试域）。
			// 以前是"起个假服务器再关掉、拿它那个端口"，那个端口回头可能
			// 被同一台机器上的别的进程抢走，测试就会偶发地"连上了、发了出去"。
			db.Settings["alert_mail_server"] = "panel-smtp-test.invalid"
			db.Settings["alert_mail_port"] = "25"
			db.Settings["alert_mail_mode"] = "plain"
			db.Settings["alert_mail_from"] = "panel@x.com"
			db.Settings["alert_mail_to"] = "boss@y.com"
			db.Settings["mail_notify_on"] = "1"
			db.MailQueue = []MailQueueItem{{
				ID: 1, Kind: "renewal", To: "zhang@x.com",
				Subject: "已续费", Body: "正文", CreatedAt: now(),
			}}

			for i := 0; i < 3; i++ {
				mailCoolClear()
				runMailRound(time.Now())
			}
			if len(db.MailQueue) != 0 {
				t.Fatalf("试满 3 次该放弃，队列里还剩 %+v", db.MailQueue)
			}
			found := false
			for _, l := range db.MailLogs {
				if !l.OK && strings.Contains(l.Err, "3 次") {
					found = true
				}
			}
			if !found {
				t.Fatalf("放弃时该在台账里留一笔，实际 %+v", db.MailLogs)
			}
		})
	})
}

// mailPlainBody 把发出去的报文解回人能看的正文，用来断言内容。
func mailPlainBody(raw string) string {
	i := strings.Index(raw, "\r\n\r\n")
	if i < 0 {
		return ""
	}
	enc := strings.ReplaceAll(raw[i+4:], "\r\n", "")
	dec, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return ""
	}
	return string(dec)
}

func TestMailLogKeepsRecent(t *testing.T) {
	withTestDB(t, func() {
		for i := 0; i < maxMailLogs+20; i++ {
			appendMailLog(MailLog{At: now(), To: "a@b.com", Subject: "s", OK: true})
		}
		if len(db.MailLogs) != maxMailLogs {
			t.Fatalf("台账该只留 %d 条，实际 %d", maxMailLogs, len(db.MailLogs))
		}
	})
}

// 邮箱填错了（a@b 这种），不许算成任务：算出来的话每轮都发、每轮都失败，
// 台账一会儿就刷满，日志也跟着滚屏。
func TestPlanMailsBadEmailNeverSent(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			c, _ := addCustomer("邮箱填错的客户", "", "", "", "")
			db.Customers[0].Email = "zhang@localhost" // 没有点，按格式算填错
			db.Sites = []Site{{
				ID: 1, Name: "z", Domain: "z.com", CustomerID: c.ID,
				ExpiresAt: today.AddDate(0, 0, 7).Format(dateLayout),
			}}

			if got := planMails(today); len(got) != 0 {
				t.Fatalf("邮箱格式不对不该算出发信任务，实际 %+v", got)
			}
			if n := runMailRound(time.Now()); n != 0 {
				t.Fatalf("不该真的去发，实际发了 %d 封", n)
			}
			if len(db.MailLogs) != 0 {
				t.Fatalf("不该往台账里写失败记录，实际 %+v", db.MailLogs)
			}
		})
	})
}

// 证书已经过期了，更得吭声——以前这里直接跳过，最该报的时候哑了。
func TestPlanMailsCertExpiredStillWarns(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			db.Certs = []SSLCert{{
				ID: 1, Domain: "old.com",
				ValidTo: today.AddDate(0, 0, -4).Format(dateLayout),
			}}

			got := planMails(today)
			if len(got) != 1 || got[0].Kind != "cert" {
				t.Fatalf("过期证书该给管理员发一封，实际 %+v", got)
			}
			if !strings.Contains(got[0].Subject, "过期") {
				t.Fatalf("标题得说清是过期了，实际 %q", got[0].Subject)
			}
			// 发过就记上，同一张证书不再天天报
			db.Settings[got[0].GlobalKey] = today.Format(dateLayout)
			if again := planMails(today); len(again) != 0 {
				t.Fatalf("同一张过期证书不该反复发，实际 %+v", again)
			}
		})
	})
}

// 证书换掉以后，旧证书那些"发过没发过"的记录要清掉，不然设置表越滚越大。
func TestPlanMailsCleansStaleCertKeys(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			srv := mailSetup(t, true)
			defer srv.Close()
			today := startOfDay(time.Now())
			db.Settings["mail_cert:gone.com:2026-01-01:15"] = "2026-01-01"
			db.Settings["mail_cert:gone.com:2026-01-01:3"] = "2026-01-01"
			db.Certs = []SSLCert{{
				ID: 1, Domain: "new.com",
				ValidTo: today.AddDate(0, 0, 10).Format(dateLayout),
			}}

			planMails(today)

			if _, ok := db.Settings["mail_cert:gone.com:2026-01-01:15"]; ok {
				t.Fatal("旧证书的记录该被清掉，实际还在")
			}
			if _, ok := db.Settings["mail_cert:gone.com:2026-01-01:3"]; ok {
				t.Fatal("旧证书的记录该被清掉，实际还在")
			}
			// 顺手确认没把别的设置清掉
			if db.Settings["alert_mail_server"] == "" {
				t.Fatal("清旧记录时误伤了别的设置")
			}
		})
	})
}

// 开关接口走一遍：读 → 开 → 再读 → 关。顺带确认"邮箱没填全"的时候
// 打开会被明确告知发不出去，而不是让人以为开了就能发。
func TestMailNotifyAPIRoundTrip(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}

			get := func() string {
				w := httptest.NewRecorder()
				apiMailNotifyGet(w, asAdmin(httptest.NewRequest("GET", "/api/mail/notify", nil)))
				if w.Code != 200 {
					t.Fatalf("读状态该 200，实际 %d", w.Code)
				}
				return w.Body.String()
			}
			post := func(body string) string {
				w := httptest.NewRecorder()
				r := asAdmin(httptest.NewRequest("POST", "/api/mail/notify", strings.NewReader(body)))
				r.Header.Set("Content-Type", "application/json")
				apiMailNotifySave(w, r)
				return w.Body.String()
			}

			if b := get(); !strings.Contains(b, `"on":false`) {
				t.Fatalf("默认该是关着的，实际 %s", b)
			}

			// 邮箱还没填，打开要明确说"填好之前发不出去"
			if b := post(`{"on":true}`); !strings.Contains(b, "填好之前") {
				t.Fatalf("邮箱没填全时该提示发不出去，实际 %s", b)
			}
			if db.getSetting("mail_notify_on") != "1" {
				t.Fatal("开关该已经打开")
			}
			if b := get(); !strings.Contains(b, `"on":true`) {
				t.Fatalf("再读该是开着的，实际 %s", b)
			}

			if b := post(`{"on":false}`); !strings.Contains(b, "关掉") {
				t.Fatalf("关掉该有明确回话，实际 %s", b)
			}
			if db.getSetting("mail_notify_on") != "0" {
				t.Fatal("开关该已经关上")
			}

			// 没带 on 字段：拒绝，不能悄悄当成关
			db.Settings["mail_notify_on"] = "1"
			if b := post(`{}`); !strings.Contains(b, "没说要开还是关") {
				t.Fatalf("缺字段该拒绝，实际 %s", b)
			}
			if db.getSetting("mail_notify_on") != "1" {
				t.Fatal("被拒的请求不该改动开关")
			}
		})
	})
}
