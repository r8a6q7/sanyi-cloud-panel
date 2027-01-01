package panel

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

func alertCheckedAt(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Format("2006-01-02 15:04:05")
}

func apiAlerts(w http.ResponseWriter, r *http.Request) {
	// 只读缓存，绝不在这里现场扫描：扫描要连每个站点，站点多的时候能把页面
	// 拖到十几秒。缓存是空的就老实说"还在查"，前端自己去触发一次。
	items, at := currentAlerts()
	overall := stOK
	for _, it := range items {
		if it.Level == stError {
			overall = stError
			break
		}
		if it.Level == stWarn {
			overall = stWarn
		}
	}
	c := loadMailConf()
	// 令牌调用（AI、脚本）只给"有没有配"，不给具体地址：
	// 飞书/钉钉机器人的地址里就带着能往群里发东西的钥匙。
	quietText, quietIn := alertQuietText()
	byToken := strings.HasPrefix(sessionOf(r).Username, "api:")
	hook, srv, usr, to := alertWebhook(), c.Server, c.User, c.To
	if byToken {
		hook, srv, usr, to = "", "", "", ""
	}
	okJSON(w, map[string]any{
		"items":         items,
		"overall":       overall,
		"checked_at":    alertCheckedAt(at),
		"enabled":       alertEnabled(),
		"disk_percent":  alertDiskWarnPct(),
		"cert_days":     alertCertWarnDays(),
		"webhook_on":    alertWebhook() != "",
		"webhook":       hook,
		"mail_on":       c.ready(),
		"mail_server":   srv,
		"mail_port":     c.Port,
		"mail_user":     usr,
		"mail_pass_set": c.Pass != "",
		"mail_mode":     c.Mode,
		"mail_to":       to,
		"mail_from":     c.From,
		"quiet":         quietText,
		"quiet_in":      quietIn,
	}, "")
}

func apiAlertsSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	// 跟面板设置一个道理：一次可能带一大堆字段，以前边验边写，
	// 中间第 4 项不合格就 return，前 3 项已经进台账——用户看到"保存失败"，
	// 刷新却发现一半生效了，不知道该信哪一句。现在先全部验完攒进 writes，
	// 有一项不过就整体拒绝、一个字节不动，全过才一次性落库。
	writes := map[string]string{}
	if v, ok := m["enabled"]; ok {
		if b, ok := v.(bool); ok {
			if b {
				writes["alert_enabled"] = "1"
			} else {
				writes["alert_enabled"] = "0"
			}
		}
	}
	if v := strings.TrimSpace(strVal(m, "disk_percent")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 50 || n > 99 {
			failJSON(w, "磁盘提醒线要在 50 到 99 之间；这一次什么都没改", 1)
			return
		}
		writes["alert_disk_percent"] = strconv.Itoa(n)
	}
	if v := strings.TrimSpace(strVal(m, "cert_days")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			failJSON(w, "证书提前提醒天数要在 1 到 90 之间；这一次什么都没改", 1)
			return
		}
		writes["alert_cert_days"] = strconv.Itoa(n)
	}
	if _, ok := m["quiet"]; ok {
		q := strings.TrimSpace(strVal(m, "quiet"))
		if q == "" {
			writes[alertQuietKey] = ""
		} else {
			st, en, ok := parseQuiet(q)
			if !ok {
				failJSON(w, "免打扰时段要写成「23:00-07:00」这样，起点和终点不能一样；不分免打扰就留空；这一次什么都没改", 1)
				return
			}
			// 存回规范样子：7:0 这种草稿也归一成 07:00
			writes[alertQuietKey] = clockText(st) + "-" + clockText(en)
		}
	}
	if _, ok := m["webhook"]; ok {
		hook := strings.TrimSpace(strVal(m, "webhook"))
		if hook != "" && !strings.HasPrefix(hook, "https://") && !strings.HasPrefix(hook, "http://") {
			failJSON(w, "webhook 地址要以 http:// 或 https:// 开头（从机器人设置里复制那个完整网址）；这一次什么都没改", 1)
			return
		}
		writes["alert_webhook"] = hook
	}
	// 邮件：传了字段才改，空字符串表示"清空"，密码留空表示"不改"
	for _, k := range []string{"alert_mail_server", "alert_mail_user", "alert_mail_to", "alert_mail_from"} {
		short := strings.TrimPrefix(k, "alert_mail_")
		if _, ok := m[short]; ok {
			writes[k] = strings.TrimSpace(strVal(m, short))
		}
	}
	if _, ok := m["mail_port"]; ok {
		p := strings.TrimSpace(strVal(m, "mail_port"))
		if p != "" {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				failJSON(w, "邮件端口不对；这一次什么都没改", 1)
				return
			}
		}
		writes["alert_mail_port"] = p
	}
	if _, ok := m["mail_mode"]; ok {
		mode := strings.ToLower(strings.TrimSpace(strVal(m, "mail_mode")))
		switch mode {
		case "", "ssl", "starttls", "plain":
			writes["alert_mail_mode"] = mode
		default:
			failJSON(w, "加密方式只有三种：SSL、STARTTLS、不加密；这一次什么都没改", 1)
			return
		}
	}
	if v, ok := m["mail_pass"]; ok {
		if s, _ := v.(string); s != "" {
			writes["alert_mail_pass"] = s
		}
	}
	if b, _ := m["mail_pass_clear"].(bool); b {
		writes["alert_mail_pass"] = ""
	}
	// 校验都过了，这里才开始动台账
	for k, v := range writes {
		db.setSetting(k, v)
	}
	db.logOp(sessionOf(r).Username, "修改告警设置", "")
	okJSON(w, nil, "告警设置已保存")
}

