package panel

import (
	"os"
	"strings"
	"time"
)

// certCoversHost 台账里有没有一张证书能覆盖这个域名，而且文件真在盘上。
// 文件不在的不算——配置里写一个不存在的证书路径，nginx 当场起不来。
func certCoversHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || db == nil {
		return false
	}
	for _, c := range db.Certs {
		if !certCoversDomain(c, host) {
			continue
		}
		if c.CertPath == "" || c.KeyPath == "" {
			continue
		}
		if _, err := os.Stat(c.CertPath); err != nil {
			continue
		}
		if _, err := os.Stat(c.KeyPath); err != nil {
			continue
		}
		return true
	}
	return false
}

// certCoversDomain 这张证书管不管这个域名。老记录没有 Domains 字段，
// 就只有 Domain 一个名字，不能把 nil 当成"什么都能管"。
func certCoversDomain(c SSLCert, domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return false
	}
	if strings.ToLower(strings.TrimSpace(c.Domain)) == d {
		return true
	}
	for _, n := range c.Domains {
		if strings.ToLower(strings.TrimSpace(n)) == d {
			return true
		}
	}
	return false
}

// siteCertFor 找这个域名能用的证书：台账里有、两个文件都真在盘上。
// 文件不在就返回空——配置里只要写上一个不存在的证书路径，
// nginx -t 当场失败，这台机器上所有站点一起起不来。
func siteCertFor(domain string) (certPath, keyPath string) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" || db == nil {
		return "", ""
	}
	for i := len(db.Certs) - 1; i >= 0; i-- {
		c := db.Certs[i]
		// 先看"就是这个名字"的老记录；再看"这张证书覆盖了它没有"——
		// 只认完全相等的话，一张 example.com + www.example.com 的证书
		// 拿给 www 那个站用时就找不到，等于白申请。
		if !certCoversDomain(c, d) {
			continue
		}
		if c.CertPath == "" || c.KeyPath == "" {
			continue
		}
		if _, err := os.Stat(c.CertPath); err != nil {
			continue
		}
		if _, err := os.Stat(c.KeyPath); err != nil {
			continue
		}
		return c.CertPath, c.KeyPath
	}
	return "", ""
}

// siteCertBrief 给网站列表算那一格"加密锁"：现在到底有没有锁、锁到哪天。
// 判据和真正下发配置用的是同一套（siteCertFor 会核台账 + 核两个文件在不在），
// 不另立一套"看着像有"的判断——列表上绿的、实际打不开，比不显示更糟。
func siteCertBrief(domain string) (state, text string) {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return "nohost", "没域名"
	}
	if cp, kp := siteCertFor(d); cp == "" || kp == "" {
		return "none", "没有"
	}
	// 台账里最后一条覆盖这个名字的记录，就是现在生效的那张证书
	rec, ok := SSLCert{}, false
	if db != nil {
		for i := len(db.Certs) - 1; i >= 0; i-- {
			if certCoversDomain(db.Certs[i], d) {
				rec, ok = db.Certs[i], true
				break
			}
		}
	}
	if !ok {
		// 文件在、台账没这条：说不出到期日，但锁确实是好的
		return "ok", "已装好"
	}
	t := certExpiryTime(rec.ValidTo)
	if t.IsZero() {
		return "ok", "已装好"
	}
	now := time.Now()
	if now.After(t) {
		return "expired", "已过期"
	}
	// 按"还剩几天"给，小白看得懂；离得远就直接说到期日
	days := int(t.Sub(now) / (24 * time.Hour))
	if days <= 14 {
		if days <= 0 {
			return "soon", "今天到期"
		}
		return "soon", "还剩 " + itoa(days) + " 天"
	}
	return "ok", "有效至 " + t.Format("01-02")
}

// certExpiryTime 按本机时区解析到期时间。parseCertDate 用的是 time.Parse（按 UTC 算），
// 拿它跟 time.Now() 比会差出 8 小时，"还剩 1 天"可能被算成"今天到期"。
func certExpiryTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, l := range []string{"2006-01-02 15:04:05", "2006-01-02", time.RFC3339} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t
		}
	}
	return parseCertDate(s)
}
