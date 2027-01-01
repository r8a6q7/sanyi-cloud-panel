package panel

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

type mailConf struct {
	Server string
	Port   int
	User   string
	Pass   string
	From   string
	To     string
	Mode   string // ssl / starttls / plain
}

func loadMailConf() mailConf {
	if db == nil {
		return mailConf{}
	}
	c := mailConf{
		Server: strings.TrimSpace(db.getSetting("alert_mail_server")),
		User:   strings.TrimSpace(db.getSetting("alert_mail_user")),
		Pass:   db.getSetting("alert_mail_pass"),
		From:   strings.TrimSpace(db.getSetting("alert_mail_from")),
		To:     strings.TrimSpace(db.getSetting("alert_mail_to")),
		Mode:   strings.ToLower(strings.TrimSpace(db.getSetting("alert_mail_mode"))),
	}
	if p, err := strconv.Atoi(strings.TrimSpace(db.getSetting("alert_mail_port"))); err == nil {
		c.Port = p
	}
	// 连服务器都没填，就不要猜端口和加密方式：页面上会显示成"已经配成 25 端口不加密"，
	// 让人以为填好了，其实一封信也发不出去。
	if c.Server == "" {
		return c
	}
	if c.Port == 0 {
		if c.Mode == "ssl" {
			c.Port = 465
		} else if c.Mode == "starttls" {
			c.Port = 587
		} else {
			c.Port = 25
		}
	}
	// 没写模式就按端口猜，省得用户还要懂这个
	if c.Mode == "" {
		switch c.Port {
		case 465:
			c.Mode = "ssl"
		case 587:
			c.Mode = "starttls"
		default:
			c.Mode = "plain"
		}
	}
	if c.From == "" {
		c.From = c.User
	}
	return c
}

func (c mailConf) ready() bool {
	return c.Server != "" && c.To != "" && c.From != ""
}

// 只允许 ASCII 的邮件地址；带逗号/分号/换行的直接拒，防止拿它往报文里注入头。
func validMailbox(s string) bool {
	if s == "" || len(s) > 254 {
		return false
	}
	if strings.ContainsAny(s, "\r\n,;<>\" \\") {
		return false
	}
	at := strings.Index(s, "@")
	return at > 0 && at < len(s)-1 && strings.Contains(s[at+1:], ".")
}

func sendMailConf(c mailConf, subject, body string) error {
	if !c.ready() {
		return fmt.Errorf("邮件配置不全")
	}
	return sendMailTo(c, c.To, subject, body)
}

// sendMailTo 发一封给指定收件人。告警发管理员、到期提醒发客户，都走这一条，
// 免得两套发信代码各错各的。
func sendMailTo(c mailConf, to, subject, body string) error {
	if c.Server == "" || c.From == "" {
		return fmt.Errorf("邮件配置不全")
	}
	if !validMailbox(to) {
		return fmt.Errorf("收件地址不像个邮箱：%s", to)
	}
	if !validMailbox(c.From) {
		return fmt.Errorf("发件地址不像个邮箱：%s", c.From)
	}
	addr := net.JoinHostPort(c.Server, strconv.Itoa(c.Port))
	msg := buildMail(c.From, to, subject, body)

	var conn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tlsCfg := &tls.Config{ServerName: c.Server, MinVersion: tls.VersionTLS12}
	if c.Mode == "ssl" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("连不上邮件服务器 %s：%w", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	client, err := smtp.NewClient(conn, c.Server)
	if err != nil {
		return fmt.Errorf("跟邮件服务器打招呼失败：%w", err)
	}
	defer client.Close()

	if c.Mode != "ssl" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("加密通道没建起来：%w", err)
			}
		} else if c.User != "" {
			// 明文还带密码 = 把密码白送给路上每一个人。宁可不发。
			return fmt.Errorf("这台服务器不支持加密（STARTTLS），填了账号密码就不能这么发。请改用 465 或 587 端口")
		}
	}
	if c.User != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return fmt.Errorf("邮件服务器不支持密码登录，请检查账号是否需要「授权码」而不是登录密码")
		}
		if err := client.Auth(smtp.PlainAuth("", c.User, c.Pass, c.Server)); err != nil {
			return fmt.Errorf("账号密码没通过：%w（很多国内邮箱要用「授权码」，不是登录密码）", err)
		}
	}
	if err := client.Mail("<" + c.From + ">"); err != nil {
		return fmt.Errorf("发件人被拒：%w", err)
	}
	if err := client.Rcpt("<" + to + ">"); err != nil {
		return fmt.Errorf("收件人被拒：%w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("开始发正文失败：%w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("正文没发完：%w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("收尾失败：%w", err)
	}
	return client.Quit()
}

// buildMail 手拼报文。中文标题必须编码，不然一堆邮箱会显示成乱码。
func buildMail(from, to, subject, body string) []byte {
	var b bytes.Buffer
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + encodeHeader(subject) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return b.Bytes()
}

func encodeHeader(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}
