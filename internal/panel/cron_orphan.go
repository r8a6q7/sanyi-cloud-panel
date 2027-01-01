package panel

// 定时任务在系统里落地成一个片段文件：`/etc/cron.d/sanyi-cron-<id>`。
//
// "台账有、文件没有"这半边启动时会自愈（`resyncCronFiles` 把每条任务重写一遍），
// 但反过来这半边没人管：**文件在、台账里已经没有这条任务了**。
//
// 这不是占地方的问题。那份片段是 cron 真在读的——它到点会照原命令跑，
// 可能是备份、可能是删文件、可能是重启服务，而面板上一条都看不见、也没法停。
// 来源：删任务时 `removeCron` 失败被忽略、删到一半进程挂了、从旧机器整目录搬过来、
// 手工改过 store.json。
//
// 只认面板自己的命名前缀，且文件头必须还是面板写的那句"由三亿控云生成"——
// 万一有人自己在这个前缀下放了别的文件，不碰。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// cronOrphanHeader 面板写的片段第一行。对不上的不认（防误删别人放的文件）。
const cronOrphanHeader = "由三亿控云生成"

// cronFileIDRe 从文件名取回任务 id。
var cronFileIDRe = regexp.MustCompile(`^sanyi-cron-(\d+)$`)

type cronOrphan struct {
	ID      int    `json:"id"`
	Path    string `json:"path"`
	Timing  string `json:"timing"`
	Command string `json:"command"`
}

// cronParseFragment 从片段内容里挑出"什么时候跑"和"让它干啥"，给用户看一眼。
// 认不出就留空，列表照样列出来——它是不是跑得起来，比它写的啥更要紧。
func cronParseFragment(raw string) (timing, command string) {
	lines := strings.Split(raw, "\n")
	hasHeader := false
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(t, "#") && strings.Contains(t, cronOrphanHeader):
			hasHeader = true
		case t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "PATH=") || strings.HasPrefix(t, "SHELL="):
			continue
		case timing == "":
			f := strings.Fields(t)
			if len(f) >= 6 {
				timing = strings.Join(f[:5], " ")
			}
		}
	}
	if !hasHeader {
		return "", "" // 不是面板写的，整条都不认
	}
	// 命令在 bash -c '...' 里，末尾还挂着一段记执行时间的 date
	if i := strings.Index(raw, "bash -c '"); i >= 0 {
		body := raw[i+len("bash -c '"):]
		// 面板在命令末尾挂了一段记执行时间的 `; date +\%F\ \%T > 文件`，
		// 那不是用户写的命令，摆出来只会让人看不懂，截掉。
		if j := strings.Index(body, "; date +"); j >= 0 {
			body = body[:j]
		}
		body = strings.TrimRight(strings.TrimSpace(body), "'")
		body = strings.ReplaceAll(body, `'\''`, "'")
		if len(body) > 120 {
			body = body[:120] + "…"
		}
		command = body
	}
	return timing, command
}

// findOrphanCrons 扫 /etc/cron.d，挑出面板写的、台账里没有的那些。
func findOrphanCrons(known map[int]bool) []cronOrphan {
	ents, err := os.ReadDir(cronDir)
	if err != nil {
		return nil
	}
	var out []cronOrphan
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		m := cronFileIDRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		id, _ := strconv.Atoi(m[1])
		if id <= 0 || known[id] {
			continue
		}
		p := filepath.Join(cronDir, e.Name())
		b, err := os.ReadFile(p) // #nosec G304 -- 文件名取自 os.ReadDir 的真实目录项，不是外面传进来的
		if err != nil {
			continue
		}
		timing, cmd := cronParseFragment(string(b))
		if timing == "" {
			continue // 不是面板生成的，不认领
		}
		// 同一台机器上可能装着两个面板（新老并存、或一份测试一份正式），
		// 它们的片段前缀和 id 都会撞。判据是片段里那句"把执行时间写进哪个文件"——
		// 那是各面板自己的 DataDir 下的路径，一模一样才算自己写的。
		// 真机上就这么撞过一次：老面板一年一跑的那条升级任务，被这边当成了孤儿。
		// 按 applyCron 拼出来的确切样子比，不做宽松的子串包含：
		// 万一将来格式变了，结果是"看不见"（安全），而不是"认领错、删掉别人的"（危险）。
		if !strings.Contains(string(b), "> "+escapedSingle(cronLastFile(id))) {
			continue
		}
		out = append(out, cronOrphan{ID: id, Path: p, Timing: timing, Command: cmd})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// purgeOrphanCrons 删掉文件本身和它的"上次执行时间"记录。
// 删不掉就如实点名：cron 每分钟还在照它跑，这一句必须让人看见。
func purgeOrphanCrons(items []cronOrphan) (removed int, kept []string) {
	for _, it := range items {
		if err := os.Remove(it.Path); err != nil && !os.IsNotExist(err) {
			kept = append(kept, filepath.Base(it.Path)+"（"+err.Error()+"）")
			continue
		}
		_ = os.Remove(cronLastFile(it.ID))
		removed++
	}
	return removed, kept
}

// apiCronOrphans 列出系统里还在、台账已经没有的定时片段。
func apiCronOrphans(w http.ResponseWriter, r *http.Request) {
	storeMu.RLock()
	known := map[int]bool{}
	for _, j := range db.Crons {
		known[j.ID] = true
	}
	storeMu.RUnlock()
	items := findOrphanCrons(known)
	okJSON(w, map[string]any{"items": items, "dir": cronDir}, "")
}

// apiCronOrphansPurge 清掉它们。
func apiCronOrphansPurge(w http.ResponseWriter, r *http.Request) {
	storeMu.RLock()
	known := map[int]bool{}
	for _, j := range db.Crons {
		known[j.ID] = true
	}
	storeMu.RUnlock()
	items := findOrphanCrons(known)
	if len(items) == 0 {
		noCronOrphans(w)
	}
	// 再确认一次台账：扫盘这一下里可能刚好有人建了同 id 的任务
	storeMu.RLock()
	nowKnown := map[int]bool{}
	for _, j := range db.Crons {
		nowKnown[j.ID] = true
	}
	storeMu.RUnlock()
	var fresh []cronOrphan
	for _, it := range items {
		if nowKnown[it.ID] {
			continue
		}
		fresh = append(fresh, it)
	}
	if len(fresh) == 0 {
		noCronOrphans(w)
	}
	removed, kept := purgeOrphanCrons(fresh)
	if removed > 0 {
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "清理台账里没有的定时片段", itoa(removed)+" 个")
		db.save()
		storeMu.Unlock()
	}
	if len(kept) > 0 {
		failJSON(w, fmt.Sprintf("清掉了 %d 个，还有 %d 个没删掉（%s）；cron 还在照它们跑，过一会儿再点一次",
			removed, len(kept), strings.Join(kept, "、")), 1)
		return
	}
	okJSON(w, map[string]any{"removed": removed},
		"清掉 "+itoa(removed)+" 个。这些本来就不在任何任务里，清了不影响其他任务")
}

// noCronOrphans 没东西可清时的回话（两个入口共用）。
func noCronOrphans(w http.ResponseWriter) {
	okJSON(w, nil, "没有要清的，系统里每个定时片段台账都认")
}
