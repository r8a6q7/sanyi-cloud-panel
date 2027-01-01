package panel

// 应用托管里"台账没有、机器上还有"的服务。
//
// 这不是洁癖：单元是 enable 过的，留着就每次开机都被 systemd 拉起来，端口一直被它占着，
// 用户再建同名应用就绑不上端口，报错只有"端口被占"，查不出谁占的。所以三件事要钉住：
//  1. 只认 Run=service 的才算"该有单元"；改成自己跑的、台账没了的，都要列出来
//  2. 清的时候要真清（停、取消自启、删单元、删账号），文件不动
//  3. 停不掉必须报错，不能回一句"清掉了"让人以为完事

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withTempUnitDir 把单元目录指到临时目录，别真往 /etc/systemd/system 写。
func withTempUnitDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := appSvcUnitPathFn
	appSvcUnitPathFn = func(name string) string { return filepath.Join(dir, appSvcUnitName(name)) }
	t.Cleanup(func() { appSvcUnitPathFn = old })
	return dir
}

// withFakeSvc 把 systemd 与命令执行都换成假的，返回记录下来的命令。
func withFakeSvc(t *testing.T, ready bool, sysctl, run func(args ...string) (string, int, error)) *[]string {
	t.Helper()
	var calls []string
	oldPath, oldSysctl, oldRun, oldReady := appSvcUnitPathFn, appSvcSystemctl, appSvcRun, appSvcSystemdReady
	appSvcSystemdReady = func() bool { return ready }
	appSvcSystemctl = func(args ...string) (string, int, error) {
		calls = append(calls, "systemctl "+strings.Join(args, " "))
		if sysctl != nil {
			return sysctl(args...)
		}
		return "", 0, nil
	}
	appSvcRun = func(bin string, args ...string) (string, int, error) {
		calls = append(calls, bin+" "+strings.Join(args, " "))
		if run != nil {
			return run(args...)
		}
		return "", 0, nil
	}
	t.Cleanup(func() {
		appSvcUnitPathFn, appSvcSystemctl, appSvcRun, appSvcSystemdReady = oldPath, oldSysctl, oldRun, oldReady
	})
	return &calls
}

