// 一键诊断包：把机器情况、自检结果、日志、配置打成一个包，发给懂的人看。
package main

import (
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

func apiDiagnoseCreate(w http.ResponseWriter, r *http.Request) {
	if err := os.MkdirAll(diagnosticDir(), 0o700); err != nil {
		failCode(w, codeInternal, "诊断目录建不起来，看磁盘是不是满了")
		return
	}
	ts := time.Now().Format("20060102-150405")
	work := filepath.Join(diagnosticDir(), "work-"+ts)
	if err := os.MkdirAll(work, 0o700); err != nil {
		failCode(w, codeInternal, "临时目录建不起来")
		return
	}

	// 1. 文字报告
	report := buildReport()
	reportPath := filepath.Join(work, "report.txt")
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		failCode(w, codeInternal, "报告写不进去")
		return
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
	if err := createTarGz(fpath, entries); err != nil {
		_ = os.RemoveAll(work)
		failJSON(w, "诊断包打包失败", 1)
		return
	}
	_ = os.RemoveAll(work)
	info, _ := os.Stat(fpath)
	item := DiagItem{ID: db.next("diagnostic"), Filename: fname,
		Size: info.Size(), CreatedAt: now()}
	db.Diags = append(db.Diags, item)
	db.save()
	db.logOp(sessionOf(r).Username, "生成诊断包", fname)
	okJSON(w, map[string]any{"id": item.ID, "size_str": humanSize(item.Size)},
		"诊断包已生成，下载后发给懂技术的人就能看")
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

	b.WriteString("\n【三项自检】\n")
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
