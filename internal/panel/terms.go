package panel

import (
	"net/http"
	"strings"
)

// 开工前要说清的四句话。安装脚本和首次登录页共用这一份口径，
// 改这里就够，两边不会各说各的。
//
// 只留四条，别再往里加：条款越多，没几个人真读，反而等于没写。
var termsLines = []string{
	"本软件免费提供，按现状给你用。",
	"你的网站、数据库、密码全在你自己的服务器上，面板不往外传任何东西。",
	"删站、删库、改配置这类操作，面板会先备份，但按下去就是按了，误操作的后果得自己担。",
	"网站备案、内容合不合法，是网站主人的事。",
}

// termsText 给安装脚本和纯文本场景用的版本（一条一行）。
func termsText() string {
	return strings.Join(termsLines, "\n")
}

// needsTerms 这个人登录后要不要先过同意页。
// 会话来自 API 令牌时没有台账账号，不拦；老账号升级上来没同意过，也拦一次（就一次）。
func needsTerms(u *User) bool {
	if u == nil || u.ID == 0 {
		return false
	}
	return strings.TrimSpace(u.AgreedAt) == ""
}

// apiTermsAgree 用户点"同意"：记下时间，以后不再拦。
func apiTermsAgree(w http.ResponseWriter, r *http.Request) {
	s := sessionOf(r)
	if s == nil {
		errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
		return
	}
	for i := range db.Users {
		if db.Users[i].ID == s.UID {
			db.Users[i].AgreedAt = now()
			db.save()
			db.logOp(s.Username, "同意使用说明", "")
			okJSON(w, map[string]any{"agreed_at": db.Users[i].AgreedAt}, "ok")
			return
		}
	}
	errJSON(w, http.StatusForbidden, codeForbidden, "这个账号不是台账里的账号，没法记同意")
}

// handleAgree 同意页本体。已经同意过的人直接放走，不用再看第二遍。
func handleAgree(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if !needsTerms(u) {
		target := "/dashboard"
		if u != nil && u.Role == RoleClient {
			target = "/client/sites"
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	pd := pageBase(r, "agree")
	pd.Terms = termsLines
	renderPage(w, "agree", pd)
}
