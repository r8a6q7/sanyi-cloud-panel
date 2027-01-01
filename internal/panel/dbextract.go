package panel

// 手动导出数据库：挑库、挑表、挑存到哪儿。
//
// 跟「数据库 → 自动备份」不是一回事：那个是定时、整库、只留几份、还得自己配；
// 这个是现在就要一份 SQL，可能只要两张表（拿去给开发看结构），
// 也可能要直接落到自己指定的目录（比如挂载的 NAS）。
//
// 落到面板自己的备份目录时顺手登记进备份列表——这样用户在备份页能看见它、
// 能下载、能勾选打包导出，也能被「马上送过去」送到异地。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// sqlIdent 把库名/表名包成反引号标识符，里面的反引号翻倍转义。
// 参数是分开传给 mariadb-dump 的，本来不会被当命令拆开；
// 这里再加一层，是防名字里带反引号把 SQL 拆坏。
func sqlIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// dbTablesQuerySQL 拼「这个库有哪些表」的 SQL。
// 这里必须走 sqlIdent（反引号包裹）：另一个同名意思的 dbIdent 是给站点名洗库名用的，
// 它会把下划线整片删掉——sanyi_export_probe 会变成 sanyiexportprobe，
// 于是查表清单永远报「Unknown database」。这一处 2026-12-21 在测试机上真踩过。
func dbTablesQuerySQL(name string) string {
	return "SHOW FULL TABLES FROM " + sqlIdent(name) + ";"
}

// dbBaseTables 列出这个库里真正的表（视图不算：单表导出视图没意义，
// 而且 mysqldump 导视图还得配 --no-data，容易给用户一份空文件）。
func dbBaseTables(name string) ([]string, error) {
	rows, err := dbQueryRows(dbTablesQuerySQL(name), 20*time.Second)
	if err != nil {
		return nil, err
	}
	return baseTablesFromRows(rows), nil
}

// baseTablesFromRows 从 SHOW FULL TABLES 的结果里挑出真正的表。
// 跳过视图：单表导出视图导出的是建视图语句，用户以为拿到了数据，其实是空的。
func baseTablesFromRows(rows [][]string) []string {
	var out []string
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(r[1]), "BASE TABLE") {
			out = append(out, r[0])
		}
	}
	return out
}

// dbExportFileName 定导出文件名：没给就按「库名-手动-时间.sql」，
// 给了也得洗一遍（斜杠、反引号、.. 都不能进文件名）。
func dbExportFileName(dbName, raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		name = dbName + "-手动-" + strings.ReplaceAll(strings.ReplaceAll(now(), ":", ""), " ", "-") + ".sql"
	}
	name = safeFileBase(name)
	if !strings.HasSuffix(strings.ToLower(name), ".sql") {
		name += ".sql"
	}
	return name
}

// dbExportDump 真跑 mariadb-dump 的那个函数。
// 单独留一个变量是为了测试能换掉它：这台机器上没有 MariaDB，
// 想在单测里走通「导出成功→落文件→登记台账」这条主路，只能把跑命令这一步换掉。
var dbExportDump = runRoot

// dbExportTables 取库里的表清单。同样是给测试留的换口：单测里不连真库。
var dbExportTables = dbBaseTables

// dbExportDest 定落点，顺手把能提前拦的都拦了：
//   - 留空 → 面板自己的备份目录，导完登记进备份列表（能下载、能打包、能送异地）
//   - 填了 → 必须是干净的绝对路径（不带空格、引号、冒号、..），目录不存在就建；
//     这个目录不在面板管辖范围内，所以不登记——用户自己去那儿取
//
// 目标文件已经存在就拦住，不覆盖：用户可能正想留着手头那份。
func dbExportDest(dir, fileName string) (dest string, intoBackups bool, why string) {
	if dir == "" {
		d := backupsDir()
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", true, "备份目录建不出来：" + err.Error()
		}
		return filepath.Join(d, fileName), true, ""
	}
	if !cleanAbsDir(dir) {
		return "", false, "这个目录填得不对：要完整的绝对路径，不能带空格和引号这类字符"
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", false, "目录建不出来：" + err.Error()
	}
	dest = filepath.Join(dir, fileName)
	if _, err := os.Stat(dest); err == nil {
		return "", false, "那儿已经有一个叫「" + fileName + "」的文件了，换个名字"
	} else if !os.IsNotExist(err) {
		return "", false, "那个位置看不了（可能没权限）：" + err.Error()
	}
	return dest, false, ""
}

