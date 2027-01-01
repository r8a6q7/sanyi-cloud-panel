package panel

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ===== 原 alert_mail.go =====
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

// ===== 原 alert_rules.go =====
const (
	alertStateFile = "alerts_state.json"
	alertTick      = 5 * time.Minute
	alertCooldown  = 6 * time.Hour
	alertBootDelay = 60 * time.Second
	alertDiskWarn  = 85 // 磁盘占用百分比，超过就提醒
	alertCertWarn  = 30 // 证书剩余天数，少于就提醒
)

// Alert 是给页面看的一条告警。字段全部用大白话，不留术语。
type Alert struct {
	Key    string `json:"key"`    // 去重标识，例如 cert:example.com
	Level  string `json:"level"`  // error / warn
	Kind   string `json:"kind"`   // cert / disk / site / db / panel
	Title  string `json:"title"`  // 一句话说清出了什么事
	Detail string `json:"detail"` // 具体情况
	Action string `json:"action"` // 该怎么办
	Page   string `json:"page"`   // 去哪个页面处理
	Since  string `json:"since"`  // 什么时候开始不对劲
}

// ---------- 当前告警的内存缓存 ----------
var (
	alertCacheMu sync.RWMutex
	alertCache   []Alert
	alertCacheAt time.Time
	alertRoundMu sync.Mutex // 同一时刻只跑一轮扫描，避免重叠
)

func setAlertCache(items []Alert, at time.Time) {
	alertCacheMu.Lock()
	alertCache = items
	alertCacheAt = at
	alertCacheMu.Unlock()
}

// currentAlerts 给页面和接口用：只读缓存，绝不现场扫描。
func currentAlerts() ([]Alert, time.Time) {
	alertCacheMu.RLock()
	defer alertCacheMu.RUnlock()
	out := make([]Alert, len(alertCache))
	copy(out, alertCache)
	return out, alertCacheAt
}

// alertSnapshot 把要判断的数据一次性拷出来。
// 拷贝必须在锁里做完、探测必须在锁外做：站点探测最长要几秒，
// 拿着读锁不放会把所有写操作（建站、改设置）一起憋住。
// alertConf 是一次扫描要用的全部配置。
//
// 后台线程读 Settings 必须跟写请求互斥，否则就是 Go 里最狠的那种崩法：
// concurrent map read and map write——不是报错，是整个进程当场没了。
// 所以配置在锁里一次取全，出锁以后只用这份副本。
type alertConf struct {
	Enabled  bool
	DiskPct  int
	CertDays int
	Webhook  string
	Mail     mailConf
	QuietOn  bool
	QuietS   int // 免打扰起点，单位是"当天第几分钟"
	QuietE   int // 免打扰终点，跨零点的写法是 起点 > 终点
}

// inQuiet 这一刻在不在免打扰时段里。
func (c alertConf) inQuiet(now time.Time) bool {
	if !c.QuietOn {
		return false
	}
	return quietContains(c.QuietS, c.QuietE, now.Hour()*60+now.Minute())
}

func alertSnapshot() (sites []Site, certs []SSLCert, dbCount int, exts []Database, apps []App, conf alertConf) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	if db == nil {
		conf = alertConf{Enabled: true, DiskPct: alertDiskWarn, CertDays: alertCertWarn}
	} else {
		sites = append([]Site(nil), db.Sites...)
		certs = append([]SSLCert(nil), db.Certs...)
		// 应用也拷一份出锁：探活要连 TCP，拿着锁不放会把建站、改设置一起憋住
		apps = append([]App(nil), db.Apps...)
		// dbCount 只数"在这台机器上的库"：它被用来判断本机数据库服务是不是该在。
		// 把外部库数进来，一台只连云数据库的机器会天天被告知"数据库服务没起来"。
		for _, d := range db.Dbs {
			if d.External {
				exts = append(exts, d)
				continue
			}
			dbCount++
		}
		conf = alertConf{
			Enabled:  db.getSetting("alert_enabled") != "0",
			DiskPct:  alertDiskWarnPct(),
			CertDays: alertCertWarnDays(),
			Webhook:  strings.TrimSpace(db.getSetting("alert_webhook")),
			Mail:     loadMailConf(),
		}
	}
	if db != nil {
		// 免打扰也在这里读：跟其它设置同一把锁，后台线程绝不直接摸 Settings
		if st, en, ok := parseQuiet(db.getSetting(alertQuietKey)); ok {
			conf.QuietOn, conf.QuietS, conf.QuietE = true, st, en
		}
	}
	if conf.DiskPct == 0 {
		conf.DiskPct = alertDiskWarn
	}
	if conf.CertDays == 0 {
		conf.CertDays = alertCertWarn
	}
	return
}

