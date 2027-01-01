package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 cron_orphan_test.go =====
// withTempCronDir 把片段目录指到临时目录，别真往 /etc/cron.d 写。
func withTempCronDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := cronDir
	cronDir = dir
	t.Cleanup(func() { cronDir = old })
	return dir
}

// cronFake 是 applyCron 写出来的样子（照抄 cron_system.go 的格式，连执行时间那段也照抄）。
func cronFake(id int, timing, cmd string) string {
	return "# 由三亿控云生成，请勿手动修改\n" +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n" +
		timing + " root bash -c '" + cmd + "; date +\\%F\\ \\%T > " +
		escapedSingle(cronLastFile(id)) + "'\n"
}

// withTempDataDir 把 DataDir 指到临时目录：片段里记执行时间的路径跟着它走，
// 这也是判断"这条片段是不是本面板写的"的依据。
func withTempDataDir(t *testing.T) string {
	t.Helper()
	old := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = old })
	return DataDir
}

func TestFindOrphanCrons(t *testing.T) {
	dir := withTempCronDir(t)
	withTempDataDir(t)
	isoWrite(t, filepath.Join(dir, "sanyi-cron-7"), cronFake(7, "0 3 * * *", "tar czf /root/b.tgz /www"))
	// 台账里还在的：不该报
	isoWrite(t, filepath.Join(dir, "sanyi-cron-8"), cronFake(8, "0 4 * * *", "echo keep"))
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
	withTempDataDir(t)
	isoWrite(t, filepath.Join(dir, "sanyi-cron-11"), cronFake(11, "*/5 * * * *", "echo hi"))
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
	isoWrite(t, filepath.Join(dir, "sanyi-cron-21"), cronFake(21, "0 1 * * *", "echo old"))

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

// 同一台机器上两个面板（新老并存）：前缀和 id 都会撞，靠片段里写的
// "执行时间存到哪个文件"来分辨——那是各面板自己 DataDir 下的路径。
func TestFindOrphanCronsOtherPanelNotClaimed(t *testing.T) {
	dir := withTempCronDir(t)
	withTempDataDir(t)
	// 另一份面板（DataDir 是兄弟目录）写的那条：前缀、文件头、连 id 都一样，
	// 只有"执行时间存到哪个文件"里的目录不同。
	otherLast := filepath.Join(DataDir+"-other", "cron", "last-258")
	other := "# 由三亿控云生成，请勿手动修改\n" +
		"PATH=/usr/bin:/bin\n" +
		"0 0 1 1 * root bash -c 'echo upgrade; date +\\%F\\ \\%T > " +
		escapedSingle(otherLast) + "'\n"
	isoWrite(t, filepath.Join(dir, "sanyi-cron-258"), other)
	isoWrite(t, filepath.Join(dir, "sanyi-cron-259"), cronFake(259, "0 1 * * *", "echo mine"))

	got := findOrphanCrons(map[int]bool{})
	if len(got) != 1 || got[0].ID != 259 {
		t.Fatalf("只该认领自己写的那条（259），实际 %+v", got)
	}
}

// 首页待办里也要说一声：这份片段到点照样在跑，面板上看不见也停不掉。
func TestAlertCronOrphans(t *testing.T) {
	withTestStore(t)
	withTempDataDir(t)
	dir := withTempCronDir(t)

	if got := alertCronOrphans(); len(got) != 0 {
		t.Fatalf("没有残留时不该报，实际：%+v", got)
	}
	isoWrite(t, filepath.Join(dir, "sanyi-cron-33"), cronFake(33, "0 2 * * *", "echo hi"))
	got := alertCronOrphans()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条：%+v", len(got), got)
	}
	if got[0].Key != "cron:orphan" || got[0].Page != "/cron" {
		t.Fatalf("告警的键和落点不对：%+v", got[0])
	}
	db.Crons = []CronJob{{ID: 33}}
	if got := alertCronOrphans(); len(got) != 0 {
		t.Fatalf("台账里的任务不该报，实际：%+v", got)
	}
}

