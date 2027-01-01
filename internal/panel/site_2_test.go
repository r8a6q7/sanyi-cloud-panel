package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===== 原 site_orphan_isolation_test.go =====
// withTempIsoDirs 把池目录、账号文件、两个私有目录都指到临时目录，别真去动 /etc 和 /var。
func withTempIsoDirs(t *testing.T) (poolBase, tmpRoot, logRoot string) {
	t.Helper()
	root := t.TempDir()
	// 路径里带 php/8.3/fpm，好让 phpVerFromPoolPath 认出 8.3
	poolBase = filepath.Join(root, "php", "8.3", "fpm", "pool.d")
	tmpRoot = filepath.Join(root, "sites-tmp")
	logRoot = filepath.Join(root, "sites-log")
	for _, d := range []string{poolBase, tmpRoot, logRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldBases, oldTmp, oldLog, oldPasswd := sisoPoolBasesFn, sisoTmpRoot, sisoLogRoot, etcPasswdPath
	sisoPoolBasesFn = func() []string { return []string{poolBase} }
	sisoTmpRoot = tmpRoot
	sisoLogRoot = logRoot
	etcPasswdPath = filepath.Join(root, "passwd")
	// 系统 nginx 目录也得换掉：默认值是真机 /etc/nginx/conf.d，别让真机上的配置
	// 影响这里的判断（也免得测试反过来读真机文件）。
	oldPending := sisoPendingPath
	sisoPendingPath = func() string { return filepath.Join(root, "siso-reload-pending") }
	oldSysNginx := systemNginxConfDir
	systemNginxConfDir = filepath.Join(root, "nginx-sys")
	_ = os.MkdirAll(systemNginxConfDir, 0o755)
	t.Cleanup(func() {
		sisoPoolBasesFn, sisoTmpRoot, sisoLogRoot, etcPasswdPath = oldBases, oldTmp, oldLog, oldPasswd
		systemNginxConfDir = oldSysNginx
		sisoPendingPath = oldPending
	})
	return poolBase, tmpRoot, logRoot
}

func TestFindOrphanIsolation(t *testing.T) {
	poolBase, tmpRoot, logRoot := withTempIsoDirs(t)
	// 池：留下的 sanyi-gone、在用的 sanyi-keep、共享身份的 sanyi-shared、别人的 www.conf
	for _, n := range []string{"sanyi-gone.conf", "sanyi-keep.conf", "sanyi-shared.conf", "www.conf"} {
		isoWrite(t, filepath.Join(poolBase, n), "[pool]\n")
	}
	isoWrite(t, etcPasswdPath, strings.Join([]string{
		"root:x:0:0:root:/root:/bin/bash",
		"sw_gone:x:986:980::/:/sbin/nologin",
		"sw_keep:x:987:980::/:/sbin/nologin",
		"sw_shared:x:900:900::/:/sbin/nologin",
		"nginx:x:80:80::/:/sbin/nologin",
	}, "\n"))
	for _, d := range []string{"gone", "keep", "shared"} {
		for _, root := range []string{tmpRoot, logRoot} {
			if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	got := findOrphanIsolation(map[string]bool{"keep": true})
	var kinds []string
	for _, it := range got {
		kinds = append(kinds, it.Kind+":"+it.Name)
		if it.Name != "gone" {
			t.Fatalf("台账里有的或被排除的也被报出来了：%v", kinds)
		}
	}
	want := []string{"logdir:gone", "pool:gone", "tmpdir:gone", "user:gone"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("该报 %v，实际 %v", want, kinds)
	}
	for _, it := range got {
		if it.Kind == "pool" && it.Ver != "8.3" {
			t.Fatalf("池的版本该认出 8.3，实际 %q", it.Ver)
		}
	}
}

// 台账里有的站，哪怕它只剩一个池（关隔离没卸载干净），也不该从这儿被删。
func TestFindOrphanIsolationKeepsLedgerSites(t *testing.T) {
	poolBase, _, _ := withTempIsoDirs(t)
	isoWrite(t, filepath.Join(poolBase, "sanyi-halfclosed.conf"), "[pool]\n")
	isoWrite(t, etcPasswdPath, "sw_halfclosed:x:1:1::/:/sbin/nologin\n")
	if got := findOrphanIsolation(map[string]bool{"halfclosed": true}); len(got) != 0 {
		t.Fatalf("台账里有的站不该报，实际 %v", got)
	}
}

func TestPurgeOrphanIsolation(t *testing.T) {
	poolBase, tmpRoot, logRoot := withTempIsoDirs(t)
	pool := filepath.Join(poolBase, "sanyi-gone.conf")
	isoWrite(t, pool, "[pool]\n")
	tmpDir := filepath.Join(tmpRoot, "gone")
	logDir := filepath.Join(logRoot, "gone")
	for _, d := range []string{tmpDir, logDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	calls := withFakeSvc(t, true, nil, nil)

	items := []orphanIso{
		{Kind: "pool", Name: "gone", Path: pool, Ver: "8.3"},
		{Kind: "user", Name: "gone"},
		{Kind: "tmpdir", Name: "gone", Path: tmpDir},
		{Kind: "logdir", Name: "gone", Path: logDir},
	}
	removed, kept := purgeOrphanIsolation(items)
	if len(kept) != 0 {
		t.Fatalf("不该有清不掉的，实际 %v", kept)
	}
	if removed != 4 {
		t.Fatalf("该清掉 4 样，实际 %d", removed)
	}
	for _, p := range []string{pool, tmpDir, logDir} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s 还在", p)
		}
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "userdel "+sisoUserName("gone")) {
		t.Fatalf("该删账号，实际命令：%s", joined)
	}
	// 池删了必须 reload，不然 php-fpm 还按老配置养着那份 worker
	reloadIdx := strings.Index(joined, "reload")
	userdelIdx := strings.Index(joined, "userdel")
	if reloadIdx < 0 {
		t.Fatalf("删了池却没 reload，实际命令：%s", joined)
	}
	if userdelIdx >= 0 && reloadIdx > userdelIdx {
		t.Fatalf("reload 该在 userdel 之前（池先没了进程才退得掉），实际：%s", joined)
	}
}

// 账号删不掉（进程还挂着）要如实说，不能当成清完了。
func TestPurgeOrphanIsolationReportsUserdelFailure(t *testing.T) {
	withTempIsoDirs(t)
	withFakeSvc(t, true, nil, func(args ...string) (string, int, error) {
		return "userdel: 用户正在使用中", 1, nil
	})
	removed, kept := purgeOrphanIsolation([]orphanIso{{Kind: "user", Name: "busy"}})
	if removed != 0 || len(kept) != 1 {
		t.Fatalf("该如实报一条清不掉，实际 removed=%d kept=%v", removed, kept)
	}
	if !strings.Contains(kept[0], sisoUserName("busy")) {
		t.Fatalf("要说清是哪个账号，实际 %q", kept[0])
	}
}

func TestApiSiteOrphanIsolationHandlers(t *testing.T) {
	withTestStore(t)
	oldDir := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldDir })
	poolBase, _, _ := withTempIsoDirs(t)
	withFakeSvc(t, true, nil, nil)
	isoWrite(t, filepath.Join(poolBase, "sanyi-gone.conf"), "[pool]\n")
	isoWrite(t, etcPasswdPath, "sw_gone:x:1:1::/:/sbin/nologin\n")

	req := httptest.NewRequest(http.MethodGet, "/api/sites/orphans/isolation", nil)
	w := httptest.NewRecorder()
	apiSiteOrphanIsolation(w, withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
	if body := w.Body.String(); !strings.Contains(body, `"code":0`) || !strings.Contains(body, `"name":"gone"`) {
		t.Fatalf("列表该报出 gone，实际：%s", body)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/sites/orphans/isolation/purge", nil)
	w = httptest.NewRecorder()
	apiSiteOrphanIsolationPurge(w, withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) {
		t.Fatalf("该成功，实际：%s", body)
	}
	if !strings.Contains(body, "网站文件一个没动") {
		t.Fatalf("要说清网站文件没动，实际：%s", body)
	}
	if _, err := os.Stat(filepath.Join(poolBase, "sanyi-gone.conf")); !os.IsNotExist(err) {
		t.Fatalf("池文件还在")
	}

	// 账号是 userdel 删的，假环境里 /etc/passwd 不会跟着变，这里手动抹掉再验空场景
	isoWrite(t, etcPasswdPath, "")
	// 再清一次：没东西了要回一句人话，不是报错
	req = httptest.NewRequest(http.MethodPost, "/api/sites/orphans/isolation/purge", nil)
	w = httptest.NewRecorder()
	apiSiteOrphanIsolationPurge(w, withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
	if body := w.Body.String(); !strings.Contains(body, "没有要清的") {
		t.Fatalf("空场景该回人话，实际：%s", body)
	}
}

// withTempDataDirISO 把 DataDir 指到临时目录（扫描要用它定位面板自己的站点配置副本）。
func withTempDataDirISO(t *testing.T) {
	t.Helper()
	old := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = old })
}

func isoWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 台账丢了、站还在跑的情形：站点配置还指着这个池的 socket，就当它有人用，不许报、更不许删。
// 一刀切下去整站 502，报错只说上游不可用，谁都看不出是清理干的。
func TestFindOrphanIsolationKeepsSitesStillInUse(t *testing.T) {
	poolBase, _, _ := withTempIsoDirs(t)
	oldData := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldData })
	isoWrite(t, filepath.Join(poolBase, "sanyi-live.conf"), "[pool]\n")
	isoWrite(t, etcPasswdPath, "sw_live:x:1:1::/:/sbin/nologin\n")
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	isoWrite(t, filepath.Join(nginxConfDir(), "live.conf"),
		"location ~ \\.php$ {\n  fastcgi_pass unix:/run/php-fpm/sanyi/sanyi-live.sock;\n}\n")

	if got := findOrphanIsolation(map[string]bool{}); len(got) != 0 {
		t.Fatalf("配置还连着这个池，不该报出来，实际 %v", got)
	}
}

