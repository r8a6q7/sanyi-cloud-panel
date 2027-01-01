// 一键诊断包：把机器情况、自检结果、日志、配置打成一个包，发给懂的人看。
package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func diagnosticDir() string { return filepath.Join(DataDir, "diagnostic") }

// DiagItem 诊断包台账
type DiagItem struct {
	ID        int    `json:"id"`
	Filename  string `json:"filename"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"created_at"`
}

// diagJob 同一时间只打一个包：两个一起打只是互相抢磁盘。
var diagJob = &bgJobState{}

// apiDiagnoseCreate 打一个诊断包。
//
// 以前这是同步一条龙：跑一堆命令、把日志和 nginx 配置打成 tar.gz，全程还占着全局写锁。
// 站点和日志一多，点一下能让整站等十几秒，关掉页面也不知道打好没有。
// 现在只做"能当场判断的"（目录建不建得起来），打包丢后台，
// 页面轮询 /api/diagnose/job 看进度，打好了直接把 id 和大小带回来。
func apiDiagnoseCreate(w http.ResponseWriter, r *http.Request) {
	if err := os.MkdirAll(diagnosticDir(), 0o700); err != nil {
		failCode(w, codeInternal, "诊断目录建不起来，看磁盘是不是满了")
		return
	}
	if !startBGJob(diagJob, "diagnose", "诊断包", sessionOf(r).Username, "生成诊断包",
		func(stage func(string)) error { return diagBuildRun(stage) }) {
		failJSON(w, "正在打另一个诊断包（"+diagJob.runningKey()+"），等它打完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true},
		"开始打包了，页面会显示进度，打好了自动列出来")
}

// apiDiagnoseJob 前台轮询：诊断包打到哪一步了。
func apiDiagnoseJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, diagJob.snapshot(), "ok")
}

// diagBuildRun 真干活那一段。抽成变量：测试里换成假的，免得真去 tar 一堆日志。
var diagBuildRun = diagnoseBuild

// diagnoseBuild 打包全过程，一个锁都不碰。
// 只有最后把这条记录落进台账时，才拿一下全局写锁——落账是毫秒级的。
func diagnoseBuild(stage func(string)) error {
	if err := os.MkdirAll(diagnosticDir(), 0o700); err != nil {
		return fmt.Errorf("诊断目录建不起来，看磁盘是不是满了")
	}
	ts := time.Now().Format("20060102-150405")
	work := filepath.Join(diagnosticDir(), "work-"+ts)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return fmt.Errorf("临时目录建不起来")
	}

	// 1. 文字报告（要跑一堆命令读系统情况，几秒起步）
	say(stage, "正在收集系统情况和自检结论")
	report := buildReport()
	reportPath := filepath.Join(work, "report.txt")
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		_ = os.RemoveAll(work)
		return fmt.Errorf("报告写不进去")
	}

	// 2. 打包条目：报告 + 面板日志 + nginx 配置
	entries := []archiveEntry{{reportPath, "report.txt"}}
	if logs, err := os.ReadDir(LogDir); err == nil {
		for _, l := range logs {
			if !l.IsDir() {
				entries = append(entries, archiveEntry{
					filepath.Join(LogDir, l.Name()),
					"logs/" + l.Name(),
				})
			}
		}
	}
	confDir := nginxConfDir()
	if confs, err := os.ReadDir(confDir); err == nil {
		for _, c := range confs {
			if !c.IsDir() {
				entries = append(entries, archiveEntry{
					filepath.Join(confDir, c.Name()),
					"nginx/" + c.Name(),
				})
			}
		}
	}

	fname := "diag-" + ts + ".tar.gz"
	fpath := filepath.Join(diagnosticDir(), fname)
	say(stage, "正在打包日志和配置")
	if err := createTarGz(fpath, entries); err != nil {
		_ = os.RemoveAll(work)
		// 原因要带出来：打包失败多半是某个文件读不了，丢成一句"失败"就没人能查。
		return fmt.Errorf("诊断包打包失败：%v", err)
	}
	_ = os.RemoveAll(work)
	info, err := os.Stat(fpath)
	if err != nil {
		return fmt.Errorf("包打出来了，但读不到它的大小：%v", err)
	}

	// 落账：只有这一段在锁里，而且只是往内存里加一条再存一次。
	storeMu.Lock()
	item := DiagItem{ID: db.next("diagnostic"), Filename: fname,
		Size: info.Size(), CreatedAt: now()}
	db.Diags = append(db.Diags, item)
	db.save()
	storeMu.Unlock()

	diagJob.setResult(map[string]any{"id": item.ID, "size_str": humanSize(item.Size)})
	diagJob.setFinal("诊断包打好了（" + humanSize(item.Size) + "），下载后发给懂技术的人就能看")
	return nil
}

