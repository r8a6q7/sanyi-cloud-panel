package main

// 邮件提醒的调度：什么时候发、发给谁、发过没发过。
// 一封信都不在接口里等——续费那种"当场发生"的事先塞队列，由这里的循环取走。

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// ---------- 冷却 ----------

// 发信失败后歇一会儿再试，别每两分钟就去敲一次邮箱服务器。
// 认证错了、服务器不通这类问题，敲一万次也没用，还刷日志。
var (
	mailCoolMu   sync.Mutex
	mailCoolTill time.Time
)

func mailCooling() bool {
	mailCoolMu.Lock()
	defer mailCoolMu.Unlock()
	return time.Now().Before(mailCoolTill)
}

func mailCoolDown(d time.Duration) {
	mailCoolMu.Lock()
	mailCoolTill = time.Now().Add(d)
	mailCoolMu.Unlock()
}

func mailCoolClear() {
	mailCoolMu.Lock()
	mailCoolTill = time.Time{}
	mailCoolMu.Unlock()
}

// ---------- 该发什么 ----------

// mailTask 一封该发的信。MarkKey 非空表示发成功后记在客户身上；
// GlobalKey 非空表示记在设置里（证书提醒，键里带到期时间）。
type mailTask struct {
	Kind       string
	CustomerID int
	To         string
	Subject    string
	Body       string
	MarkKey    string
	GlobalKey  string
}

// startOfDay 把时间归一到当天 0 点，算"还剩几天"才不会被时分数歪。
func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

// dayGap a 比 b 晚几天。两边都先归一到 0 点。
func dayGap(a, b time.Time) int {
	a = startOfDay(a)
	b = startOfDay(b)
	return int(a.Sub(b).Hours() / 24)
}

// planMails 算这一轮该发哪些信。纯读台账，必须在锁内调用（storeMu）。
// 幂等：同一件事同一天只出一封；续费后客户身上的记录清了，下一个周期重新算。
func planMails(today time.Time) []mailTask {
	if !mailNotifyOn() {
		return nil
	}
	conf := loadMailConf()
	if !mailNotifyReady(conf) {
		return nil
	}
	day := today.Format(dateLayout)
	out := make([]mailTask, 0, 4)

	// 1) 客户：到期前 7 天、前 1 天、到期停站
	for _, s := range db.Sites {
		if s.CustomerID == 0 || strings.TrimSpace(s.ExpiresAt) == "" {
			continue
		}
		c := findCustomer(s.CustomerID)
		if c == nil || !strings.Contains(c.Email, "@") {
			continue
		}
		if siteIsExpired(s, today) {
			// 停站通知一辈子一封；续费时清了记录，下次再到期才会再发。
			if c.MailSent["expired"] == "" {
				sub, body := mailExpiredText(*c, s)
				out = append(out, mailTask{
					Kind: "expired", CustomerID: c.ID, To: c.Email,
					Subject: sub, Body: body, MarkKey: "expired",
				})
			}
			continue
		}
		switch days := daysUntilExpiry(s, today); days {
		case 7:
			if c.MailSent["expiring7"] != day {
				sub, body := mailExpiringText(*c, s, 7)
				out = append(out, mailTask{
					Kind: "expiring7", CustomerID: c.ID, To: c.Email,
					Subject: sub, Body: body, MarkKey: "expiring7",
				})
			}
		case 1:
			if c.MailSent["expiring1"] != day {
				sub, body := mailExpiringText(*c, s, 1)
				out = append(out, mailTask{
					Kind: "expiring1", CustomerID: c.ID, To: c.Email,
					Subject: sub, Body: body, MarkKey: "expiring1",
				})
			}
		}
	}

	// 2) 证书：剩 15 天、剩 3 天各一封，发给管理员。
	if validMailbox(conf.To) {
		for _, cert := range db.Certs {
			t := parseCertDate(cert.ValidTo)
			if t.IsZero() {
				continue
			}
			days := dayGap(t, today)
			if days <= 0 {
				continue
			}
			gate := 0
			switch {
			case days <= 3:
				gate = 3
			case days <= 15:
				gate = 15
			}
			if gate == 0 {
				continue
			}
			key := fmt.Sprintf("mail_cert:%s:%s:%d", cert.Domain, cert.ValidTo, gate)
			if db.getSetting(key) != "" {
				continue
			}
			sub, body := mailCertText(cert.Domain, cert.ValidTo, days)
			out = append(out, mailTask{
				Kind: "cert", To: conf.To, Subject: sub, Body: body, GlobalKey: key,
			})
		}
	}
	return out
}

// ---------- 队列 ----------

// enqueueMail 往待发队列里塞一封。调用方负责 db.save()。
func enqueueMail(customerID int, kind, to, subject, body string) {
	if customerID <= 0 || !strings.Contains(to, "@") {
		return
	}
	db.MailQueue = append(db.MailQueue, MailQueueItem{
		ID: db.next("mail_queue"), Kind: kind, CustomerID: customerID,
		To: to, Subject: subject, Body: body, CreatedAt: now(),
	})
}

