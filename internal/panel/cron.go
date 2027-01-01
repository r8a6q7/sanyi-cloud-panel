package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ===== 原 cron_orphan.go =====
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

// ===== 原 cron_api.go =====
// ---------- 计划任务 ----------
func apiCronList(w http.ResponseWriter, r *http.Request) {
	// 复制一份再回填：系统 cron 真跑完写的那个时间戳比台账里的更可信，
	// 台账只在手动「立即执行」时才更新。
	list := make([]CronJob, len(db.Crons))
	copy(list, db.Crons)
	for i := range list {
		if t := cronLastRun(list[i].ID); t != "" && t > list[i].LastRun {
			list[i].LastRun = t
		}
	}
	okJSON(w, paginate(r, list), "ok")
}

func apiCronAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strVal(m, "name")
	timing := strVal(m, "timing")
	command := strVal(m, "command")
	if name == "" || timing == "" || command == "" {
		failJSON(w, "任务名称、时间、命令均为必填", 1)
		return
	}
	if !cronTimingValid(timing) {
		failJSON(w, "时间格式不对：请填 5 段 cron 表达式，如 0 3 * * *（每天 3 点）", 1)
		return
	}
	if !cronCommandValid(command) {
		failJSON(w, "命令不合法：不能包含换行，长度不超过 1000", 1)
		return
	}
	typ := strVal(m, "type")
	if typ == "" {
		typ = "shell"
	}
	id := db.next("cron_jobs")
	job := CronJob{
		ID: id, Name: name, Type: typ, Timing: timing,
		Command: command, Status: 1, Remark: strVal(m, "remark"), CreatedAt: now(),
	}
	// 真实写入系统 crontab：写不进去就不落记录，避免“看着有任务、其实不会跑”
	if err := applyCron(job); err != nil {
		failJSON(w, "任务已保存失败：无法写入系统 crontab（请确认以 root 运行）", 1)
		return
	}
	db.Crons = append(db.Crons, job)
	db.save()
	db.logOp(sessionOf(r).Username, "新增计划任务", name)
	okJSON(w, map[string]any{"id": id}, "任务创建成功")
}

func apiCronDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Crons {
		if db.Crons[i].ID == id {
			// 先真把系统里的定时文件删掉，删成功才从台账里去掉。
			// 反过来做的话，文件删失败就成了幽灵任务：列表里看不见，系统里照样每分钟跑。
			if err := removeCron(id); err != nil {
				failJSON(w, "系统里的定时文件没删掉（"+err.Error()+"），任务可能还在跑。"+
					"多半个权限或磁盘问题，先别关页面，再点一次删除；还不行就去 /etc/cron.d 里手动删掉 "+cronFilePath(id), 1)
				return
			}
			db.Crons = append(db.Crons[:i], db.Crons[i+1:]...)
			db.save()
			okJSON(w, nil, "任务已删除")
			return
		}
	}
	failJSON(w, "任务不存在", 1)
}

func apiCronToggle(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Crons {
		if db.Crons[i].ID == id {
			c := &db.Crons[i]
			if c.Status == 0 {
				// 重新启用：先写回系统 crontab，成功再改状态
				if err := applyCron(*c); err != nil {
					failJSON(w, "启用失败：无法写入系统 crontab", 1)
					return
				}
				c.Status = 1
			} else {
				// 停用同理：文件没删掉就等于没停，得让用户知道。
				if err := removeCron(c.ID); err != nil {
					failJSON(w, "系统里的定时文件没删掉（"+err.Error()+"），任务其实还在跑。"+
						"先别关页面，再点一次；还不行就去 /etc/cron.d 里手动删掉 "+cronFilePath(c.ID), 1)
					return
				}
				c.Status = 0
			}
			db.save()
			okJSON(w, map[string]any{"status": c.Status}, "ok")
			return
		}
	}
	failJSON(w, "任务不存在", 1)
}

func apiCronRun(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	cmd := ""
	storeMu.RLock()
	for i := range db.Crons {
		if db.Crons[i].ID == id {
			cmd = db.Crons[i].Command
			break
		}
	}
	storeMu.RUnlock()
	if cmd == "" {
		failJSON(w, "任务不存在", 1)
		return
	}
	// 命令可能跑很久（备份、打包）。先放锁再执行，避免整个面板被一条命令卡死；
	// 执行完只锁一瞬间回写「上次执行时间」。
	out := runCmdTimeout(cmd, 90*time.Second)
	storeMu.Lock()
	for i := range db.Crons {
		if db.Crons[i].ID == id && db.Crons[i].Command == cmd {
			db.Crons[i].LastRun = now()
			break
		}
	}
	db.save()
	storeMu.Unlock()
	okJSON(w, map[string]any{"ok": true, "output": out}, "执行完成")
}