// 首页待办里也要说一声：不打开网站页就看不见。池是会真起进程的，不只占块地方。
func TestAlertSiteOrphans(t *testing.T) {
	withTestStore(t)
	withTempDataDirISO(t)
	poolBase, _, _ := withTempIsoDirs(t)
	isoWrite(t, etcPasswdPath, "")

	if got := alertSiteOrphans(); len(got) != 0 {
		t.Fatalf("没有残留时不该报，实际：%+v", got)
	}
	isoWrite(t, filepath.Join(poolBase, "sanyi-gone.conf"), "[pool]\n")
	got := alertSiteOrphans()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条：%+v", len(got), got)
	}
	if got[0].Key != "site:orphan" || got[0].Page != "/sites" {
		t.Fatalf("告警的键和落点不对：%+v", got[0])
	}
	// 台账里还有这个站：它是正常的，不许报
	db.Sites = []Site{{ID: 1, Name: "gone"}}
	if got := alertSiteOrphans(); len(got) != 0 {
		t.Fatalf("台账里的站不该报，实际：%+v", got)
	}
}

// 池删了、reload 没成：必须记下版本，否则再点清理时没有池可删、也就不会再 reload，
// 那份池会一直在 php-fpm 内存里跑到下次重启（页面上却写着"已清理"）。
func TestPurgeOrphanIsolationRemembersFailedReload(t *testing.T) {
	poolBase, _, _ := withTempIsoDirs(t)
	pool := filepath.Join(poolBase, "sanyi-gone.conf")
	isoWrite(t, pool, "[pool]\n")
	// 第一次：reload 失败
	withFakeSvc(t, true, func(args ...string) (string, int, error) {
		return "Job for php-fpm.service failed", 1, nil
	}, nil)
	items := []orphanIso{{Kind: "pool", Name: "gone", Path: pool, Ver: "8.3"}}
	removed, kept := purgeOrphanIsolation(items)
	if removed != 1 || len(kept) == 0 {
		t.Fatalf("该说清掉了但没 reload 成，实际 removed=%d kept=%v", removed, kept)
	}
	if !sisoPendingLoad()["8.3"] {
		t.Fatalf("没把失败的版本记下来，下次就补不上了")
	}
	// 再点清理：池文件已经不在，没有池可删，但记号里的版本还要再补一次
	withFakeSvc(t, true, nil, nil)
	sisoReloadPending()
	if len(sisoPendingLoad()) != 0 {
		t.Fatalf("补成功之后该把记号清掉，实际 %v", sisoPendingLoad())
	}
}