// appendMailLog 记一笔发信台账，只留最近 maxMailLogs 条。调用方持锁。
func appendMailLog(entry MailLog) {
	db.MailLogs = append(db.MailLogs, entry)
	if len(db.MailLogs) > maxMailLogs {
		db.MailLogs = append([]MailLog(nil), db.MailLogs[len(db.MailLogs)-maxMailLogs:]...)
	}
}

// removeMailQueue 从队列里删掉一条。调用方持锁。
func removeMailQueue(id int) {
	out := db.MailQueue[:0]
	for _, it := range db.MailQueue {
		if it.ID != id {
			out = append(out, it)
		}
	}
	db.MailQueue = out
}

// bumpMailQueueTries 失败一次计数加一；到 3 次就放弃，
// 在台账里留一笔失败记录，别让它在队列里烂着。调用方持锁。
func bumpMailQueueTries(id int, reason string) {
	for i := range db.MailQueue {
		if db.MailQueue[i].ID != id {
			continue
		}
		db.MailQueue[i].Tries++
		if db.MailQueue[i].Tries >= 3 {
			it := db.MailQueue[i]
			appendMailLog(MailLog{
				At: now(), To: it.To, Subject: it.Subject, OK: false,
				Err: "试了 3 次都没发出去：" + reason,
			})
			db.MailQueue = append(db.MailQueue[:i], db.MailQueue[i+1:]...)
		}
		return
	}
}

// ---------- 一轮 ----------

// mailResult 一封信的结果。队列的和台账算出来的都放这里，记账时统一处理。
type mailResult struct {
	task    mailTask
	queue   MailQueueItem
	isQueue bool
	ok      bool
	err     string
}

// runMailRound 发一轮：先清队列，再按台账算该发的。返回成功发出的封数。
// 分三段加锁：算账（锁内）→ 发信（锁外，网络慢不能占着锁）→ 记账（锁内）。
func runMailRound(nowT time.Time) int {
	if mailCooling() {
		return 0
	}

	storeMu.Lock()
	if !mailNotifyOn() {
		storeMu.Unlock()
		return 0
	}
	conf := loadMailConf()
	if !mailNotifyReady(conf) {
		storeMu.Unlock()
		return 0
	}
	today := startOfDay(nowT)
	day := today.Format(dateLayout)
	queue := append([]MailQueueItem(nil), db.MailQueue...)
	if len(queue) > 20 {
		queue = queue[:20]
	}
	tasks := planMails(today)
	storeMu.Unlock()

	if len(queue) == 0 && len(tasks) == 0 {
		return 0
	}

	results := make([]mailResult, 0, len(queue)+len(tasks))
	var lastErr error

	for _, it := range queue {
		err := sendMailTo(conf, it.To, it.Subject, it.Body)
		r := mailResult{queue: it, isQueue: true, ok: err == nil}
		if err != nil {
			r.err = err.Error()
			lastErr = err
			log.Printf("邮件提醒：给 %s 发的「%s」没成：%v", it.To, it.Subject, err)
		}
		results = append(results, r)
	}
	for _, t := range tasks {
		err := sendMailTo(conf, t.To, t.Subject, t.Body)
		r := mailResult{task: t, ok: err == nil}
		if err != nil {
			r.err = err.Error()
			lastErr = err
			log.Printf("邮件提醒：给 %s 发的「%s」没成：%v", t.To, t.Subject, err)
		}
		results = append(results, r)
	}

	storeMu.Lock()
	sent := 0
	for _, r := range results {
		to := r.task.To
		subject := r.task.Subject
		if r.isQueue {
			to, subject = r.queue.To, r.queue.Subject
		}
		if !r.ok {
			if r.isQueue {
				bumpMailQueueTries(r.queue.ID, r.err)
			} else {
				appendMailLog(MailLog{At: now(), To: to, Subject: subject, OK: false, Err: r.err})
			}
			continue
		}
		sent++
		if r.isQueue {
			removeMailQueue(r.queue.ID)
		} else {
			if r.task.CustomerID > 0 && r.task.MarkKey != "" {
				if c := findCustomer(r.task.CustomerID); c != nil {
					if c.MailSent == nil {
						c.MailSent = map[string]string{}
					}
					c.MailSent[r.task.MarkKey] = day
				}
			}
			if r.task.GlobalKey != "" {
				db.Settings[r.task.GlobalKey] = day
			}
		}
		appendMailLog(MailLog{At: now(), To: to, Subject: subject, OK: true})
	}
	db.save()
	storeMu.Unlock()

	if lastErr != nil {
		mailCoolDown(5 * time.Minute)
	} else if sent > 0 {
		mailCoolClear()
	}
	return sent
}

// ---------- 每日摘要 ----------