func apiDBTables(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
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
		failJSON(w, "没有这个数据库，刷新一下页面", 1)
		return
	}
	if rec.External {
		failJSON(w, "外部库在本机上没有文件，导不了；要导请去那台机器上导", 1)
		return
	}
	tables, err := dbExportTables(rec.Name)
	if err != nil {
		failJSON(w, "读不出这个库有哪些表："+err.Error(), 1)
		return
	}
	okJSON(w, map[string]any{"db": rec.Name, "tables": tables}, "")
}

func apiDBExport(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	wantTables := strList(m, "tables")
	dir := strings.TrimSpace(strVal(m, "dir"))
	fileName := strings.TrimSpace(strVal(m, "name"))

	storeMu.RLock()
	var rec Database
	found := false
	for _, d := range db.Dbs {
		if d.ID == id {
			rec, found = d, true
			break
		}
	}
	user := ""
	if s := sessionOf(r); s != nil {
		user = s.Username
	}
	storeMu.RUnlock()
	if !found {
		failJSON(w, "没有这个数据库，刷新一下页面", 1)
		return
	}
	if rec.External {
		failJSON(w, "外部库在本机上没有文件，导不了；要导请去那台机器上导", 1)
		return
	}

	// 表名只认这个库真实存在的表：既挡住了乱填，也顺带把"表被删了"当场说清楚
	real, err := dbExportTables(rec.Name)
	if err != nil {
		failJSON(w, "读不出这个库有哪些表："+err.Error(), 1)
		return
	}
	realSet := map[string]bool{}
	for _, t := range real {
		realSet[t] = true
	}
	var tables []string
	for _, t := range wantTables {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if !realSet[t] {
			failJSON(w, "这个库里没有表「"+t+"」，可能刚被删了，刷新一下", 1)
			return
		}
		tables = append(tables, t)
	}

	fileName = dbExportFileName(rec.Name, fileName)

	dest, intoBackups, why := dbExportDest(dir, fileName)
	if why != "" {
		failJSON(w, why, 1)
		return
	}

	// -- 之后一律当位置参数，免得将来有人建出名字像选项的表
	args := []string{"--single-transaction", "--default-character-set=utf8mb4", "--result-file=" + dest}
	args = append(args, "--", rec.Name)
	args = append(args, tables...)
	if _, code, err := dbExportDump("mariadb-dump", args, 15*time.Minute); err != nil || code != 0 {
		_ = os.Remove(dest) // 别留半截 SQL 在盘上，用户以为导成功了
		if err != nil {
			failJSON(w, "导出失败："+err.Error(), 1)
			return
		}
		failJSON(w, fmt.Sprintf("导出失败：mariadb-dump 退出码 %d（看面板日志里的数据库部分）", code), 1)
		return
	}

	st, statErr := os.Stat(dest)
	if statErr != nil {
		failJSON(w, "导出命令跑完了，但文件没落下来："+statErr.Error(), 1)
		return
	}
	size := st.Size()
	// 导出来不等于导对了：磁盘满、进程被杀，mariadb-dump 都可能留下
	// "有内容但没写完"的文件——source 进去会导到一半报错、留下半个库。
	// 刚导的这份出这种问题，直接删掉，别留在盘上让人以为手里有备份。
	if vs, vmsg := verifySQLDump(dest); vs != backupVerifyOK {
		_ = os.Remove(dest)
		failJSON(w, "导出的 SQL 验不过："+vmsg+"。这份已经删掉，别拿它去恢复", 1)
		return
	}
	what := "整库"
	if len(tables) > 0 {
		what = fmt.Sprintf("%d 张表", len(tables))
	}

	itemID := 0
	if intoBackups {
		storeMu.Lock()
		item := BackupItem{
			Kind:      "dbexport",
			Filename:  fileName,
			Scope:     "手动导出（库 " + rec.Name + "）",
			Note:      rec.Name + "：" + what,
			Size:      size,
			CreatedAt: now(),
		}
		item.ID = db.next("backups")
		db.Backups = append(db.Backups, item)
		db.logOp(user, "导出数据库", rec.Name+"："+what+" → "+dest)
		db.save()
		itemID = item.ID
		storeMu.Unlock()
	} else {
		storeMu.Lock()
		db.logOp(user, "导出数据库", rec.Name+"："+what+" → "+dest)
		db.save()
		storeMu.Unlock()
	}

	out := map[string]any{
		"file":     fileName,
		"path":     dest,
		"size":     size,
		"size_str": humanSize(size),
		"what":     what,
	}
	if intoBackups {
		out["id"] = itemID
		out["download"] = "/api/backups/download/" + itoa(itemID)
	}
	okJSON(w, out, "导好了："+dest)
}