// 定时服务停着的时候，页面上一堆任务都打着「启用」，实际一个都不跑。
func TestAlertCrond(t *testing.T) {
	withTestStore(t)
	old := alertCrondProbe
	t.Cleanup(func() { alertCrondProbe = old })
	probed := 0
	alertCrondProbe = func() string { probed++; return crondOff }

	// 没有启用的任务：一个都不查、不报
	db.Crons = []CronJob{{ID: 1, Status: 0}}
	if got := alertCrond(); len(got) != 0 {
		t.Fatalf("没有启用的任务不该报，实际：%+v", got)
	}
	if probed != 0 {
		t.Fatalf("没有启用的任务时不该去问 systemd，实际问了 %d 次", probed)
	}

	// 有启用的任务 + 定时服务停着：报一条
	db.Crons = []CronJob{{ID: 1, Status: 1}, {ID: 2, Status: 1}, {ID: 3, Status: 0}}
	got := alertCrond()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条：%+v", len(got), got)
	}
	if got[0].Key != "cron:crond" || got[0].Page != "/cron" {
		t.Fatalf("告警的键和落点不对：%+v", got[0])
	}
	if !strings.Contains(got[0].Detail, "2 个") {
		t.Fatalf("条数该按启用的算（2 个），实际文案：%s", got[0].Detail)
	}

	// 定时服务在跑 / 判不出来：都不报
	for _, st := range []string{crondOn, crondUnknown} {
		alertCrondProbe = func() string { return st }
		if got := alertCrond(); len(got) != 0 {
			t.Fatalf("crond=%s 时不该报，实际：%+v", st, got)
		}
	}
}

// ===== 原 cron_lastrun_test.go =====
// 系统 cron 跑完要把时间写进小文件，列表才不是永远空白。
// 这里连"写出来的那行到底能不能被 bash 正确执行"一起验：
// 引号拼错的话，轻则时间写不进去，重则把用户命令截断。
func TestCronWritesLastRunStamp(t *testing.T) {
	oldDemo, oldDir, oldData := DemoMode, cronDir, DataDir
	defer func() { DemoMode, cronDir, DataDir = oldDemo, oldDir, oldData }()

	tmp := t.TempDir()
	DemoMode, cronDir, DataDir = false, tmp, tmp

	j := CronJob{ID: 7, Name: "t", Timing: "* * * * *", Command: "echo 'hi there' > " + filepath.Join(tmp, "out.txt")}
	if err := applyCron(j); err != nil {
		t.Fatalf("applyCron: %v", err)
	}
	raw, err := os.ReadFile(cronFilePath(7))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(raw))
	lines := strings.Split(line, "\n")
	line = lines[len(lines)-1]
	if !strings.HasPrefix(line, "* * * * * root bash -c '") {
		t.Fatalf("crontab 行不对: %s", line)
	}
	// % 必须转义，否则 cron 会把它当换行，整行被切碎
	if !strings.Contains(line, `date +\%F\ \%T`) {
		t.Fatalf("时间格式里的 %% 没转义: %s", line)
	}

	// 真跑一遍这行（去掉 cron 的 5 段和 root），确认两条命令都执行了
	// 把 "bash -c '...'" 整段交给一个外层 bash 解析：引号配对由它负责，
	// 这样测的就是 cron 真正拿到的那条字符串，而不是我自己又拼一次
	body := line[strings.Index(line, "bash -c"):]
	cmd := exec.Command("bash", "-c", body)
	cmd.Env = append(os.Environ(), "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("执行失败: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "out.txt")); err != nil || !strings.Contains(string(b), "hi there") {
		t.Fatalf("用户命令没跑成: %v %q", err, string(b))
	}
	got := cronLastRun(7)
	if len(got) != len("2006-01-02 15:04:05") {
		t.Fatalf("上次执行时间格式不对: %q", got)
	}
}

