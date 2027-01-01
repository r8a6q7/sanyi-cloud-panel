package panel

// 站点隔离在系统里留三样东西：池文件、专用账号、两个私有目录。删站时面板会一起收，
// 但收不干净的情形有（池被占着删不掉、整目录搬过机器、手改台账、建站半途失败）。
// 池留着最要紧：它是一个真在跑的池，php-fpm 会按它起 worker，站都没了还在吃内存。
//
// 这里钉住四件事：
//  1. 只报台账里**压根没有这个站**的东西——台账里有的，哪怕关了隔离也不碰
//  2. 共享身份账号 sw_shared 永远不算孤儿（所有没隔离的 PHP 站都跑在它名下）
//  3. 清的时候先删池、再 reload php-fpm、最后删账号（顺序反了 userdel 会说"正在使用"）
//  4. 清不干净要如实说，不能回一句"清完了"

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
