package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ---------- 设置 ----------
func apiSettingsGet(w http.ResponseWriter, r *http.Request) {
	s := sessionOf(r)
	u := currentUser(r)
	role := ""
	if u != nil {
		role = u.Role
	}
	// 概况数字按身份给：站点管理员看到的是「他自己」的记录条数，
	// 不是全站数字。给他全站数字既没用，也等于告诉他别人折腾了多少。
	loginCount, opCount, dbCount := len(db.Logins), len(db.Ops), len(db.Dbs)
	if u != nil && u.Role != RoleAdmin {
		loginCount, opCount, dbCount = 0, 0, 0
		for _, l := range db.Logins {
			if l.Username == s.Username {
				loginCount++
			}
		}
		for _, o := range db.Ops {
			if o.Username == s.Username {
				opCount++
			}
		}
	}
	resp := map[string]any{
		"panel_name":      db.getSetting("panel_name"),
		"panel_version":   db.getSetting("panel_version"),
		"sys_guard":       sysGuardMode(),
		"username":        s.Username,
		"role":            role,
		"login_count":     loginCount,
		"operation_count": opCount,
		"site_count":      len(visibleSites(r)),
		"db_count":        dbCount,
	}
	// 落盘出没出错只告诉管理员：这是服务器的事，站点管理员看了也帮不上忙。
	if u != nil && u.Role == RoleAdmin {
		if e, at := saveFailState(); e != "" {
			resp["save_error"] = e
			resp["save_error_at"] = at
		}
	}
	okJSON(w, resp, "ok")
}

// 面板名会印在每页标题、侧栏和通知里，长度总得有个头。
const panelNameMaxLen = 60

func apiSettingsPanel(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	// 只读期间这个接口只认一件事：把它自己关掉。要是放开了改别的字段，
	// 那"只读"就有个后门——锁着还能从这儿换面板名、松动系统保护档位。
	if readonlyOn() {
		if strVal(m, "readonly") != "0" {
			failJSON(w, "面板正设成「只给人看」，这儿只能把它关掉，别的改不了", 1)
			return
		}
		readonlySet(false)
		db.logOp(sessionOf(r).Username, "关掉整机只读", "恢复可编辑")
		okJSON(w, nil, "已恢复：现在可以正常改了")
		return
	}
	// 一次请求可能同时带好几个字段。以前是边校验边落库：前两项写进去了，
	// 第三项校验不过就直接 return 报错——用户看到"保存失败"，其实前面几项已经生效了，
	// 再打开页面发现"一半改了"，也不知道该不该信那句失败。所以改成两段：
	// 先把每个字段都验一遍，全过了再一起写进去；中间有一项不过，一个字节都不动。
	newName := strings.TrimSpace(strVal(m, "panel_name"))
	if newName != "" {
		// 面板名会出现在每个页面的标题、侧栏和 IM 通知里，长度得有个头。
		// 之前只挡空值，有人写过上万字符，之后每渲染一页都得背着它。
		if utf8.RuneCountInString(newName) > panelNameMaxLen {
			failJSON(w, fmt.Sprintf("面板名太长了，%d 个字以内（现在 %d 个）——它会印在每页标题和侧栏上；这一次什么都没改", panelNameMaxLen, utf8.RuneCountInString(newName)), 1)
			return
		}
	}
	// 档位本身不设闸门：设成「只看不动」以后还得能改回来，否则面板就锁死了。
	// 但要留日志——谁在什么时候解开过锁，得查得到。
	newGuard := strings.ToLower(strings.TrimSpace(strVal(m, "sys_guard")))
	if newGuard != "" {
		switch newGuard {
		case sysGuardFull, sysGuardConfirm, sysGuardReadonly:
		default:
			failJSON(w, "保护档位只有三种：完全放开、改前确认、只看不动；这一次什么都没改", 1)
			return
		}
	}
	// 整机只读：开了以后，除了登录/登出和这一处，所有改东西的请求都在
	// storeGuard 里被挡下（见 readonly.go）。这里只负责开关本身，并留日志。
	newRO := strings.TrimSpace(strVal(m, "readonly"))
	if newRO != "" && newRO != "1" && newRO != "0" {
		failJSON(w, "整机只读只有开和关两种；这一次什么都没改", 1)
		return
	}

	// 校验都过了，这里才开始动台账
	who := sessionOf(r).Username
	if newName != "" {
		db.setSetting("panel_name", newName)
	}
	if newGuard != "" && newGuard != sysGuardMode() {
		db.setSetting(sysGuardKey, newGuard)
		zh := map[string]string{
			sysGuardFull:     "完全放开",
			sysGuardConfirm:  "改前确认",
			sysGuardReadonly: "只看不动",
		}[newGuard]
		db.logOp(who, "改系统操作保护档位", zh)
	}
	switch newRO {
	case "1":
		if !readonlyOn() {
			readonlySet(true)
			db.logOp(who, "打开整机只读", "只给人看，不改东西")
		}
	case "0":
		if readonlyOn() {
			readonlySet(false)
			db.logOp(who, "关掉整机只读", "恢复可编辑")
		}
	}
	okJSON(w, nil, "面板设置已保存")
}