// ===== 原 cron_system.go 的文件头注释 =====
// 计划任务的真实落地：把任务写入 /etc/cron.d/sanyi-cron-<id>，由系统 cron 定时执行。
// 演示模式（非 root / 无法写站点根目录）下只记录，不写系统 crontab。

// ===== 原 cron_system.go =====
// cronTimingValid 校验 5 段 cron 表达式（分 时 日 月 周），只放行常见安全字符，
// 防止用空格/换行拼出额外的 crontab 行。
func cronTimingValid(t string) bool {
	fields := strings.Fields(t)
	if len(fields) != 5 {
		return false
	}
	for _, f := range fields {
		if f == "" || len(f) > 40 {
			return false
		}
		for _, c := range f {
			if (c >= '0' && c <= '9') || c == '*' || c == '/' || c == ',' || c == '-' || c == '?' {
				continue
			}
			// 允许英文缩写（如 mon、jan）
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				continue
			}
			return false
		}
	}
	return true
}

// cronCommandValid 拒绝换行：命令里出现换行就能往 crontab 里注入任意行（含 root 任务）。
func cronCommandValid(cmd string) bool {
	if strings.TrimSpace(cmd) == "" || len(cmd) > 1000 {
		return false
	}
	return !strings.ContainsAny(cmd, "\r\n")
}

// cronDir 抽成变量：测试要能在临时目录里造"删不掉"的情况。
// 生产上就是系统那个 /etc/cron.d。
var cronDir = "/etc/cron.d"

func cronFilePath(id int) string {
	return filepath.Join(cronDir, "sanyi-cron-"+itoa(id))
}

// applyCron 写入系统 crontab 片段。命令用单引号包裹并转义，避免 shell 解析歧义。
// escapedSingle 把一个字符串包成 bash 里安全的单引号字面量。
// 返回的片段本身就是「引号+内容+引号」，可以直接拼进 bash -c '...' 的外层单引号里：
// 内部的单引号会写成 '\”，不会提前把外层引号闭合。
func escapedSingle(s string) string {
	return `'\''` + strings.ReplaceAll(s, "'", `'\''`) + `'\''`
}

// cronLastFile / cronLastRun：系统 cron 在面板进程外面跑，跑完没法回写台账。
// 于是每条任务的命令行末尾顺手把时间写进一个小文件，列表接口再读回来。
// 不这么做的话，页面上的「上次执行」只有手动点过才有，正经到点跑的那些永远空白，
// 用户会以为定时任务根本没跑（其实跑了）。
func cronLastFile(id int) string {
	return filepath.Join(DataDir, "cron", "last-"+itoa(id))
}

func cronLastRun(id int) string {
	b, err := os.ReadFile(cronLastFile(id))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func applyCron(j CronJob) error {
	if DemoMode {
		return nil // 演示模式：仅记录
	}
	escaped := strings.ReplaceAll(j.Command, "'", `'\''`)
	lastFile := cronLastFile(j.ID)
	_ = os.MkdirAll(filepath.Dir(lastFile), 0o755)
	// crontab 里 % 会被当成换行，必须写成 \%，所以这里刻意留反斜杠。
	stamp := `; date +\%F\ \%T > ` + escapedSingle(lastFile)
	content := "# 由三亿控云生成，请勿手动修改\n" +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n" +
		j.Timing + " root bash -c '" + escaped + stamp + "'\n"
	return os.WriteFile(cronFilePath(j.ID), []byte(content), 0o644)
}

// removeCron 把系统里的定时文件删掉。
// 必须把错误交出去：删不掉却当成功，台账里没这条、系统里每分钟还在跑，
// 这就是删不掉的幽灵任务——要是当初写的是删文件、清库，后果很直接。
// resyncCronFiles 启动时把所有任务的 crontab 片段重写一遍。
// 只为给老任务补上"执行时间记录"；文件头已经写明"请勿手动修改"，重写不会吃掉用户的东西。
func resyncCronFiles() int {
	if DemoMode {
		return 0
	}
	storeMu.RLock()
	jobs := make([]CronJob, len(db.Crons))
	copy(jobs, db.Crons)
	storeMu.RUnlock()
	n := 0
	for _, j := range jobs {
		if err := applyCron(j); err == nil {
			n++
		}
	}
	return n
}

func removeCron(id int) error {
	_ = os.Remove(cronLastFile(id))
	if DemoMode {
		return nil
	}
	err := os.Remove(cronFilePath(id))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil // 本来就不存在，等同于已经删干净
}
