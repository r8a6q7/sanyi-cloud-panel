package main

// 邮件提醒的接口。
// 发信服务器、账号、授权码、收件人都在「发到邮箱」那张卡片里（跟告警共用），
// 这里只管一件事：客户提醒开不开、发过哪些信。

import (
	"net/http"
)

// apiMailNotifyGet 客户提醒的状态 + 最近发信台账。
func apiMailNotifyGet(w http.ResponseWriter, r *http.Request) {
	c := loadMailConf()
	logs := make([]MailLog, 0, maxMailLogs)
	for i := len(db.MailLogs) - 1; i >= 0; i-- {
		logs = append(logs, db.MailLogs[i])
	}
	okJSON(w, map[string]any{
		"on":     mailNotifyOn(),
		"ready":  mailNotifyReady(c),
		"server": c.Server,
		"from":   c.From,
		"to":     c.To,
		"queue":  len(db.MailQueue),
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
	if on {
		db.Settings["mail_notify_on"] = "1"
	} else {
		db.Settings["mail_notify_on"] = "0"
	}
	db.save()
	act := "关掉客户邮件提醒"
	if on {
		act = "打开客户邮件提醒"
	}
	db.logOp(sessionOf(r).Username, "改客户邮件提醒", act)

	c := loadMailConf()
	if on && !mailNotifyReady(c) {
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
	logs := make([]MailLog, 0, maxMailLogs)
	for i := len(db.MailLogs) - 1; i >= 0; i-- {
		logs = append(logs, db.MailLogs[i])
	}
	okJSON(w, map[string]any{"items": logs, "count": len(logs), "queue": len(db.MailQueue)}, "ok")
}