func writeUnit(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, appSvcUnitName(name)), []byte("[Service]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFindOrphanAppSvcs(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	withFakeSvc(t, false, nil, func(args ...string) (string, int, error) { return "", 1, nil })
	for _, n := range []string{"gone", "keep", "manual"} {
		writeUnit(t, dir, n)
	}
	// 不是面板的东西：别的服务、面板自己——一个都不许扫进来
	for _, n := range []string{"nginx.service", "sanyi-panel-test.service"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("[Service]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	db.Apps = []App{
		{ID: 1, Name: "keep", Run: appSvcRunService},
		{ID: 2, Name: "manual", Run: appSvcRunManual},
	}

	items := findOrphanAppSvcs(orphanAppScope())
	if len(items) != 2 {
		t.Fatalf("该只列出 gone 和 manual 两条，实际 %d 条：%+v", len(items), items)
	}
	byName := map[string]orphanAppSvc{}
	for _, it := range items {
		byName[it.Name] = it
	}
	if it, ok := byName["gone"]; !ok || it.InLedger {
		t.Fatalf("gone 该列出来、并标成台账里已经没有：%+v", byName)
	}
	if it, ok := byName["manual"]; !ok || !it.InLedger {
		t.Fatalf("manual 该列出来、并标成台账里还有（只是改成自己跑了）：%+v", byName)
	}
	if _, ok := byName["keep"]; ok {
		t.Fatalf("keep 是「让面板管着」的应用，有单元是应该的，不该列出来")
	}
	for _, it := range items {
		if it.Active != "unknown" {
			t.Fatalf("这台机器没跑 systemd，状态问不到就该写 unknown，不能编：%+v", it)
		}
		if it.User != "sanyi-app-"+it.Name {
			t.Fatalf("专用账号名拼错了：%+v", it)
		}
	}
}

// 有 systemd 时：先停、再取消自启、删单元、reload、删账号，一步不能少，顺序也不能反。
func TestPurgeOrphanServiceOrder(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	calls := withFakeSvc(t, true, nil, nil)
	writeUnit(t, dir, "gone")

	if err := appSvcPurgeOrphan("gone"); err != nil {
		t.Fatalf("该清干净，实际报错：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, appSvcUnitName("gone"))); !os.IsNotExist(err) {
		t.Fatalf("单元文件没删掉")
	}
	joined := strings.Join(*calls, "\n")
	for _, want := range []string{
		"systemctl stop sanyi-app-gone.service",
		"systemctl disable sanyi-app-gone.service",
		"systemctl daemon-reload",
		"systemctl reset-failed sanyi-app-gone.service",
		"userdel sanyi-app-gone",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("少了这一步 %q，实际：\n%s", want, joined)
		}
	}
	if strings.Index(joined, "stop") > strings.Index(joined, "disable") {
		t.Fatalf("该先停再取消自启：\n%s", joined)
	}
}

// 停不掉必须说出来。进程还在跑、端口还占着，回一句"清掉了"是骗人。
func TestPurgeOrphanReportsStopFailure(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	withFakeSvc(t, true, func(args ...string) (string, int, error) {
		if len(args) > 0 && args[0] == "stop" {
			return "Job for x failed", 1, errors.New("exit 1")
		}
		return "", 0, nil
	}, nil)
	writeUnit(t, dir, "gone")

	err := appSvcPurgeOrphan("gone")
	if err == nil || !strings.Contains(err.Error(), "进程没停掉") {
		t.Fatalf("停不掉要报错并说清原因，实际：%v", err)
	}
}

// 没有 systemd 的机器（容器里）：uninstall 会直接返回成功、单元文件留在盘上。
// 这条路必须仍然把文件删掉，否则页面回"清掉了"就是假话。
func TestPurgeOrphanWithoutSystemdStillRemovesFile(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	calls := withFakeSvc(t, false, nil, nil)
	writeUnit(t, dir, "gone")

	if err := appSvcPurgeOrphan("gone"); err != nil {
		t.Fatalf("该清干净，实际报错：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, appSvcUnitName("gone"))); !os.IsNotExist(err) {
		t.Fatalf("没有 systemd 时也要把单元文件删掉")
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "userdel sanyi-app-gone") {
		t.Fatalf("专用账号也要收走，实际调了：%v", *calls)
	}
}

// 单元文件被手工删了、disable 又没跑成：只剩一条开机自启的软链。
// 这种开机时 systemd 按它去加载、找不到文件就报一条失败，页面上从来没处看。
func TestFindOrphanDanglingLink(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	withFakeSvc(t, false, nil, func(args ...string) (string, int, error) { return "", 1, nil })

	wd := filepath.Join(dir, "multi-user.target.wants")
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(wd, appSvcUnitName("ghost"))
	if err := os.Symlink(filepath.Join(dir, appSvcUnitName("ghost")), link); err != nil {
		t.Fatal(err)
	}
	// 台账里"让面板管着"的应用，它的软链是应该的，不许列
	db.Apps = []App{{ID: 1, Name: "keep", Run: appSvcRunService}}
	if err := os.Symlink(filepath.Join(dir, appSvcUnitName("keep")), filepath.Join(wd, appSvcUnitName("keep"))); err != nil {
		t.Fatal(err)
	}

	items := findOrphanAppSvcs(orphanAppScope())
	if len(items) != 1 {
		t.Fatalf("该只列出 ghost 那一条软链，实际 %d 条：%+v", len(items), items)
	}
	it := items[0]
	if it.Name != "ghost" || !it.Dangling || it.Link != link {
		t.Fatalf("要标成「只剩软链」并给出链接路径：%+v", it)
	}
	if it.Active != "unknown" {
		t.Fatalf("单元文件不在，状态就该写 unknown：%+v", it)
	}
}

// 清这种：删软链、reload、收账号，不该去 stop 一个不存在的单元（disable 也会报单元不存在）。
func TestDropDanglingLink(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	calls := withFakeSvc(t, true, nil, nil)
	wd := filepath.Join(dir, "multi-user.target.wants")
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(wd, appSvcUnitName("ghost"))
	if err := os.Symlink(filepath.Join(dir, appSvcUnitName("ghost")), link); err != nil {
		t.Fatal(err)
	}

	if err := appSvcDropDangling("ghost", link); err != nil {
		t.Fatalf("该清干净，实际报错：%v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("开机自启的软链还在")
	}
	joined := strings.Join(*calls, "\n")
	if strings.Contains(joined, "systemctl stop") || strings.Contains(joined, "systemctl disable") {
		t.Fatalf("单元文件都不在，不该去 stop/disable：\n%s", joined)
	}
	if !strings.Contains(joined, "systemctl daemon-reload") || !strings.Contains(joined, "userdel sanyi-app-ghost") {
		t.Fatalf("该 reload 并收走专用账号：\n%s", joined)
	}
}

// 首页/告警里也要说一声：不打开应用托管页就看不见。只数条数，不去问 systemd。
func TestAlertAppOrphans(t *testing.T) {
	withTestStore(t)
	dir := withTempUnitDir(t)
	withFakeSvc(t, false, nil, func(args ...string) (string, int, error) { return "", 1, nil })

	if got := alertAppOrphans(); len(got) != 0 {
		t.Fatalf("没有孤儿时不该报，实际：%+v", got)
	}
	writeUnit(t, dir, "ghost")
	got := alertAppOrphans()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条：%+v", len(got), got)
	}
	if got[0].Key != "app:orphan" || got[0].Page != "/hosting" {
		t.Fatalf("告警的键和落点不对：%+v", got[0])
	}
	// 台账里「让面板管着」的应用，有单元是应该的，不许报
	db.Apps = []App{{ID: 1, Name: "ghost", Run: appSvcRunService}}
	if got := alertAppOrphans(); len(got) != 0 {
		t.Fatalf("正常应用不该报，实际：%+v", got)
	}
}

// 页面上点「清掉这些」走的就是这个接口：条目都清掉，回话里要说清程序文件没动。
func TestApiAppOrphansPurgeHandler(t *testing.T) {
	withTestStore(t)
	oldDir := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldDir })
	dir := withTempUnitDir(t)
	withFakeSvc(t, false, nil, nil)
	writeUnit(t, dir, "g1")
	writeUnit(t, dir, "g2")
	// 再加一条"只剩软链"的：同一趟清理里两种都要清掉
	wd := filepath.Join(dir, "multi-user.target.wants")
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(wd, appSvcUnitName("g3"))
	if err := os.Symlink(filepath.Join(dir, appSvcUnitName("g3")), link); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/apps/orphans/purge", nil)
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppOrphansPurge(w, r)

	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) {
		t.Fatalf("该成功，实际：%s", body)
	}
	if !strings.Contains(body, "清掉 3 个") {
		t.Fatalf("该说清掉几个，实际：%s", body)
	}
	if !strings.Contains(body, "程序文件没动") {
		t.Fatalf("要说清程序文件没动，实际：%s", body)
	}
	for _, n := range []string{"g1", "g2"} {
		if _, err := os.Stat(filepath.Join(dir, appSvcUnitName(n))); !os.IsNotExist(err) {
			t.Fatalf("%s 的单元文件还在", n)
		}
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("只剩软链的那条没清掉")
	}
}
