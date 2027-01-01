package panel

// 首页「今天要做什么」。
//
// 为什么做：以前首页第一屏是「新手三步 + 一堆统计卡」，装完用起来之后那三步全变灰，
// 统计卡是数字但不说"我该干什么"。小白的真实问题是"我今天打开面板要办哪件事"。
// 这里只挑最多三条，按"不改会出事 → 该做但没做 → 提醒一下"排序，每条都带一个按钮直接去办。
//
// 口径：
//   - 只给管理员看系统层的（告警、证书、备份）；站点管理员只看自己站点相关的那几条。
//   - 数据全用现成的：告警取缓存（currentAlerts），备份看台账里最新一份整站包，
//     不新增后台任务、不现场扫盘。
//   - 没有待办就返回空，页面说"今天没有要处理的事"，不硬凑。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// TodoItem 是首页待办的一条。
type TodoItem struct {
	Key    string // 稳定标识，用来记住"这条我不想看"
	Level  string // error / warn / tip
	Title  string // 一句话说清要办什么
	Detail string // 为什么要办、不办会怎样
	Action string // 按钮文字
	Href   string // 点了去哪儿
}

const todoMax = 3

// allTodos 按着急程度把所有待办算出来（不过滤"已忽略"、不截断）。
// buildTodos 在它上面做过滤和截断；反查某条待办的级别也用它。
func allTodos(r *http.Request) []TodoItem {
	u := currentUser(r)
	isAdmin := u != nil && u.Role == RoleAdmin
	mySites := visibleSites(r)
	myCerts := visibleCerts(r)

	var errs, warns, tips []TodoItem

	if db.getSetting("default_password_in_use") != "0" {
		errs = append(errs, TodoItem{
			Key: todoKeyPassword, Level: stError, Title: "还在用出厂密码",
			Detail: "出厂密码是写死在文档里的，谁都能试。改成只有你知道的，这一条就消失了。",
			Action: "去改密码", Href: "/settings",
		})
	}

	if isAdmin {
		alerts, _ := currentAlerts()
		for _, a := range alerts {
			it := TodoItem{
				Key: "alert:" + a.Key, Level: a.Level, Title: a.Title, Detail: a.Detail,
				Action: "去处理", Href: a.Page,
			}
			if it.Href == "" {
				it.Href = "/"
				it.Action = "看一下"
			}
			if a.Level == stError {
				errs = append(errs, it)
			} else {
				warns = append(warns, it)
			}
		}
	}

	// 有站在跑、但一张证书都没有：不是错，是"该做没做"，放提醒档。
	if len(mySites) > 0 && len(myCerts) == 0 {
		warns = append(warns, TodoItem{
			Key: todoKeyNoCert, Level: stWarn, Title: "网站还没上 https",
			Detail: "现在浏览器地址栏会显示「不安全」，有的手机浏览器还会直接拦。申请一张证书就好了，免费的。",
			Action: "去申请证书", Href: "/ssl",
		})
	}

	// 备份：最新一份整站包超过 7 天、或者压根没备过。
	if len(mySites) > 0 {
		if days, ok := daysSinceFullBackup(); !ok {
			tips = append(tips, TodoItem{
				Key: todoKeyBackup, Level: stWarn, Title: "一次整站备份都还没做过",
				Detail: "建站改东西之前先留一份，出事了能整套盖回来。点一下就行，不用停站。",
				Action: "去备份", Href: "/backup",
			})
		} else if days >= 7 {
			tips = append(tips, TodoItem{
				Key: todoKeyBackup, Level: stWarn, Title: fmt.Sprintf("上次整站备份是 %d 天前", days),
				Detail: "隔一周留一份比较稳。备份是打包整个面板和站点，跑的时候面板照常用。",
				Action: "去备份", Href: "/backup",
			})
		}
	}

	out := []TodoItem{}
	for _, list := range [][]TodoItem{errs, warns, tips} {
		out = append(out, list...)
	}
	return out
}

// buildTodos 是首页真正用的那份：去掉"已经说了先不管"的，最多留三条。
// 第二个返回值是"被收起且还没到期"的条数，页面据此给一个恢复入口。
func buildTodos(r *http.Request) ([]TodoItem, int) {
	off := todoDismissedToday()
	out := []TodoItem{}
	hidden := 0
	for _, it := range allTodos(r) {
		if off[it.Key] {
			hidden++
			continue
		}
		if len(out) >= todoMax {
			continue
		}
		out = append(out, it)
	}
	return out, hidden
}