func apiSettingsPassword(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	old := strVal(m, "old")
	newPw := strVal(m, "new")
	confirm := strVal(m, "confirm")
	if len(newPw) < 6 {
		failJSON(w, "新密码长度至少 6 位", 1)
		return
	}
	if newPw != confirm {
		failJSON(w, "两次输入的新密码不一致", 1)
		return
	}
	s := sessionOf(r)

	// 这条请求不占全局锁（bcrypt 要半秒，占着就是全站跟着等），
	// 所以这里分三段：读锁抄哈希 → 锁外算 → 写锁复核后落盘。
	storeMu.RLock()
	u := db.userByID(s.UID)
	var oldHash, role string
	if u != nil {
		oldHash, role = u.Password, u.Role
	}
	storeMu.RUnlock()
	if u == nil || !checkPassword(oldHash, old) {
		failJSON(w, "原密码错误", 1)
		return
	}
	// 两件慢活都在锁外：算新哈希（bcrypt）、造新令牌。
	newHash := hashPassword(newPw)
	newToken := randomToken()

	storeMu.Lock()
	// 锁外这一小会儿，可能另一个人已经把密码改了（两个窗口同时改）。
	// 哈希对不上就说明改过，直接拒，别拿旧密码算出来的哈希盖上去。
	u = db.userByID(s.UID)
	if u == nil || u.Password != oldHash {
		storeMu.Unlock()
		failCode(w, codeStateConflict, "刚才密码在别处被改过了，重新登录再改一次")
		return
	}
	u.Password = newHash
	u.SessToken = newToken // 轮换会话令牌：使所有旧会话立即失效
	db.save()
	if role == RoleAdmin {
		// 只有管理员改密才算"初始密码已作废"。站点管理员改自己的密码，
		// 不该把管理员的强制改密状态一起抹掉。
		db.setSetting("default_password_in_use", "0")
	}
	db.logOp(s.Username, "修改密码", "")
	storeMu.Unlock()

	if role == RoleAdmin {
		_ = os.Remove(filepath.Join(DataDir, "initial_password.txt"))
	}
	okJSON(w, nil, "密码修改成功，请重新登录")
}

// settingsLogRows 是设置页日志卡一次给多少条。卡头上写的就是「最近 50 条」，
// 接口以前把整本台账全塞过去：测试机攒到 183 条，这一张卡就撑出十几屏，
// 改个密码得先滚过一整墙日志，页面看着就乱。
const settingsLogRows = 50

func apiSettingsLogs(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("type")
	storeMu.RLock()
	if kind == "operation" {
		rows := lastRowsDesc(db.Ops, settingsLogRows)
		storeMu.RUnlock()
		okJSON(w, rows, "ok")
		return
	}
	rows := lastRowsDesc(db.Logins, settingsLogRows)
	storeMu.RUnlock()
	okJSON(w, rows, "ok")
}

// lastRowsDesc 取切片末尾 n 条，并按「最后发生的排最前」返回。
// 日志是顺着发生顺序往后 append 的，原样给前端最旧的在最上面，
// 想看刚才干了啥得一直滚到底。卡头写的是「最近」，那就把最近的放最上面。
// 返回空切片而不是 nil：序列化成 [] 前端不会炸，null 会。
func lastRowsDesc[T any](s []T, n int) []T {
	out := []T{}
	if n <= 0 || len(s) == 0 {
		return out
	}
	start := len(s) - n
	if start < 0 {
		start = 0
	}
	out = make([]T, 0, len(s)-start)
	for i := len(s) - 1; i >= start; i-- {
		out = append(out, s[i])
	}
	return out
}
