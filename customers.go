package main

// 客户层：客户档案、续费收款、到期日计算。
//
// 到期日的唯一真源是 Renewals 里最后一条已收款记录，Site.ExpiresAt 只是列表用的缓存。
// 这样客户续了钱，站不会赖在"已到期"上——每次写续费两边一起改，启动和巡检还会重算。

import (
	"fmt"
	"strings"
	"time"
)

const (
	PayMethodOffline = "offline" // 线下记账：现在唯一的收款方式
	PayStatusPaid    = "paid"    // 已收款（线下确认）
	PayStatusPending = "pending" // 待支付：留给以后的在线支付
)

const dateLayout = "2006-01-02"

// ---------- 查找 ----------

// customerIDForUser 登录账号对应的客户档案 ID，没有返回 0。
func customerIDForUser(uid int) int {
	for i := range db.Customers {
		if db.Customers[i].UserID == uid {
			return db.Customers[i].ID
		}
	}
	return 0
}

func findCustomer(id int) *Customer {
	for i := range db.Customers {
		if db.Customers[i].ID == id {
			return &db.Customers[i]
		}
	}
	return nil
}

// ---------- 客户档案 ----------

// addCustomer 建一个客户档案。名字必填，电话/微信/公司随便填。
func addCustomer(name, phone, wechat, company, note string) (*Customer, error) {
	if name == "" {
		return nil, fmt.Errorf("客户名字得填一个，个人写称呼、公司写公司名")
	}
	for _, c := range db.Customers {
		if c.Name == name {
			return nil, fmt.Errorf("已经有一个叫「%s」的客户了，重名以后对不上账", name)
		}
	}
	c := Customer{
		ID: db.next("customers"), Name: name, Phone: phone, Wechat: wechat,
		Company: company, Note: note, Status: 1, CreatedAt: now(),
	}
	db.Customers = append(db.Customers, c)
	// 返回切片里那个元素的指针，不能返回局部变量 c 的地址：
	// handler 后面还要改它的 UserID，改局部副本台账里不会变。
	return &db.Customers[len(db.Customers)-1], nil
}

// updateCustomer 改档案。名字不允许改成已有的。
func updateCustomer(id int, fields map[string]string) error {
	c := findCustomer(id)
	if c == nil {
		return fmt.Errorf("这个客户不存在")
	}
	// 邮箱先验，验不过就整个不落——免得改了一半又报错，参数对人还得多看两眼。
	if e, ok := fields["email"]; ok {
		e = strings.TrimSpace(e)
		if e != "" && !mailLike(e) {
			return fmt.Errorf("邮箱写得不像个邮箱，检查一下 @ 前后")
		}
		fields["email"] = e
	}
	if n := fields["name"]; n != "" && n != c.Name {
		for _, other := range db.Customers {
			if other.ID != id && other.Name == n {
				return fmt.Errorf("已经有一个叫「%s」的客户了", n)
			}
		}
		c.Name = n
	}
	for _, k := range []string{"phone", "wechat", "company", "note", "email"} {
		if v, ok := fields[k]; ok {
			switch k {
			case "phone":
				c.Phone = v
			case "wechat":
				c.Wechat = v
			case "company":
				c.Company = v
			case "note":
				c.Note = v
			case "email":
				c.Email = v
			}
		}
	}
	return nil
}

// setCustomerEmail 单改收信地址（建客户时顺手填的那种）。空串 = 清空。
func setCustomerEmail(id int, email string) error {
	email = strings.TrimSpace(email)
	if email != "" && !mailLike(email) {
		return fmt.Errorf("邮箱写得不像个邮箱，检查一下 @ 前后")
	}
	c := findCustomer(id)
	if c == nil {
		return fmt.Errorf("这个客户不存在")
	}
	c.Email = email
	return nil
}

// mailLike 只看"像不像个邮箱"：一个 @、两边都有东西、域名里有点。
// 不发验证信，也不联网查——写错了信发不出去，台账里会有记录。
func mailLike(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	if strings.Count(s, "@") != 1 {
		return false
	}
	at := strings.Index(s, "@")
	if at <= 0 || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	dot := strings.LastIndex(domain, ".")
	return dot > 0 && dot < len(domain)-1
}

// ---------- 支付通道（预留） ----------

// PaymentGateway 收款通道。现在只有"线下记账"一个实现；
// 以后接微信/支付宝，再写一个实现注册进来，续费和到期这套流程一行都不用改。
type PaymentGateway interface {
	// ID 通道标识，写进 Renewal.PayMethod。
	ID() string
	// Charge 发起一笔收款：线下通道直接确认收款，返回一句给人看的说明。
	Charge(s Site, amount float64) (hint string, err error)
}