func collectAlerts() []Alert {
	var out []Alert
	sites, certs, dbCount, exts, apps, conf := alertSnapshot()
	out = append(out, alertPanelWrite()...)
	out = append(out, alertDisks(conf.DiskPct)...)
	out = append(out, alertSites(sites)...)
	out = append(out, alertCerts(certs, conf.CertDays)...)
	out = append(out, alertCertRenew(certs)...)
	out = append(out, alertDatabase(dbCount)...)
	out = append(out, alertExternalDBs(exts)...)
	out = append(out, alertApps(apps)...)
	out = append(out, alertAppOrphans()...)
	out = append(out, alertSiteOrphans()...)
	out = append(out, alertUnrecordedDirs()...)
	out = append(out, alertBackupUnreadable()...)
	out = append(out, alertCronOrphans()...)
	out = append(out, alertCrond()...)
	out = append(out, alertNginxConfDrift()...)
	out = append(out, alertIsolatedMissing()...)
	out = append(out, alertPerfAndDefault()...)
	sort.SliceStable(out, func(i, j int) bool {
		return levelRank(out[i].Level) > levelRank(out[j].Level)
	})
	return out
}

func levelRank(level string) int {
	switch level {
	case stError:
		return 2
	case stWarn:
		return 1
	}
	return 0
}

// ===== 原 alert_conf.go =====
func alertEnabled() bool {
	if db == nil {
		return true
	}
	return db.getSetting("alert_enabled") != "0"
}

func alertDiskWarnPct() int {
	if db == nil {
		return alertDiskWarn
	}
	if v, err := strconv.Atoi(strings.TrimSpace(db.getSetting("alert_disk_percent"))); err == nil && v >= 50 && v <= 99 {
		return v
	}
	return alertDiskWarn
}

func alertCertWarnDays() int {
	if db == nil {
		return alertCertWarn
	}
	if v, err := strconv.Atoi(strings.TrimSpace(db.getSetting("alert_cert_days"))); err == nil && v >= 1 && v <= 90 {
		return v
	}
	return alertCertWarn
}

const alertQuietKey = "alert_quiet"

// parseQuiet 认 "23:00-07:00"。全角冒号、波浪号、"到"、"至" 都当分隔符，
// 用户手打这几种最多。起点等于终点直接判无效（分不出是要静音还是全天开着）。
func parseQuiet(s string) (start, end int, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, false
	}
	s = strings.ReplaceAll(s, "：", ":")
	s = strings.NewReplacer("~", "-", "～", "-", "至", "-", "到", "-", "—", "-", "–", "-").Replace(s)
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	a, okA := parseClock(parts[0])
	b, okB := parseClock(parts[1])
	if !okA || !okB || a == b {
		return 0, 0, false
	}
	return a, b, true
}