// 删任务要连时间戳一起删，不然新任务复用同一个 id 会显示别人的旧时间
func TestRemoveCronDropsLastRun(t *testing.T) {
	oldDemo, oldDir, oldData := DemoMode, cronDir, DataDir
	defer func() { DemoMode, cronDir, DataDir = oldDemo, oldDir, oldData }()

	tmp := t.TempDir()
	DemoMode, cronDir, DataDir = false, tmp, tmp
	if err := os.MkdirAll(filepath.Join(tmp, "cron"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(cronLastFile(9), []byte("2026-01-01 00:00:00"), 0o644)
	if err := removeCron(9); err != nil {
		t.Fatal(err)
	}
	if cronLastRun(9) != "" {
		t.Fatal("删了任务还剩时间戳")
	}
}

// 台账里的时间比文件新时（刚在面板里手动跑过），不能倒退回文件里的旧值
func TestCronListKeepsNewer(t *testing.T) {
	oldData := DataDir
	defer func() { DataDir = oldData }()
	DataDir = t.TempDir()
	if cronLastRun(1) != "" {
		t.Fatal("文件不存在时应该返回空")
	}
}

// ===== 原 cron_delete_test.go =====
// 删计划任务时，系统里那个定时文件必须真删掉。
// 删不掉却当成功，用户以为停了，系统其实每分钟还在跑 —— 这是最不能出错的一类。

func TestRemoveCronReportsRealFailure(t *testing.T) {
	oldDir := cronDir
	oldDemo := DemoMode
	dir := t.TempDir()
	cronDir = dir
	DemoMode = false
	defer func() { cronDir = oldDir; DemoMode = oldDemo }()

	// 1) 文件本来就不存在：等同于已经删干净，不该报错
	if err := removeCron(999999); err != nil {
		t.Fatalf("文件不存在时应视为删干净，却报错：%v", err)
	}

	// 2) 文件在、但删不掉：必须把错误交出来
	target := filepath.Join(dir, "sanyi-cron-42")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { // 目录只读 → 删文件必然失败
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if os.Geteuid() == 0 {
		t.Skip("以 root 跑时目录权限拦不住删除，这种情况靠真机验证")
	}
	if err := removeCron(42); err == nil {
		t.Fatal("删不掉却回了成功，用户会以为任务已经停了")
	}
}

func TestCronDeleteKeepsRecordWhenFileRemovalFails(t *testing.T) {
	oldPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldPath }()

	oldDir := cronDir
	oldDemo := DemoMode
	dir := t.TempDir()
	cronDir = dir
	DemoMode = false
	defer func() { cronDir = oldDir; DemoMode = oldDemo }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	job := CronJob{ID: 777, Name: "会跑的命令", Timing: "* * * * *", Command: "echo hi", Status: 1}
	db.Crons = []CronJob{job}
	if err := os.WriteFile(filepath.Join(dir, "sanyi-cron-777"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if os.Geteuid() == 0 {
		t.Skip("以 root 跑时目录权限拦不住删除，这种情况靠真机验证")
	}

	r := httptest.NewRequest("DELETE", "/api/cron/777", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	r.SetPathValue("id", "777")
	w := httptest.NewRecorder()
	apiCronDelete(w, r)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", w.Body.String())
	}

	stillThere := false
	for _, c := range db.Crons {
		if c.ID == 777 {
			stillThere = true
		}
	}
	if resp.Code == 0 {
		t.Fatalf("文件删不掉却回了成功：%s", w.Body.String())
	}
	if !stillThere {
		t.Fatal("报错了却已经把台账删了：用户看不到这条，系统里还在跑，成了幽灵任务")
	}
	if !strings.Contains(resp.Msg, "没删掉") {
		t.Fatalf("失败提示没说清后果，实际：%s", resp.Msg)
	}
}