// 空版本（RHEL 系统包那种不分版本的 php-fpm）在记号文件里不能被空格吃掉。
func TestPendingReloadEmptyVersionRoundTrip(t *testing.T) {
	withTempIsoDirs(t)
	sisoPendingSave(map[string]bool{"": true, "8.3": true})
	got := sisoPendingLoad()
	if !got[""] || !got["8.3"] {
		t.Fatalf("空版本和 8.3 都该留得住，实际 %v", got)
	}
}

// 台账勾了独立运行、机器上池没了：这个站的 PHP 页面必然 502/500，
// 而列表上还写着「独立运行」。启动自检建不起来的只写日志，用户看不到。
func TestAlertIsolatedMissing(t *testing.T) {
	withTestStore(t)
	poolBase, _, _ := withTempIsoDirs(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	db.Sites = []Site{{ID: 1, Name: "isolive", Status: 1, Isolated: 1, PHPEnabled: 1, PHPVersion: "8.2"}}
	if got := alertIsolatedMissing(); len(got) != 1 {
		t.Fatalf("池不在，该报一条，实际：%+v", got)
	} else if got[0].Key != "site:isolated" || !strings.Contains(got[0].Detail, "isolive") {
		t.Fatalf("告警的键或点名的站不对：%+v", got[0])
	}

	// 池建出来了就不报
	isoWrite(t, filepath.Join(poolBase, sisoPoolName("isolive")+".conf"), "[isolive]")
	if got := alertIsolatedMissing(); len(got) != 0 {
		t.Fatalf("池在的时候不该报，实际：%+v", got)
	}

	// 没勾独立的站（用共享池）不掺和
	db.Sites = []Site{{ID: 2, Name: "shared1", Status: 1, PHPEnabled: 1, PHPVersion: "8.2"}}
	if got := alertIsolatedMissing(); len(got) != 0 {
		t.Fatalf("没勾独立的站不该报，实际：%+v", got)
	}
}

// ===== 原 site_create_lock_test.go =====
// 建站这条以前整段占着全局写锁：写配置、nginx -t、reload，再等 400ms 确认真起来了，
// 测试机实测占锁 453ms（其中 nginx -t 只有 7ms、reload 19ms）。这 450ms 里一个字节
// 台账都不碰，却把全站页面卡在后面等。
//
// 这条测试的钉法：把 runRoot（所有要 root 的外部命令都走它）换成本地替身，
// 替身里当场试着拿全局写锁——拿得到才说明"外部命令是在锁外跑的"。
// 谁要是把建站挪回全局锁里，这里立刻红。
func TestSiteCreateDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/sites") {
		t.Fatal("建站应该由 handler 自己管锁（发布那 450ms 不能占着全局锁）")
	}

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldHook := runRootHook
	lockFree := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 这一下是"外面正好有人要拿锁"的替身：能拿到 = 建站没占着锁
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	w := httptest.NewRecorder()
	createSite(w, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
		map[string]any{"name": "lockfree", "port": 8091}, "")

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("建站没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("发布期间全局写锁被占着（外部命令是在锁里跑的），建站又会冻住全站")
	}
	// 站得真进台账、目录真建出来
	found := false
	for _, s := range db.Sites {
		if s.Name == "lockfree" {
			found = true
		}
	}
	if !found {
		t.Fatal("建完没记进台账")
	}
	if _, err := os.Stat(filepath.Join(web, "lockfree")); err != nil {
		t.Fatalf("网站目录没建出来：%v", err)
	}
	// 记操作日志（这一段是它在写锁里自己记的）
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "新增站点" && op.Detail == "lockfree" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("建站没记操作日志")
	}
}