// offlineGateway 线下记账：钱在线下收，面板只登记，不碰任何支付接口。
type offlineGateway struct{}

func (offlineGateway) ID() string { return PayMethodOffline }

func (offlineGateway) Charge(s Site, amount float64) (string, error) {
	return "线下收款已登记", nil
}

// paymentGateways 已注册的通道。在线支付以后加在这里。
var paymentGateways = map[string]PaymentGateway{
	PayMethodOffline: offlineGateway{},
}

// ---------- 续费与到期日 ----------

// nextRenewalWindow 这笔续费覆盖哪段时间：
// 还没到期就从到期日次日接上（不浪费客户已买的天数）；已经到期或没设过，就从今天起。
func nextRenewalWindow(expiresAt string, today time.Time, months int) (from, to string) {
	base := today
	if expiresAt != "" {
		if t, err := time.Parse(dateLayout, expiresAt); err == nil && t.AddDate(0, 0, 1).After(today) {
			base = t.AddDate(0, 0, 1)
		}
	}
	if months <= 0 {
		months = 12
	}
	return base.Format(dateLayout), base.AddDate(0, months, -1).Format(dateLayout)
}

// recordRenewal 登记一笔续费：写续费记录、同步站点到期日；
// 站点要是被"到期"停着，当场恢复（手动停的不恢复）。
// 返回给用户看的结果说明。
func recordRenewal(siteID int, amount float64, months int, method, note string, today time.Time) (string, error) {
	idx := -1
	for i := range db.Sites {
		if db.Sites[i].ID == siteID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", fmt.Errorf("站点不存在")
	}
	s := &db.Sites[idx]
	if method == "" {
		method = PayMethodOffline
	}
	gw, ok := paymentGateways[method]
	if !ok {
		return "", fmt.Errorf("这种收款方式面板还不支持，先用线下记账")
	}
	hint, err := gw.Charge(*s, amount)
	if err != nil {
		return "", err
	}
	from, to := nextRenewalWindow(s.ExpiresAt, today, months)
	r := Renewal{
		ID: db.next("renewals"), SiteID: siteID, Amount: amount, PayMethod: gw.ID(),
		PayStatus: PayStatusPaid, PeriodFrom: from, PeriodTo: to, Note: note, CreatedAt: now(),
	}
	db.Renewals = append(db.Renewals, r)
	s.ExpiresAt = to

	restored := false
	// 到期自动停的站，续费当场恢复；手动停的站（SuspendedBy=manual）不碰。
	if s.SuspendedBy == "expired" {
		if err := resumeExpiredSite(s); err != nil {
			return "", fmt.Errorf("续费记上了，但站点恢复失败：%v", err)
		}
		s.SuspendedBy = ""
		restored = true
	}
	msg := fmt.Sprintf("续费已登记（%s），站点能用到 %s", hint, to)
	if restored {
		msg += "，站点已经恢复打开"
	}

	// 续费成功：清掉上个周期发过的提醒，再把"已续费"的信塞进待发队列。
	// 这里只入队不发送——发信是网络活儿，不能占着锁、也不能让页面等着。
	if c := findCustomer(s.CustomerID); c != nil {
		c.MailSent = nil
		if strings.Contains(c.Email, "@") {
			sub, body := mailRenewalText(*c, *s)
			enqueueMail(c.ID, "renewal", c.Email, sub, body)
		}
	}
	return msg, nil
}

// recomputeExpiry 按续费记录重算站点到期日——续费记录是真源。
// 返回重算出的到期日，没有记录返回空串。
func recomputeExpiry(siteID int) string {
	latest := ""
	for _, r := range db.Renewals {
		if r.SiteID == siteID && r.PayStatus == PayStatusPaid && r.PeriodTo > latest {
			latest = r.PeriodTo
		}
	}
	return latest
}

// siteIsExpired 站点今天是否已到期。没设到期日的站永不到期。
func siteIsExpired(s Site, today time.Time) bool {
	if s.ExpiresAt == "" {
		return false
	}
	t, err := time.Parse(dateLayout, s.ExpiresAt)
	if err != nil {
		return false
	}
	return today.After(t)
}

// daysUntilExpiry 还有几天到期（负数表示已过期），没设到期日返回 0。
func daysUntilExpiry(s Site, today time.Time) int {
	if s.ExpiresAt == "" {
		return 0
	}
	t, err := time.Parse(dateLayout, s.ExpiresAt)
	if err != nil {
		return 0
	}
	return int(t.Sub(today).Hours() / 24)
}
