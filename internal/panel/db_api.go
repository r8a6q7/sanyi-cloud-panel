package panel

import (
	"fmt"
	"net/http"
	"os"
	"strings"
)

// ---------- 数据库 ----------
func apiDatabasesList(w http.ResponseWriter, r *http.Request) {
	// 抹掉密码再发：这个接口只读钥匙就能调，密码不能跟着出去
	okJSON(w, paginate(r, redactDatabases(db.Dbs)), "ok")
}

func apiDatabasesDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// 这条路径不在全局锁里跑（见 pathSelfLocked）：大库导出要几十秒到几分钟、
	// DROP 也是外部命令，整段占着写锁就是全站陪着等。锁自己拿，分三段：
	// 读锁取记录 → 锁外干活 → 写锁落账。
	storeMu.RLock()
	var rec Database
	found := false
	for _, d := range db.Dbs {
		if d.ID == id {
			rec, found = d, true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		failJSON(w, "数据库不存在", 1)
		return
	}

	// 外部库：只把这条记录忘掉，人家的库一根手指都不碰。
	// 文案必须说透，不然用户会以为面板把云上的库删了，吓得不敢用。
	if rec.External {
		storeMu.Lock()
		idx := -1
		for i := range db.Dbs {
			if db.Dbs[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			storeMu.Unlock()
			failJSON(w, "这个库刚刚已经被删掉了", 1)
			return
		}
		db.Dbs = append(db.Dbs[:idx], db.Dbs[idx+1:]...)
		db.logOp(sessionOf(r).Username, "忘掉外部数据库", rec.Host+"/"+rec.Name)
		db.save()
		storeMu.Unlock()
		okJSON(w, nil, "已经忘掉了。那台机器上的库还在，面板只是不再记着它")
		return
	}

	// 这个库在真实的 MariaDB 上还在不在？客户可能手删过库，也可能刚从别的机器恢复过来。
	// 不在就别卡在"导出失败"上：那样这条记录用户永远删不掉，页面上一直挂着一个不存在的库。
	// 也不做备份——没东西可备，硬备出来是个空包。
	exists := dbExistsOnServerFn(rec.Name)

	// 第一步先导出一份放回收站。导不出来就到此为止——
	// 宁可这次删不掉，也不能删完发现没备份。这一步可能要跑几十秒，
	// 大库慢一点是正常的，前端得给个"正在删"的状态。
	var snap *DbTrashItem
	if exists {
		s, serr := takeDbSnapshot(rec, sessionOf(r).Username)
		if serr != nil {
			failJSON(w, serr.Error(), 1)
			return
		}
		snap = s
	}

	// 第二步才在 MariaDB 里真正删掉。分两段：先删库本身（不可逆的分界），再清账号。
	// 库删失败 → 台账不动，避免"看着没了其实还在"。
	// 库删成了、账号没清干净 → 台账照样摘掉，只说"账号没清干净"：
	// 这时候还报"数据库没删掉"就是假话，页面上会留一条其实不存在的库。
	var accountLeft bool
	if exists {
		if _, code, err := runRootStdinText("mariadb", nil,
			fmt.Sprintf("DROP DATABASE IF EXISTS `%s`;", rec.Name), acmeOtherTimeout); err != nil || code != 0 {
			// 库还在，这份备份就是废的：清掉，别在回收站里留一个"活库的备份"
			if snap != nil {
				_ = os.Remove(snap.File)
			}
			failJSON(w, "数据库没删掉，确认 MariaDB 正常运行", 1)
			return
		}
		if strings.TrimSpace(rec.Account) != "" {
			if _, code, err := runRootStdinText("mariadb", nil,
				fmt.Sprintf("DROP USER IF EXISTS '%s'@'localhost';", rec.Account), acmeOtherTimeout); err != nil || code != 0 {
				accountLeft = true
			}
		}
		if _, code, err := runRootStdinText("mariadb", nil, "FLUSH PRIVILEGES;", acmeOtherTimeout); err != nil || code != 0 {
			accountLeft = true
		}
	}

	// 第三段：写锁里只做内存台账和一次存盘。
	storeMu.Lock()
	idx := -1
	for i := range db.Dbs {
		if db.Dbs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		storeMu.Unlock()
		if snap != nil {
			_ = os.Remove(snap.File) // 库里那份记录已经没了，备份跟着清掉，别留孤儿
		}
		failJSON(w, "这个库刚刚已经被删掉了", 1)
		return
	}
	db.Dbs = append(db.Dbs[:idx], db.Dbs[idx+1:]...)
	if snap != nil {
		db.DbTrash = append(db.DbTrash, *snap)
	}
	user := sessionOf(r).Username
	if snap != nil {
		db.logOp(user, "删除数据库", rec.Name+"（备份已放进「删掉的库」）")
	} else {
		db.logOp(user, "删除数据库记录（库里已经没有这个库）", rec.Name)
	}
	db.save()
	storeMu.Unlock()

	if !exists {
		okJSON(w, nil, "这个库在服务器上已经没有了（可能被人在命令行里删过，或者是从别的机器只搬了台账）。"+
			"面板把这条记录删掉了，没有做备份——也没东西可备")
		return
	}
	msg := "库删了。备份在「删掉的库」里留着，" + itoa(dbTrashKeepDays) + " 天内能捞回来，占 " + humanSize(snap.Size)
	if accountLeft {
		msg += "。不过那个数据库账号（" + rec.Account + "）没清干净，它在系统里还能连——不影响用，介意的话去命令行删一下"
	}
	okJSON(w, map[string]any{"trash_id": snap.ID, "size": snap.Size}, msg)
}

// dbBySiteName 台账里挂在这个站名下的库记录（外键是站名，不是站点 ID）。
func dbBySiteName(name string) *Database {
	if name == "" {
		return nil
	}
	for i := range db.Dbs {
		if db.Dbs[i].SiteName == name {
			cp := db.Dbs[i]
			return &cp
		}
	}
	return nil
}

// dbOrphanNote 删站后还有库留在台账里时说一句。库里的数据是网站的内容，
// 跟着站一起删等于替用户做主删数据，所以只点出来、不替他删。
func dbOrphanNote(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "。这个站的数据库 " + strings.Join(names, "、") + " 还留着（里头是网站数据）。要删去「数据库」页；要留，下次建同名站装 WordPress 会接着用它"
}