// parseClock "7:00" / "07:00" / "7" 都认，返回当天第几分钟。
func parseClock(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	hPart, mPart := s, "0"
	if i := strings.Index(s, ":"); i >= 0 {
		hPart, mPart = s[:i], s[i+1:]
	}
	h, err := strconv.Atoi(strings.TrimSpace(hPart))
	if err != nil || h < 0 || h > 23 {
		return 0, false
	}
	m, err := strconv.Atoi(strings.TrimSpace(mPart))
	if err != nil || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// quietContains 分钟数在不在区间里。起点比终点大就是跨零点（23:00-07:00）。
func quietContains(start, end, min int) bool {
	if start < end {
		return min >= start && min < end
	}
	return min >= start || min < end
}

func clockText(min int) string {
	return fmt.Sprintf("%02d:%02d", min/60, min%60)
}

// alertQuietSetting 原样读设置（handler 里用；后台线程请用 alertSnapshot 里那份）。
func alertQuietSetting() string {
	if db == nil {
		return ""
	}
	return strings.TrimSpace(db.getSetting(alertQuietKey))
}

// alertQuietText 页面显示用：配上就回 "23:00-07:00"，没配回空串。
func alertQuietText() (text string, nowIn bool) {
	st, en, ok := parseQuiet(alertQuietSetting())
	if !ok {
		return "", false
	}
	n := time.Now()
	return clockText(st) + "-" + clockText(en), quietContains(st, en, n.Hour()*60+n.Minute())
}

func alertWebhook() string {
	if db == nil {
		return ""
	}
	return strings.TrimSpace(db.getSetting("alert_webhook"))
}

func firstNonEmpty(items ...string) string {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// ===== 原 alert_backup.go =====
// 备份盘上有打不开的包，首页必须报出来。
//
// 为什么不报就等于没有这道保险：备份坏了不会让网站立刻挂，页面一切正常，
// 用户不会去看备份列表。等真出事那天点恢复，才发现唯一一份解不开——那时已经没得选。
// 所以只要盘上躺着一份"做完就验过、结论是打不开"的包，就在这里说清楚：
// 是哪几份、打不开的原因、现在该干什么。文件名不往标题里塞，标题只给结论。
func alertBackupUnreadable() []Alert {
	storeMu.RLock()
	newestID := 0
	for _, b := range db.Backups {
		if b.ID > newestID {
			newestID = b.ID
		}
	}
	var bad []BackupItem
	for _, b := range db.Backups {
		if b.VerifyState != backupVerifyBad {
			continue
		}
		// 文件本身已经不在的，备份列表里已经是"文件已不在"，
		// 那是另一件事（记录要清），这里不重复报。
		p, okName := backupArchivePath(b.Filename)
		if !okName {
			continue
		}
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		bad = append(bad, b)
	}
	storeMu.RUnlock()
	if len(bad) == 0 {
		return nil
	}
	// 新的排前面：出问题时人先关心"最近这份还能不能靠"
	sort.SliceStable(bad, func(i, j int) bool { return bad[i].ID > bad[j].ID })

	newestBad := bad[0].ID == newestID
	names := make([]string, 0, len(bad))
	for _, b := range bad {
		names = append(names, b.Filename)
	}
	shown := names
	if len(shown) > 3 {
		shown = append(shown[:3], "…等 "+itoa(len(names))+" 份")
	}

	var title, detail string
	lvl := stWarn
	if newestBad {
		// 最新那份就是废的：等于现在没有任何一份"最近写下的、确定能用"的备份垫底
		lvl = stError
		title = "最新做的那份备份打不开，现在手里没有能用的新备份"
		detail = "做完备份时面板顺着读了一遍，" + shown[0] + " 解不开。"
	} else {
		title = "有 " + itoa(len(bad)) + " 份备份打不开，别指望它们"
		detail = "这几份做完时就没解开：" + strings.Join(shown, "、") + "。"
	}
	if msg := strings.TrimSpace(bad[0].VerifyMsg); msg != "" {
		detail += "原因：" + strings.TrimSuffix(msg, "。") + "。"
	}
	detail += " 现在就去做一份新的备份，做完确认它显示「已验能解开」。打不开的这些可以删掉，留着只会在恢复时误导人。"

	return []Alert{{
		Key:    "backup:unreadable",
		Level:  lvl,
		Kind:   "备份",
		Title:  title,
		Detail: detail,
		Action: "去做一份新备份",
		Page:   "/backup",
	}}
}
