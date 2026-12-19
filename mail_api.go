package main

// 邮件提醒的接口。
// 发信服务器、账号、授权码、收件人都在「发到邮箱」那张卡片里（跟告警共用），
// 这里只管一件事：客户提醒开不开、发过哪些信。

import (
	"net/http"
)

// mailLogsNewestFirst 把发信台账倒过来（新的在上）。调用方持锁。
func mailLogsNewestFirst() []MailLog {
	logs := make([]MailLog, 0, maxMailLogs)
	for i := len(db.MailLogs) - 1; i >= 0; i-- {
		if len(logs) >= maxMailLogs {
			break
		}
		logs = append(logs, db.MailLogs[i])
	}
	return logs
}

// apiMailNotifyGet 客户提醒的状态 + 最近发信台账。
func apiMailNotifyGet(w http.ResponseWriter, r *http.Request) {
	// 这里读的设置、台账、队列，发信循环那头也在动，必须有锁兜着。
	// 但锁是 storeGuard 给的：这条路由是 GET，它已经给整段请求拿了全局读锁。
	// 这里再 storeMu.RLock() 是同一把锁重入——平时能过，只要恰好有写请求排队，
	// 这个读锁就会卡在自己身上，直到超时。handler 里一律不再拿全局锁。
	c := loadMailConf()
	on := mailNotifyOn()
	ready := mailNotifyReady(c)
	nq := len(db.MailQueue)
	logs := mailLogsNewestFirst()

	okJSON(w, map[string]any{
		"on":     on,
		"ready":  ready,
		"server": c.Server,
		"from":   c.From,
		"to":     c.To,
		"queue":  nq,
		"logs":   logs,
	}, "ok")
}

// apiMailNotifySave 开关客户提醒。关掉只是不再发，配好的邮箱一点都不动。
func apiMailNotifySave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	if _, ok := m["on"]; !ok {
		failJSON(w, "没说要开还是关", 1)
		return
	}
	on := boolFromAny(m["on"], false)

	// 写设置要挡住并发读：这条路由是 POST，storeGuard 已经拿着全局写锁了，
	// 这里再 storeMu.Lock() 就是不可重入锁重入，当场自锁、整站排队，只能重启。
	if on {
		db.Settings["mail_notify_on"] = "1"
	} else {
		db.Settings["mail_notify_on"] = "0"
	}
	db.save()
	c := loadMailConf()
	ready := mailNotifyReady(c)

	act := "关掉客户邮件提醒"
	if on {
		act = "打开客户邮件提醒"
	}
	db.logOp(sessionOf(r).Username, "改客户邮件提醒", act)

	if on && !ready {
		okJSON(w, nil, "打开了，但上面「发到邮箱」还没填全，填好之前一封信也发不出去")
		return
	}
	msg := "客户邮件提醒关掉了，到期、停站都不会再发信"
	if on {
		msg = "客户邮件提醒打开了"
	}
	okJSON(w, nil, msg)
}

// apiMailLogs 单独拉发信台账。
func apiMailLogs(w http.ResponseWriter, r *http.Request) {
	// 同 apiMailNotifyGet：读锁由 storeGuard 给，这里不再自己拿。
	logs := mailLogsNewestFirst()
	nq := len(db.MailQueue)
	okJSON(w, map[string]any{"items": logs, "count": len(logs), "queue": nq}, "ok")
}
