package panel

import (
	"net/http"
	"time"
)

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
