package panel

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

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