// 建完站以后，同名再建一次必须被拒，而且不能多出一个站。
func TestSiteCreateRejectsDuplicateAfterBuild(t *testing.T) {
	testSite(t)

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	first := httptest.NewRecorder()
	createSite(first, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
		map[string]any{"name": "dup", "port": 8082}, "")
	if !strings.Contains(first.Body.String(), `"code":0`) {
		t.Fatalf("第一次建站没成功：%s", first.Body.String())
	}

	second := httptest.NewRecorder()
	createSite(second, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
		map[string]any{"name": "dup", "port": 8083}, "")
	if !strings.Contains(second.Body.String(), `"code":1`) {
		t.Fatalf("同名站居然建成了第二个：%s", second.Body.String())
	}
	n := 0
	for _, s := range db.Sites {
		if s.Name == "dup" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("台账里有 %d 个 dup，应当只有 1 个", n)
	}
}

// 记台账这一步必须在全局写锁里：db.next 和 append 都在改内存。
// 这条用"拿不到写锁时不许静默写台账"来钉——先占住锁，另开一个 goroutine 建站，
// 它必须停在拿锁那一步，等锁放开才继续。
func TestSiteCreateWaitsForLockToRecord(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	storeMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w := httptest.NewRecorder()
		createSite(w, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
			map[string]any{"name": "waitrec", "port": 8084}, "")
	}()

	// 锁还攥在手里，这时台账里不该出现这个站
	select {
	case <-done:
		storeMu.Unlock()
		t.Fatal("全局写锁还在别人手里，建站就把台账写了")
	case <-time.After(300 * time.Millisecond):
	}
	if len(db.Sites) != 0 {
		storeMu.Unlock()
		t.Fatalf("锁还没放，台账已经有 %d 个站", len(db.Sites))
	}
	storeMu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("锁放开后建站还是没完成")
	}
	if len(db.Sites) != 1 {
		t.Fatalf("锁放开后应当记进 1 个站，现在是 %d 个", len(db.Sites))
	}
}