// digestLines 巡检摘要：把今天要人看一眼的事列出来。没问题就返回空。
// 读台账，调用方持锁。
func digestLines(today time.Time) []string {
	var expired, soon []string
	for _, s := range db.Sites {
		if strings.TrimSpace(s.ExpiresAt) == "" {
			continue
		}
		if siteIsExpired(s, today) {
			expired = append(expired, mailSiteLine(s))
			continue
		}
		if d := daysUntilExpiry(s, today); d >= 0 && d <= 7 {
			soon = append(soon, fmt.Sprintf("%s（还剩 %d 天）", mailSiteLine(s), d))
		}
	}
	var certs []string
	for _, c := range db.Certs {
		t := parseCertDate(c.ValidTo)
		if t.IsZero() {
			continue
		}
		if d := dayGap(t, today); d > 0 && d <= 15 {
			certs = append(certs, fmt.Sprintf("%s（还剩 %d 天）", c.Domain, d))
		}
	}
	var noMail []string
	for _, c := range db.Customers {
		if strings.Contains(c.Email, "@") {
			continue
		}
		hasSite := false
		for _, s := range db.Sites {
			if s.CustomerID == c.ID && strings.TrimSpace(s.ExpiresAt) != "" {
				hasSite = true
				break
			}
		}
		if hasSite {
			noMail = append(noMail, c.Name)
		}
	}

	var out []string
	if len(expired) > 0 {
		out = append(out, fmt.Sprintf("%d 个站已经到期停着：%s", len(expired), strings.Join(expired, "、")))
	}
	if len(soon) > 0 {
		out = append(out, fmt.Sprintf("%d 个站 7 天内到期：%s", len(soon), strings.Join(soon, "、")))
	}
	if len(certs) > 0 {
		out = append(out, fmt.Sprintf("%d 张证书 15 天内到期：%s", len(certs), strings.Join(certs, "、")))
	}
	if len(noMail) > 0 {
		out = append(out, fmt.Sprintf("%d 个客户没填邮箱，到期提醒发不出去：%s", len(noMail), strings.Join(noMail, "、")))
	}
	return out
}

// maybeSendDigest 每天早 8 点这一轮发巡检摘要：有事就发，没事只在周一发一封报平安。
func maybeSendDigest(nowT time.Time) {
	if nowT.Hour() != 8 {
		return
	}
	storeMu.Lock()
	conf := loadMailConf()
	if !mailNotifyOn() || !mailNotifyReady(conf) || !strings.Contains(conf.To, "@") {
		storeMu.Unlock()
		return
	}
	today := startOfDay(nowT)
	day := today.Format(dateLayout)
	if db.getSetting("mail_digest_date") == day {
		storeMu.Unlock()
		return
	}
	lines := digestLines(today)
	storeMu.Unlock()

	isMonday := nowT.Weekday() == time.Monday
	if len(lines) == 0 && !isMonday {
		// 没事、也不是周一：记下来，这一个小时别再算
		storeMu.Lock()
		db.Settings["mail_digest_date"] = day
		db.save()
		storeMu.Unlock()
		return
	}

	var subject, body string
	if len(lines) == 0 {
		subject = "巡检：一切正常"
		body = fmt.Sprintf("今天巡检看了一圈，网站、证书、客户到期都没事。\n\n—— %s\n", brandName())
	} else {
		subject = fmt.Sprintf("巡检：今天有 %d 件事要你看一眼", len(lines))
		body = "今天巡检结果：\n\n"
		for _, l := range lines {
			body += "· " + l + "\n"
		}
		body += fmt.Sprintf("\n登录面板看看，该续的续、该换的换。\n\n—— %s\n", brandName())
	}

	if err := sendMailTo(conf, conf.To, subject, body); err != nil {
		// 摘要不是关键信，失败就记一笔、当天不再试——别在八点这一小时里
		// 每两分钟敲一次邮箱服务器。
		log.Printf("邮件提醒：巡检摘要没发出去：%v", err)
		storeMu.Lock()
		db.Settings["mail_digest_date"] = day
		appendMailLog(MailLog{At: now(), To: conf.To, Subject: subject, OK: false, Err: err.Error()})
		db.save()
		storeMu.Unlock()
		return
	}
	storeMu.Lock()
	db.Settings["mail_digest_date"] = day
	appendMailLog(MailLog{At: now(), To: conf.To, Subject: subject, OK: true})
	db.save()
	storeMu.Unlock()
}

// startMailLoop 发信常驻：启动 45 秒后第一轮，之后每 2 分钟一轮。
// 每轮都便宜（台账在内存里算，配置没开就直接返回），所以能跑得这么勤，
// 这样续费通知两三分钟内就出去了，不用等 6 小时。
func startMailLoop() {
	safeGo("邮件提醒", func() {
		time.Sleep(45 * time.Second)
		runMailRound(time.Now())
		t := time.NewTicker(2 * time.Minute)
		defer t.Stop()
		for range t.C {
			n := time.Now()
			runMailRound(n)
			maybeSendDigest(n)
		}
	})
}
