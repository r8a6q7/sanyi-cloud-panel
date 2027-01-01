package main

// 定时片段：文件在、台账里已经没有这条任务。
//
// 这份片段是 cron 真在读的，到点照原命令跑——备份、删文件、重启服务都可能，
// 而面板上一条都看不见、也停不掉。所以要钉住：
//  1. 只认面板自己的前缀 + 文件头那句话；别人在这个前缀下放的文件不碰
//  2. 认得出的把"什么时候跑、让它干啥"摆出来，让人知道这是哪条
//  3. 删不掉要如实点名（cron 还在照它跑）

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withTempCronDir 把片段目录指到临时目录，别真往 /etc/cron.d 写。
func withTempCronDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := cronDir
	cronDir = dir
	t.Cleanup(func() { cronDir = old })
	return dir
}

// cronFake 是 applyCron 写出来的样子（照抄 cron_system.go 的格式）。
func cronFake(timing, cmd string) string {
	return "# 由三亿控云生成，请勿手动修改\n" +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n" +
		timing + " root bash -c '" + cmd + "; date +\\%F\\ \\%T > /tmp/last'\n"
}

func TestFindOrphanCrons(t *testing.T) {
	dir := withTempCronDir(t)
	isoWrite(t, filepath.Join(dir, "sanyi-cron-7"), cronFake("0 3 * * *", "tar czf /root/b.tgz /www"))
	// 台账里还在的：不该报
	isoWrite(t, filepath.Join(dir, "sanyi-cron-8"), cronFake("0 4 * * *", "echo keep"))
	// 别人放的同前缀文件：没有面板文件头，不认领
	isoWrite(t, filepath.Join(dir, "sanyi-cron-9"), "0 5 * * * root echo 别人的任务\n")
	// 系统自带的 / 别人的：连前缀都不对
	isoWrite(t, filepath.Join(dir, "anacron"), "0 6 * * * root echo hi\n")

	got := findOrphanCrons(map[int]bool{8: true})
	if len(got) != 1 {
		t.Fatalf("该只报 id=7 一条，实际 %+v", got)
	}
	o := got[0]
	if o.ID != 7 || o.Timing != "0 3 * * *" {
		t.Fatalf("id/时间解析不对：%+v", o)
	}
	if !strings.Contains(o.Command, "tar czf /root/b.tgz") {
		t.Fatalf("命令没解析出来：%q", o.Command)
	}
	if strings.Contains(o.Command, "date +") {
		t.Fatalf("记执行时间那段该截掉：%q", o.Command)
	}
}

func TestPurgeOrphanCrons(t *testing.T) {
	dir := withTempCronDir(t)
	oldData := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldData })
	isoWrite(t, filepath.Join(dir, "sanyi-cron-11"), cronFake("*/5 * * * *", "echo hi"))
	// 它的"上次执行"小文件也一起收
	last := cronLastFile(11)
	if err := os.MkdirAll(filepath.Dir(last), 0o755); err != nil {
		t.Fatal(err)
	}
	isoWrite(t, last, "2027-01-01 03:00:00")

	items := findOrphanCrons(map[int]bool{})
	removed, kept := purgeOrphanCrons(items)
	if removed != 1 || len(kept) != 0 {
		t.Fatalf("该清掉 1 个，实际 removed=%d kept=%v", removed, kept)
	}
	for _, p := range []string{filepath.Join(dir, "sanyi-cron-11"), last} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s 还在", p)
		}
	}
}

func TestApiCronOrphansHandlers(t *testing.T) {
	withTestStore(t)
	oldData := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldData })
	dir := withTempCronDir(t)
	isoWrite(t, filepath.Join(dir, "sanyi-cron-21"), cronFake("0 1 * * *", "echo old"))

	req := httptest.NewRequest(http.MethodGet, "/api/cron/orphans", nil)
	w := httptest.NewRecorder()
	apiCronOrphans(w, withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
	if body := w.Body.String(); !strings.Contains(body, `"code":0`) || !strings.Contains(body, `"id":21`) {
		t.Fatalf("列表该报出 id 21，实际：%s", body)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/cron/orphans/purge", nil)
	w = httptest.NewRecorder()
	apiCronOrphansPurge(w, withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) || !strings.Contains(body, "清掉 1 个") {
		t.Fatalf("该清掉 1 个，实际：%s", body)
	}
	if _, err := os.Stat(filepath.Join(dir, "sanyi-cron-21")); !os.IsNotExist(err) {
		t.Fatalf("片段还在")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/cron/orphans/purge", nil)
	w = httptest.NewRecorder()
	apiCronOrphansPurge(w, withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
	if body := w.Body.String(); !strings.Contains(body, "没有要清的") {
		t.Fatalf("空场景该回人话，实际：%s", body)
	}
}