// ---------- 「先不管」：记住、到期自己回来、随时能全部恢复 ----------
//
// 为什么要这个开关：提示挂久了会变成背景噪音，真出事那天也被当成"又是那条黄的"。
// 与其逼着人办，不如让他说"这一周别烦我"，到期自己回来。

const (
	todoKeyPassword = "pw-default"
	todoKeyNoCert   = "cert-none"
	todoKeyBackup   = "backup-stale"

	// 设置里存一份 JSON：{"cert-none":"2026-12-29","alert:cert:a.com":"2026-12-23"}
	// 值 = 忽略到哪一天（含当天）。过期条目读取时顺手丢掉，不留在台账里。
	todoDismissSetting = "todo_dismissed"
)

// 忽略多久：会出事的只压一天（怕真耽误），该做没做的压一周。
// 不给人"永久不提醒"这个选项——那等于把提示关掉，不如不做。
func todoSnoozeDays(level string) int {
	if level == stError {
		return 1
	}
	return 7
}

// todoDismissedToday 读台账，返回"今天还在忽略里"的 key 集合。
func todoDismissedToday() map[string]bool {
	out := map[string]bool{}
	today := time.Now().Format("2006-01-02")
	for k, until := range todoDismissMap() {
		if until >= today { // 字符串比较对 YYYY-MM-DD 成立
			out[k] = true
		}
	}
	return out
}

// todoDismissMap 解析设置里那份忽略清单（坏数据当空，不让首页因为一条脏记录起不来）。
func todoDismissMap() map[string]string {
	out := map[string]string{}
	raw := db.getSetting(todoDismissSetting)
	if raw == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]string{}
	}
	return out
}

// todoDismiss 记下"这条先不管"，返回忽略到哪天。
func todoDismiss(key, level string) (string, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false
	}
	m := todoDismissMap()
	until := time.Now().AddDate(0, 0, todoSnoozeDays(level)).Format("2006-01-02")
	m[key] = until
	// 顺手清掉已经过期的，台账别越攒越脏
	today := time.Now().Format("2006-01-02")
	for k, v := range m {
		if v < today {
			delete(m, k)
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", false
	}
	db.setSetting(todoDismissSetting, string(b))
	return until, true
}

// todoRestoreAll 一次全恢复：清空忽略清单，所有提示按现状重新算。
func todoRestoreAll() {
	db.setSetting(todoDismissSetting, "")
}

// todoLevelOf 反查某条待办的级别，决定忽略多久。查不到按提醒档（一周）。
func todoLevelOf(r *http.Request, key string) string {
	for _, it := range allTodos(r) {
		if it.Key == key {
			return it.Level
		}
	}
	// 查不到（比如情况刚好转、这条已经不该出现）：按提醒档给一周
	return stWarn
}

// daysSinceFullBackup 返回"最近一份整站备份是几天前"，第二个值是"到底有没有整站备份"。
// 只看 kind=full 的包；按包名里的时间戳排序不靠谱，直接取 CreatedAt 里最新的那一天。
func daysSinceFullBackup() (int, bool) {
	var newest time.Time
	found := false
	for _, b := range db.Backups {
		if b.Kind != "full" {
			continue
		}
		t, ok := parseBackupTime(b.CreatedAt)
		if !ok {
			continue
		}
		if !found || t.After(newest) {
			newest, found = t, true
		}
	}
	if !found {
		return 0, false
	}
	days := int(time.Since(newest).Hours() / 24)
	if days < 0 {
		days = 0
	}
	return days, true
}

// parseBackupTime 认备份台账里可能出现的几种时间写法：
// 2026-12-22 10:08 / 2026-12-22 10:08:30 / 2026-12-22T10:08:30+08:00。
// 认不出来就当没这条（宁可少提醒，也别把"三天前"说成"三年没备份"）。
func parseBackupTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		"2006-01-02 15:04:05", "2006-01-02 15:04",
		time.RFC3339, "2006-01-02T15:04:05", "2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ---------- 接口 ----------

// apiTodoDismiss 记住"这条先不管"。POST /api/todos/dismiss {"key":"cert-none"}
func apiTodoDismiss(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	key := strVal(m, "key")
	level := todoLevelOf(r, key)
	until, ok := todoDismiss(key, level)
	if !ok {
		failJSON(w, "没说是哪一条提示", 1)
		return
	}
	okJSON(w, map[string]any{"until": until, "days": todoSnoozeDays(level)}, "记住了")
}

// apiTodoRestore 一次全恢复。POST /api/todos/restore
func apiTodoRestore(w http.ResponseWriter, r *http.Request) {
	todoRestoreAll()
	okJSON(w, nil, "都放出来了")
}
