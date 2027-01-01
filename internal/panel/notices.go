package panel

import (
	"errors"
	"strings"
	"time"
)

// 公告：管理员在客户页发一条，客户登录后台顶部就看到一条横幅。
// 带开始/结束日期，到点自动出现、到点自动消失，不用人记着手动关。

const maxNoticeLen = 500

// noticeInWindow 这条公告今天该不该显示。
// 没填开始日期 = 立刻生效；没填结束日期 = 一直有效；两个按日期算，含头含尾。
func noticeInWindow(n Announcement, today time.Time) bool {
	if !n.Enabled {
		return false
	}
	d := today.Format(dateLayout)
	if n.StartsAt != "" && d < n.StartsAt {
		return false
	}
	if n.EndsAt != "" && d > n.EndsAt {
		return false
	}
	return true
}

// activeNotices 当前该显示的公告，新发的排前面。
func activeNotices(today time.Time) []Announcement {
	out := []Announcement{}
	for i := len(db.Notices) - 1; i >= 0; i-- {
		if noticeInWindow(db.Notices[i], today) {
			out = append(out, db.Notices[i])
		}
	}
	return out
}

// addNotice 发一条公告。内容必填，日期要么空要么是 YYYY-MM-DD。
func addNotice(content, startsAt, endsAt string) (*Announcement, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, errors.New("公告内容得写点什么，客户点开后台就看这一句")
	}
	if len([]rune(content)) > maxNoticeLen {
		return nil, errors.New("公告太长了，控制在 500 字以内，横幅上放不下更多")
	}
	for _, d := range []string{startsAt, endsAt} {
		if d == "" {
			continue
		}
		if _, err := time.Parse(dateLayout, d); err != nil {
			return nil, errors.New("日期要写成 2026-12-20 这样，别的写法面板认不出来")
		}
	}
	if startsAt != "" && endsAt != "" && startsAt > endsAt {
		return nil, errors.New("结束日期比开始日期还早，这条公告永远显示不出来")
	}
	n := Announcement{
		ID: db.next("notices"), Content: content, StartsAt: startsAt, EndsAt: endsAt,
		Enabled: true, CreatedAt: now(),
	}
	db.Notices = append(db.Notices, n)
	return &db.Notices[len(db.Notices)-1], nil
}

// setNoticeEnabled 开/关一条公告。关了立刻从客户后台消失，记录还留着可以再开。
func setNoticeEnabled(id int, enabled bool) error {
	for i := range db.Notices {
		if db.Notices[i].ID == id {
			db.Notices[i].Enabled = enabled
			return nil
		}
	}
	return errors.New("没有这条公告，可能已经被删了")
}

// deleteNotice 删一条公告。
func deleteNotice(id int) error {
	for i := range db.Notices {
		if db.Notices[i].ID == id {
			db.Notices = append(db.Notices[:i], db.Notices[i+1:]...)
			return nil
		}
	}
	return errors.New("没有这条公告，可能已经被删了")
}
