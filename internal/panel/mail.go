package panel

// 邮件提醒：只负责"发出去"，不搭邮件服务器。
// 发信配置直接用设置页「发到邮箱」那一套（告警也用它），不单开一份——
// 同一个人填两遍 SMTP，早晚填岔。

import (
	"fmt"
)

// mailNotifyOn 客户提醒总开关。默认关——不许升级完就自己往外发信，
// 得人去设置页勾一下。告警邮件不受它影响。
func mailNotifyOn() bool {
	if db == nil {
		return false
	}
	return db.getSetting("mail_notify_on") == "1"
}

// mailNotifyReady 给客户发提醒的最低要求：有服务器、有发件地址。
// 证书提醒和巡检摘要还要管理员收件人（c.To），那边单独判断。
func mailNotifyReady(c mailConf) bool {
	return c.Server != "" && c.From != ""
}

// ---------- 四封信的文案 ----------

// mailSiteLine 信里提站点：有域名写域名，没域名写端口，别写内部路径。
func mailSiteLine(s Site) string {
	if s.Domain != "" {
		return s.Domain
	}
	if s.Port > 0 && s.Port != 80 {
		return fmt.Sprintf("%s（本机 %d 端口）", s.Name, s.Port)
	}
	return s.Name
}

func mailContactLine(c Customer) string {
	if c.Phone != "" {
		return "电话 " + c.Phone
	}
	return "直接回这封邮件就行"
}

// mailExpiringText 到期前提醒。days 是还剩几天。
func mailExpiringText(c Customer, s Site, days int) (string, string) {
	when := "明天"
	if days > 1 {
		when = fmt.Sprintf("%d 天后", days)
	}
	subject := fmt.Sprintf("提醒：%s %s到期", mailSiteLine(s), when)
	body := fmt.Sprintf(`%s：

%s 到 %s 就到期了。

到期当天，网站会自动换成"已到期"的提示页——网站文件、数据库都还在，一个都不删。续费以后自动恢复，最多 6 小时。

续费联系：%s

—— %s
`, c.Name, mailSiteLine(s), s.ExpiresAt, mailContactLine(c), brandName())
	return subject, body
}

// mailExpiredText 已经停站了。
func mailExpiredText(c Customer, s Site) (string, string) {
	subject := fmt.Sprintf("你的网站 %s 到期了，已经暂停", mailSiteLine(s))
	body := fmt.Sprintf(`%s：

%s 已经过了到期日，网站暂停了，现在打开会看到"已到期"的提示页。

网站文件、数据库都还在，一个都没删。续费以后自动恢复，最多 6 小时。

续费联系：%s

—— %s
`, c.Name, mailSiteLine(s), mailContactLine(c), brandName())
	return subject, body
}

// mailRenewalText 续费成功。
func mailRenewalText(c Customer, s Site) (string, string) {
	subject := fmt.Sprintf("已续费：%s 能用到 %s", mailSiteLine(s), s.ExpiresAt)
	body := fmt.Sprintf(`%s：

%s 的续费已经记上，新的到期日是 %s。

站点已恢复正常。到期前我们会提前提醒，不用记日子。

—— %s
`, c.Name, mailSiteLine(s), s.ExpiresAt, brandName())
	return subject, body
}

// mailCertText 证书要到期了（或已经过期），发给管理员。
func mailCertText(domain, validTo string, days int) (string, string) {
	if days <= 0 {
		over := -days
		when := "今天"
		if over > 1 {
			when = fmt.Sprintf("%d 天前", over)
		}
		subject := fmt.Sprintf("证书过期了：%s（%s到期）", domain, when)
		body := fmt.Sprintf(`%s 的 HTTPS 证书 %s 就到期了，现在已经过期。

现在用 https 打开这个站，浏览器会先拦一道"此网站不安全"的红页，很多人看见这个就直接关掉了。

登录面板 → 网站加密锁 → 一键续期（或者重新申请一张），点一下就行；续完那道红页立马就没了。

—— %s
`, domain, validTo, brandName())
		return subject, body
	}
	subject := fmt.Sprintf("证书提醒：%s 还有 %d 天到期", domain, days)
	body := fmt.Sprintf(`%s 的 HTTPS 证书到 %s 就到期了，还剩 %d 天。

到期以后浏览器会提示"不安全"。网站照样能开，但客户看着心里发毛。

登录面板 → 网站加密锁 → 一键续期，点一下就行。

—— %s
`, domain, validTo, days, brandName())
	return subject, body
}