func apiAlertsTest(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	which := strings.TrimSpace(strVal(m, "channel"))
	subject := brandName() + "：这是一条测试通知"
	body := "收到这条，说明告警通道是通的。\n\n以后服务器出事（磁盘快满、证书要过期、网站打不开），就会用这个通道告诉你。\n\n（这条是你在面板上点「发测试」触发的，不是真出事）"
	switch which {
	case "webhook":
		hook := alertWebhook()
		if hook == "" {
			failJSON(w, "还没填 webhook 地址", 1)
			return
		}
		if err := postWebhook(hook, subject+"\n\n"+body); err != nil {
			failJSON(w, "没发出去："+err.Error(), 1)
			return
		}
		okJSON(w, nil, "测试消息发出去了，去群里看看有没有")
	case "mail":
		c := loadMailConf()
		if !c.ready() {
			failJSON(w, "邮件还没配全（服务器、收件人必填）", 1)
			return
		}
		if err := sendMailConf(c, subject, body); err != nil {
			failJSON(w, "没发出去："+err.Error(), 1)
			return
		}
		okJSON(w, nil, "测试邮件发出去了，去收件箱看看（可能进垃圾箱）")
	case "all", "":
		var errs []string
		if hook := alertWebhook(); hook != "" {
			if err := postWebhook(hook, subject+"\n\n"+body); err != nil {
				errs = append(errs, "webhook："+err.Error())
			}
		}
		if c := loadMailConf(); c.ready() {
			if err := sendMailConf(c, subject, body); err != nil {
				errs = append(errs, "邮件："+err.Error())
			}
		}
		if len(errs) > 0 {
			failJSON(w, "有的没发出去："+strings.Join(errs, "；"), 1)
			return
		}
		okJSON(w, nil, "测试消息发出去了")
	default:
		failJSON(w, "不知道要测哪个通道", 1)
	}
}

func apiAlertsScan(w http.ResponseWriter, r *http.Request) {
	n := runAlertRoundForce(time.Now(), true)
	items, at := currentAlerts()
	msg := "查完了"
	if _, in := alertQuietText(); in {
		if n > 0 {
			msg = "查完了。现在虽然在免打扰时段里，这次是你亲手点的，照样发出来了"
		} else {
			msg = "查完了。现在是免打扰时段，自动那一轮不会往外发，面板上照样能看到红黄条"
		}
	}
	okJSON(w, map[string]any{
		"items": items, "checked_at": alertCheckedAt(at), "notified": n,
	}, msg)
}
