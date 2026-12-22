package main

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
	"fmt"
	"net/http"
	"time"
)

// TodoItem 是首页待办的一条。
type TodoItem struct {
	Level  string // error / warn / tip
	Title  string // 一句话说清要办什么
	Detail string // 为什么要办、不办会怎样
	Action string // 按钮文字
	Href   string // 点了去哪儿
}

const todoMax = 3

// buildTodos 拼首页待办。调用方：handleDashboard。
func buildTodos(r *http.Request) []TodoItem {
	u := currentUser(r)
	isAdmin := u != nil && u.Role == RoleAdmin
	mySites := visibleSites(r)
	myCerts := visibleCerts(r)

	var errs, warns, tips []TodoItem

	if db.getSetting("default_password_in_use") != "0" {
		errs = append(errs, TodoItem{
			Level: stError, Title: "还在用出厂密码",
			Detail: "出厂密码是写死在文档里的，谁都能试。改成只有你知道的，这一条就消失了。",
			Action: "去改密码", Href: "/settings",
		})
	}

	if isAdmin {
		alerts, _ := currentAlerts()
		for _, a := range alerts {
			it := TodoItem{
				Level: a.Level, Title: a.Title, Detail: a.Detail,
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
			Level: stWarn, Title: "网站还没上 https",
			Detail: "现在浏览器地址栏会显示「不安全」，有的手机浏览器还会直接拦。申请一张证书就好了，免费的。",
			Action: "去申请证书", Href: "/ssl",
		})
	}

	// 备份：最新一份整站包超过 7 天、或者压根没备过。
	if len(mySites) > 0 {
		if days, ok := daysSinceFullBackup(); !ok {
			tips = append(tips, TodoItem{
				Level: stWarn, Title: "一次整站备份都还没做过",
				Detail: "建站改东西之前先留一份，出事了能整套盖回来。点一下就行，不用停站。",
				Action: "去备份", Href: "/backup",
			})
		} else if days >= 7 {
			tips = append(tips, TodoItem{
				Level: stWarn, Title: fmt.Sprintf("上次整站备份是 %d 天前", days),
				Detail: "隔一周留一份比较稳。备份是打包整个面板和站点，跑的时候面板照常用。",
				Action: "去备份", Href: "/backup",
			})
		}
	}

	out := []TodoItem{}
	for _, list := range [][]TodoItem{errs, warns, tips} {
		for _, it := range list {
			if len(out) >= todoMax {
				return out
			}
			out = append(out, it)
		}
	}
	return out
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
