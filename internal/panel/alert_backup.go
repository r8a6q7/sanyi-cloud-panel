package panel

import (
	"os"
	"sort"
	"strings"
)

// 备份盘上有打不开的包，首页必须报出来。
//
// 为什么不报就等于没有这道保险：备份坏了不会让网站立刻挂，页面一切正常，
// 用户不会去看备份列表。等真出事那天点恢复，才发现唯一一份解不开——那时已经没得选。
// 所以只要盘上躺着一份"做完就验过、结论是打不开"的包，就在这里说清楚：
// 是哪几份、打不开的原因、现在该干什么。文件名不往标题里塞，标题只给结论。
func alertBackupUnreadable() []Alert {
	storeMu.RLock()
	newestID := 0
	for _, b := range db.Backups {
		if b.ID > newestID {
			newestID = b.ID
		}
	}
	var bad []BackupItem
	for _, b := range db.Backups {
		if b.VerifyState != backupVerifyBad {
			continue
		}
		// 文件本身已经不在的，备份列表里已经是"文件已不在"，
		// 那是另一件事（记录要清），这里不重复报。
		p, okName := backupArchivePath(b.Filename)
		if !okName {
			continue
		}
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		bad = append(bad, b)
	}
	storeMu.RUnlock()
	if len(bad) == 0 {
		return nil
	}
	// 新的排前面：出问题时人先关心"最近这份还能不能靠"
	sort.SliceStable(bad, func(i, j int) bool { return bad[i].ID > bad[j].ID })

	newestBad := bad[0].ID == newestID
	names := make([]string, 0, len(bad))
	for _, b := range bad {
		names = append(names, b.Filename)
	}
	shown := names
	if len(shown) > 3 {
		shown = append(shown[:3], "…等 "+itoa(len(names))+" 份")
	}

	var title, detail string
	lvl := stWarn
	if newestBad {
		// 最新那份就是废的：等于现在没有任何一份"最近写下的、确定能用"的备份垫底
		lvl = stError
		title = "最新做的那份备份打不开，现在手里没有能用的新备份"
		detail = "做完备份时面板顺着读了一遍，" + shown[0] + " 解不开。"
	} else {
		title = "有 " + itoa(len(bad)) + " 份备份打不开，别指望它们"
		detail = "这几份做完时就没解开：" + strings.Join(shown, "、") + "。"
	}
	if msg := strings.TrimSpace(bad[0].VerifyMsg); msg != "" {
		detail += "原因：" + strings.TrimSuffix(msg, "。") + "。"
	}
	detail += " 现在就去做一份新的备份，做完确认它显示「已验能解开」。打不开的这些可以删掉，留着只会在恢复时误导人。"

	return []Alert{{
		Key:    "backup:unreadable",
		Level:  lvl,
		Kind:   "备份",
		Title:  title,
		Detail: detail,
		Action: "去做一份新备份",
		Page:   "/backup",
	}}
}