// 删站以前也整段占着全局写锁：摘配置 + nginx -t + reload + 等 400ms 验真，
// 测试机实测占锁 435ms。站一删，全站页面跟着等。
// 现在摘配置在锁外，锁里只剩"目录挪回收站 + 删台账 + 吊销令牌"。
func TestSiteDeleteDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("DELETE", "/api/sites/9") {
		t.Fatal("删站应该由 handler 自己管锁（摘配置那 400ms 不能占着全局锁）")
	}

	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	oldHook := runRootHook
	lockFree := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	siteDir := filepath.Join(web, "gone")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 9, Name: "gone", RootPath: siteDir, Port: 8089, Status: 1}}

	req := withAdmin(httptest.NewRequest("DELETE", "/api/sites/9", nil))
	req.SetPathValue("id", "9")
	w := httptest.NewRecorder()
	apiSitesDelete(w, req)

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("删站没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("删站期间全局写锁被占着（外部命令是在锁里跑的），删一个站又会冻住全站")
	}
	if len(db.Sites) != 0 {
		t.Fatalf("台账里还留着 %d 个站", len(db.Sites))
	}
	if _, err := os.Stat(siteDir); !os.IsNotExist(err) {
		t.Fatal("网站目录没挪走")
	}
	// 回收站里得能找回来，且带着站点设置（不然还原只有一个空目录）
	found := false
	for _, it := range db.Trash {
		if it.OriginalPath == siteDir {
			found = true
		}
	}
	if !found {
		t.Fatal("回收站里没这条记录，用户永远还原不回来")
	}
}

// 删不存在的站：如实说，不写台账、不记删除日志。
func TestSiteDeleteMissingSite(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	req := withAdmin(httptest.NewRequest("DELETE", "/api/sites/404", nil))
	req.SetPathValue("id", "404")
	w := httptest.NewRecorder()
	apiSitesDelete(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `"code":1`) || !strings.Contains(body, "站点不存在") {
		t.Fatalf("删不存在的站回话不对：%s", body)
	}
	for _, op := range db.Ops {
		if op.Action == "删除站点" {
			t.Fatalf("没删成却记了一条删除日志：%+v", op)
		}
	}
}

// ===== 原 site_isolate_all_test.go =====
// 挑站只看三样：开了 PHP、写了版本、还没独立。纯静态站和已独立的不该出现。
func TestLoosePHPSitesPicksOnlyUnisolatedPHP(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{
		{ID: 1, Name: "static1", PHPEnabled: 0, Isolated: 0, Status: 1},
		{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 0, Status: 1},
		{ID: 3, Name: "phpsafe", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 1, Status: 1},
		{ID: 4, Name: "phpstop", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 0, Status: 0},
		{ID: 5, Name: "phpnover", PHPEnabled: 1, PHPVersion: "", Isolated: 0, Status: 1},
	}
	storeMu.Unlock()

	got := loosePHPSites()
	names := map[string]bool{}
	for _, s := range got {
		names[s.Name] = true
	}
	if !names["phpnew"] || !names["phpstop"] {
		t.Fatalf("开着 PHP 又没独立的站都该选中（含停用的），实际：%v", names)
	}
	for _, bad := range []string{"static1", "phpsafe", "phpnover"} {
		if names[bad] {
			t.Fatalf("%s 不该被选中", bad)
		}
	}
}