func buildReport() string {
	m := readOSRelease()
	var b strings.Builder
	b.WriteString(brandName() + " 诊断报告\n")
	b.WriteString("生成时间：" + now() + "\n")
	b.WriteString("\n【系统】\n")
	b.WriteString("系统：" + m["PRETTY_NAME"] + "\n")
	b.WriteString("主机名：" + runCmd("hostname") + "\n")
	b.WriteString("运行时间：" + runCmd("uptime") + "\n")

	b.WriteString("\n【自检结论】\n")
	for _, it := range runSelfCheck() {
		mark := map[string]string{"ok": "正常", "warn": "警告", "error": "异常"}[it.Status]
		b.WriteString("- " + it.Name + "：" + mark + "，" + it.Msg + "\n")
		if it.Action != "" {
			b.WriteString("  处理：" + it.Action + "\n")
		}
	}

	b.WriteString("\n【监听端口】\n")
	b.WriteString(runCmd("ss -tlnp 2>/dev/null || netstat -tlnp 2>/dev/null") + "\n")

	b.WriteString("\n【内存】\n")
	b.WriteString(readProc("/proc/meminfo") + "\n")
	b.WriteString("\n【磁盘】\n")
	b.WriteString(runCmd("df -h") + "\n")

	b.WriteString("\n【站点台账】\n")
	for _, s := range db.Sites {
		b.WriteString("- " + s.Name + " 域名:" + s.Domain +
			" 目录:" + s.RootPath + " 状态:" + itoa(s.Status) + "\n")
	}
	b.WriteString("\n【证书台账】\n")
	for _, c := range db.Certs {
		b.WriteString("- " + c.Domain + " 到期:" + c.ValidTo +
			" 状态:" + c.Status + "\n")
	}
	return b.String()
}

func apiDiagnoseList(w http.ResponseWriter, r *http.Request) {
	items := []map[string]any{}
	for _, d := range db.Diags {
		exists := true
		if _, err := os.Lstat(filepath.Join(diagnosticDir(), d.Filename)); err != nil {
			exists = false
		}
		items = append(items, map[string]any{
			"id": d.ID, "filename": d.Filename, "size_str": humanSize(d.Size),
			"created_at": d.CreatedAt, "exists": exists,
		})
	}
	okJSON(w, map[string]any{"items": items}, "")
}

func apiDiagnoseDownload(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for _, d := range db.Diags {
		if d.ID == id {
			p := filepath.Join(diagnosticDir(), d.Filename)
			if _, err := os.Lstat(p); err != nil {
				failJSON(w, "诊断包已经不在了", 1)
				return
			}
			w.Header().Set("Content-Disposition",
				"attachment; filename=\""+filepath.Base(p)+"\"")
			http.ServeFile(w, r, p)
			return
		}
	}
	failJSON(w, "没有这条诊断包", 1)
}

func apiDiagnoseDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Diags {
		if db.Diags[i].ID == id {
			_ = os.Remove(filepath.Join(diagnosticDir(), db.Diags[i].Filename))
			db.Diags = append(db.Diags[:i], db.Diags[i+1:]...)
			db.save()
			okJSON(w, nil, "诊断包已删")
			return
		}
	}
	failJSON(w, "没有这条诊断包", 1)
}
