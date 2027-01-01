package panel

import (
	"net/http"
	"strings"
	"time"
)

// ---------- 公告接口 ----------

// apiNoticesList 管理员看全部公告（含已过期、已关的），客户页那一块用。
func apiNoticesList(w http.ResponseWriter, r *http.Request) {
	out := make([]Announcement, 0, len(db.Notices))
	for i := len(db.Notices) - 1; i >= 0; i-- {
		out = append(out, db.Notices[i])
	}
	okJSON(w, map[string]any{"items": out, "count": len(out)}, "ok")
}

// apiNoticesCreate 发一条公告。
func apiNoticesCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	n, err := addNotice(
		strVal(m, "content"),
		strings.TrimSpace(strVal(m, "starts_at")),
		strings.TrimSpace(strVal(m, "ends_at")),
	)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "发公告", n.Content)
	okJSON(w, map[string]any{"id": n.ID}, "公告发出去了")
}

// apiNoticesUpdate 开/关一条公告。
func apiNoticesUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	enabled := boolFromAny(m["enabled"], true)
	if err := setNoticeEnabled(id, enabled); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.save()
	act := "关掉公告"
	if enabled {
		act = "打开公告"
	}
	db.logOp(sessionOf(r).Username, act, itoa(id))
	msg := "公告关掉了，客户后台已经看不到"
	if enabled {
		msg = "公告打开了"
	}
	okJSON(w, nil, msg)
}

// apiNoticesDelete 删一条公告。
func apiNoticesDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	if err := deleteNotice(id); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "删除公告", itoa(id))
	okJSON(w, nil, "公告删掉了")
}

// apiMyNotices 客户后台用：现在该显示的公告。
func apiMyNotices(w http.ResponseWriter, r *http.Request) {
	okJSON(w, map[string]any{"items": activeNotices(time.Now())}, "ok")
}