// 没有要改的站时不该起任务，直接一句话回话。
func TestIsolateAllNoWork(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 1, Name: "static1", PHPEnabled: 0, Status: 1}}
	storeMu.Unlock()

	called := false
	old := isolateAllRun
	isolateAllRun = func(stage func(string)) error { called = true; return nil }
	defer func() { isolateAllRun = old }()

	w := httptest.NewRecorder()
	apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
	if called {
		t.Fatal("没有要改的站，不该真起任务")
	}
	var resp struct {
		Data struct {
			Started bool   `json:"started"`
			Reason  string `json:"reason"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Data.Started {
		t.Fatalf("不该回 started=true：%s", w.Body.String())
	}
	if resp.Data.Reason == "" {
		t.Fatal("得说清为什么没起")
	}
}

// 有活时接口只占坑就回话，真活在后台上跑；跑完结果里逐站有账。
func TestIsolateAllStartsAndReports(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Status: 1}}
	storeMu.Unlock()

	done := make(chan struct{})
	old := isolateAllRun
	isolateAllRun = func(stage func(string)) error {
		stage("正在把 phpnew 换成它自己的运行身份（1/1）")
		isolateAllJob.setResult(isolateAllReport{
			Total:  1,
			Done:   []string{"phpnew"},
			Failed: []isolateFail{{Name: "lost", Reason: "配置没能重新发出去"}},
		})
		isolateAllJob.setFinal("1 个站改好了，1 个没改成")
		close(done)
		return nil
	}
	defer func() { isolateAllRun = old }()

	w := httptest.NewRecorder()
	apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
	var resp struct {
		Data struct {
			Started bool `json:"started"`
			Total   int  `json:"total"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.Data.Started || resp.Data.Total != 1 {
		t.Fatalf("该起了任务并报总数：%s", w.Body.String())
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	// 收尾那一刻可能还没落（finish 在 logOp 之后），等一下再看快照
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sn := isolateAllJob.snapshot()
		if sn["running"] == false {
			if sn["ok"] != true {
				t.Fatalf("该算跑完了：%v", sn)
			}
			rep, _ := json.Marshal(sn["result"])
			if len(rep) == 0 || string(rep) == "null" {
				t.Fatal("结果里没有逐站账")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("任务一直没结束")
}

// 已经有长任务在跑时不能并行起第二个：两个都在改属主会互相踩。
func TestIsolateAllRefusesWhenBusy(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Status: 1}}
	storeMu.Unlock()

	isolateAllJob.mu.Lock()
	isolateAllJob.running = true
	isolateAllJob.stage = "正在把某站换成它自己的运行身份（2/5）"
	isolateAllJob.mu.Unlock()
	defer func() {
		isolateAllJob.mu.Lock()
		isolateAllJob.running = false
		isolateAllJob.stage = ""
		isolateAllJob.mu.Unlock()
	}()

	w := httptest.NewRecorder()
	apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
	if w.Code != 200 && w.Code != 0 {
		t.Logf("code=%d", w.Code)
	}
	body := w.Body.String()
	if !contains(body, "正在把某站换成它自己的运行身份") {
		t.Fatalf("拒绝时该把正在干什么说出来：%s", body)
	}
}

// 报告结构要能被页面直接读：done 是站名数组，failed 里带原因。
func TestIsolateAllReportShape(t *testing.T) {
	rep := isolateAllReport{
		Total:  2,
		Done:   []string{"a"},
		Failed: []isolateFail{{Name: "b", Reason: "原因"}},
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	_ = json.Unmarshal(b, &back)
	if _, ok := back["done"].([]any); !ok {
		t.Fatalf("done 应该是数组：%s", b)
	}
	if f, ok := back["failed"].([]any); !ok || len(f) != 1 {
		t.Fatalf("failed 应该是一条条带原因的：%s", b)
	}
}

// 并发点两次，只能起一个。
func TestIsolateAllSingleFlight(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Status: 1}}
	storeMu.Unlock()

	gate := make(chan struct{})
	old := isolateAllRun
	isolateAllRun = func(stage func(string)) error {
		<-gate
		return nil
	}
	defer func() { isolateAllRun = old }()

	var wg sync.WaitGroup
	started := 0
	var mu sync.Mutex
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
			var r struct {
				Data struct {
					Started bool `json:"started"`
				} `json:"data"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &r)
			if r.Data.Started {
				mu.Lock()
				started++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(gate)
	if started != 1 {
		t.Fatalf("两次点击只能起一个任务，实际起了 %d 个", started)
	}
	// 等后台真正收尾，免得留个 running=true 影响后面的用例
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if isolateAllJob.snapshot()["running"] == false {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ===== 原 site_restore_test.go =====
// 删站点 → 回收站 → 还原：站本身也得回来，不能只还一堆文件。
// 以前点"恢复"只把目录搬回去，用户还得自己去建个同名站，端口域名备注全重填。
func TestSiteRestoreRebuildsStation(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		root := filepath.Join(web, "back1")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		site := mkSite(7, 0, "back1")
		site.RootPath = root
		site.Domain = "back1.example.com"
		site.Port = 8083
		site.Remark = "客户A的主站"
		db.Sites = []Site{site}

		// 删站：目录进回收站，站点设置跟着记一条
		item, err := moveToTrash(site.RootPath)
		if err != nil {
			t.Fatalf("挪进回收站失败：%v", err)
		}
		markTrashSite(item.ID, site)
		db.Sites = nil

		// 回收站里的那条得带着站点设置
		var saved TrashItem
		for _, it := range db.Trash {
			if it.ID == item.ID {
				saved = it
			}
		}
		if saved.Site == nil {
			t.Fatal("回收站没记住站点设置，还原时站就回不来")
		}
		if saved.Site.Remark != "客户A的主站" {
			t.Fatalf("备注没存上：%q", saved.Site.Remark)
		}

		// 还原文件
		if err := restoreTrash(item.ID); err != nil {
			t.Fatalf("还原文件失败：%v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "index.html")); err != nil {
			t.Fatal("文件没还原回来")
		}

		// 还原站点
		msg, rerr := rebuildSiteFromTrash(saved)
		if rerr != nil {
			t.Fatalf("站点没接回来：%v", rerr)
		}
		if len(db.Sites) != 1 || db.Sites[0].Name != "back1" {
			t.Fatalf("台账里没有这个站：%+v", db.Sites)
		}
		if db.Sites[0].Port != 8083 || db.Sites[0].Remark != "客户A的主站" {
			t.Fatalf("设置没还原：端口 %d 备注 %q", db.Sites[0].Port, db.Sites[0].Remark)
		}
		if db.Sites[0].Status != 1 {
			t.Fatal("还原后站点应该是开着的")
		}
		if _, err := os.Stat(filepath.Join(DataDir, "nginx", "back1.conf")); err != nil {
			t.Fatal("站点配置没重新生成")
		}
		if !strings.Contains(msg, "back1.example.com") {
			t.Fatalf("提示里应该说怎么打开：%s", msg)
		}
	})
}

// 端口被别的程序占了：还原站不能硬抢，换一个空的，并且告诉用户换了。
func TestSiteRestoreAvoidsBusyPort(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return p == 8083 }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		root := filepath.Join(web, "back2")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		site := mkSite(8, 0, "back2")
		site.RootPath = root
		site.Port = 8083

		msg, err := rebuildSiteFromTrash(TrashItem{Site: &site})
		if err != nil {
			t.Fatalf("还原失败：%v", err)
		}
		if db.Sites[0].Port == 8083 {
			t.Fatal("端口被占还硬用，站会打不开")
		}
		if !strings.Contains(msg, "端口") {
			t.Fatalf("换了端口得告诉用户：%s", msg)
		}
	})
}

// 同名站点已经在的时候，别把两个站塞成一团。
func TestSiteRestoreRefusesDuplicateName(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		root := filepath.Join(web, "back3")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		site := mkSite(9, 0, "back3")
		site.RootPath = root
		db.Sites = []Site{site}

		if _, err := rebuildSiteFromTrash(TrashItem{Site: &site}); err == nil {
			t.Fatal("同名站点已经存在，应该拒绝重建")
		}
		if len(db.Sites) != 1 {
			t.Fatalf("台账被改乱了：%+v", db.Sites)
		}
	})
}

// 原来的编号被别的站占了：还原时要换新号，而且新号不能跟任何现有站撞。
// 这里曾经把自增表名写成 "site"（应为 "sites"），号从 1 开始发，
// 第一次撞上 id=1 的站就会把人家顶掉。
func TestSiteRestoreNewIDDoesNotCollide(t *testing.T) {
	web := aiTestEnv(t)
	withTestDB(t, func() {
		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		// 现有站占着 1、2，回收站里那条原来也是 2（删掉之后 2 被新人用了）
		a := mkSite(1, 0, "a")
		a.RootPath = filepath.Join(web, "a")
		b := mkSite(2, 0, "b")
		b.RootPath = filepath.Join(web, "b")
		db.Sites = []Site{a, b}
		db.Seq["sites"] = 2

		old2 := mkSite(2, 0, "gone")
		old2.RootPath = filepath.Join(web, "gone")
		if err := os.MkdirAll(old2.RootPath, 0o755); err != nil {
			t.Fatal(err)
		}
		db.Trash = []TrashItem{{ID: 1, Name: "gone", OriginalPath: old2.RootPath, IsDir: true, Site: &old2}}

		msg, err := rebuildSiteFromTrash(db.Trash[0])
		if err != nil {
			t.Fatalf("还原失败：%v", err)
		}
		if msg == "" {
			t.Fatal("应该给一句说明")
		}
		if len(db.Sites) != 3 {
			t.Fatalf("站没建回来：%d 个", len(db.Sites))
		}
		seen := map[int]string{}
		for _, s := range db.Sites {
			if prev, dup := seen[s.ID]; dup {
				t.Fatalf("编号 %d 被「%s」和「%s」同时用了", s.ID, prev, s.Name)
			}
			seen[s.ID] = s.Name
		}
		if _, ok := seen[1]; !ok {
			t.Fatal("原来的站 a 被顶掉了")
		}
	})
}

// ===== 原 site_update_test.go =====
// 直接调 handler 时没有中间件注入登录态，手工补一个，
// 不然走到"记操作日志"那一步会拿 nil 解引用。
func withAdminSession(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessKey, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
}

// 改站时目录不许动：目录跟网站名、配置文件名是一套的，
// 放开了改会让站点指到一个空目录，页面立刻白屏，而面板不会替你搬文件。
func TestSiteRootPathIsImmutable(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		s := mkSite(10, 0, "web1")
		s.RootPath = NginxWebRoot + "/web1"
		s.Port = 80
		// 停用状态：只验台账改动，不去碰系统 nginx
		s.Status = 0
		db.Sites = []Site{s}

		body := `{"root_path":"` + NginxWebRoot + `/other"}`
		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		// 注意：业务失败沿用全项目约定——HTTP 200 + body 里 code:1，
		// 所以这里看 body，不看状态码。
		body1 := w.Body.String()
		if strings.Contains(body1, `"code":0`) {
			t.Fatal("改目录竟然成功了：站点会指到空目录，页面白屏")
		}
		if !strings.Contains(body1, "不能改") {
			t.Fatalf("拒绝理由要说人话，实际：%s", body1)
		}
		if db.Sites[0].RootPath != NginxWebRoot+"/web1" {
			t.Fatalf("目录被改了：%s", db.Sites[0].RootPath)
		}

		// 原样提交（前端 readonly 会把原值一起带上来）应当通过，不能把正常保存也拦掉
		body2 := `{"root_path":"` + NginxWebRoot + `/web1","domain":"a.example.com"}`
		r2 := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(body2))
		r2.Header.Set("Content-Type", "application/json")
		r2.SetPathValue("id", "10")
		r2 = withAdminSession(r2)
		w2 := httptest.NewRecorder()
		apiSitesUpdate(w2, r2)
		if !strings.Contains(w2.Body.String(), `"code":0`) {
			t.Fatalf("原值提交被误拦：%s", w2.Body.String())
		}
		if db.Sites[0].Domain != "a.example.com" {
			t.Fatal("域名没写进去")
		}
	})
}

// 备注要能清空。以前是「非空才写」，用户删掉备注保存后它又冒出来。
func TestSiteRemarkCanBeCleared(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		s := mkSite(10, 0, "web1")
		s.Remark = "老备注"
		db.Sites = []Site{s}

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"remark":""}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if w.Code != 200 {
			t.Fatalf("清空备注失败：%s", w.Body.String())
		}
		if db.Sites[0].Remark != "" {
			t.Fatalf("备注没清掉，还是：%q", db.Sites[0].Remark)
		}
	})
}

// 域名要能解绑：以前走「非空才写」，用户把域名删干净保存，域名又冒出来了
// （跟备注那个老毛病一模一样），结果想改成纯 IP 访问只能删站重建。
func TestSiteDomainCanBeCleared(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(21, 0, "web21")
		s.Domain = "a.example.com"
		s.Port = 80
		s.RootPath = NginxWebRoot + "/web21"
		s.Status = 0 // 停用：只验台账，不碰系统 nginx
		db.Sites = []Site{s}

		body := `{"domain":"","port":80}`
		r := httptest.NewRequest("PUT", "/api/sites/21", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "21")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if got := db.Sites[0].Domain; got != "" {
			t.Fatalf("域名没解绑，还是 %q", got)
		}
		// 得告诉用户"现在怎么打开"，不然以为站被改坏了
		if !strings.Contains(w.Body.String(), "解绑") {
			t.Fatalf("解绑后要说清楚现在怎么打开，实际：%s", w.Body.String())
		}
	})
}

// 没传 domain 字段的请求（比如只改备注）不许动域名——改空和没提是两回事。
func TestSiteDomainKeptWhenFieldOmitted(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(22, 0, "web22")
		s.Domain = "keep.example.com"
		s.Port = 80
		s.RootPath = NginxWebRoot + "/web22"
		s.Status = 0
		db.Sites = []Site{s}

		body := `{"remark":"只改备注"}`
		r := httptest.NewRequest("PUT", "/api/sites/22", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "22")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if db.Sites[0].Domain != "keep.example.com" {
			t.Fatalf("没传 domain 却把域名改了：%q", db.Sites[0].Domain)
		}
	})
}

// 解绑后这个站得靠端口区分。80 的默认位已经有别的"没域名"站在用，
// 就得自动让开端口——两个 server_name _ 撞在一起，后改的那个看着在跑其实不生效。
func TestSiteDomainClearYields80ToExisting(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		// 邻居：没域名、运行中、占着 80 的默认位
		a := mkSite(23, 0, "iponly")
		a.Domain = ""
		a.Port = 80
		a.Status = 1
		a.RootPath = NginxWebRoot + "/iponly"
		// 本站：有域名，要解绑
		b := mkSite(24, 0, "web24")
		b.Domain = "b.example.com"
		b.Port = 80
		b.Status = 0
		b.RootPath = NginxWebRoot + "/web24"
		db.Sites = []Site{a, b}

		body := `{"domain":"","port":80}`
		r := httptest.NewRequest("PUT", "/api/sites/24", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "24")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("解绑被拦了：%s", w.Body.String())
		}
		if got := db.Sites[1].Port; got == 80 {
			t.Fatal("80 已经被别的没域名站占着，还留在 80 上会撞车")
		}
	})
}
