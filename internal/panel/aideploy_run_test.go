package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// aiDeployEnv 建一套干净的：台账、站点、数据目录、单站锁全清。
func aiDeployEnv(t *testing.T) Site {
	t.Helper()
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	// 这些测试直接调 handler，不经过 apiAuth 中间件，得自己备一个真账号，
	// 不然 currentUser 查不到人，归属判断会把管理员也一起拦掉。
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: aiContractVersion}}
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	aiRollbacks = &aiRollbackStore{}
	aiVerifyHook = aiVerifySiteLocal
	aiSiteUnlock(1)
	return site
}

// asAdmin 给请求挂上管理员登录态（和真实会话一样带 UID）。
func asAdmin(r *http.Request) *http.Request {
	return withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
}

// aiFakeCheck 造一条已通过的预检记录，包真解到隔离目录。
func aiFakeCheck(t *testing.T, site Site, pkg string) AIDeployCheck {
	t.Helper()
	dir := filepath.Join(aiTempRoot(), aiRandID())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "package.zip")
	data, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
	pkgSHA, _ := aiSHA256File(dst)
	baseHash, _, _ := aiTreeHash(site.RootPath)
	res, err := aiScanPackage(dst, dir, site.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Violations) > 0 {
		t.Fatalf("测试包本身不合规：%+v", res.Violations)
	}
	nowT := time.Now()
	c := AIDeployCheck{
		ID: aiRandID(), SiteID: site.ID, TokenID: 1, Status: "passed", Passed: true,
		PackageSHA256: pkgSHA, ManifestSHA256: res.ManifestSHA256, BaseTreeHash: baseHash,
		BaseHashMode: "content", RulesVersion: aiContractVersion, CheckerVersion: aiCheckerVersion,
		Files: res.Files, UnpackedBytes: res.UnpackedBytes, Entrypoint: res.Entrypoint,
		Changes: res.Changes, TempDir: dir,
		CreatedAt: nowT.Format("2006-01-02 15:04:05"),
		ExpiresAt: nowT.Add(aiCheckTTL).Format("2006-01-02 15:04:05"),
	}
	aiChecks.put(c)
	return c
}

func aiNewDeployRec(c AIDeployCheck, reqID string) AIDeployRecord {
	r := AIDeployRecord{
		ID: aiRandID(), SiteID: c.SiteID, TokenID: 1, CheckID: c.ID, RequestID: reqID,
		Kind: "deploy", PackageSHA256: c.PackageSHA256, ManifestSHA256: c.ManifestSHA256,
		BaseTreeHash: c.BaseTreeHash, RulesVersion: c.RulesVersion,
		Status: aiStQueued, CreatedAt: now(),
	}
	aiDeploys.put(r)
	return r
}

func aiReadIndex(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "index.html"))
	if err != nil {
		return ""
	}
	return string(b)
}

// 一次正常发布：目录真的换了，旧版留成可回滚版本。
func TestAIDeploySucceedsAndKeepsBackup(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }

	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>new</h1>"},
		{name: "a/b.txt", body: "hello"},
	})
	c := aiFakeCheck(t, site, pkg)
	rec := aiNewDeployRec(c, "req-1")

	out := aiRunDeployment(rec.ID)
	if out.Status != aiStSucceeded {
		t.Fatalf("应该成功，实际 %s / %s / %s", out.Status, out.Error, out.Message)
	}
	if aiReadIndex(t, site.RootPath) != "<h1>new</h1>" {
		t.Fatal("网站文件没换过去")
	}
	if _, err := os.Stat(filepath.Join(site.RootPath, "a/b.txt")); err != nil {
		t.Fatal("子目录文件没落盘")
	}
	if !out.Verified {
		t.Fatal("成功后应标记已验证")
	}
	// 换上去的目录必须是谁都进得去的 0755：文件从 0700 的解包区复制来，
	// 一路带着 0700，真机上 nginx 是另一个用户，进不去就是线上 404。
	if fi, err := os.Stat(site.RootPath); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o755 {
		t.Fatalf("站点根目录权限应归一成 0755，实际 %o", fi.Mode().Perm())
	}
	if fi, err := os.Stat(filepath.Join(site.RootPath, "index.html")); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm()&0o044 == 0 {
		t.Fatalf("首页别人读不了（%o），nginx 会 403/404", fi.Mode().Perm())
	}
	if fi, err := os.Stat(filepath.Join(site.RootPath, "a")); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o755 {
		t.Fatalf("子目录权限应归一成 0755，实际 %o", fi.Mode().Perm())
	}

	// 旧版要留一份，而且内容还是老首页
	backs := aiRollbacks.list(site.ID)
	if len(backs) != 1 {
		t.Fatalf("应该留 1 个回滚版本，实际 %d", len(backs))
	}
	old := filepath.Join(filepath.Dir(site.RootPath), backs[0].Dir)
	if aiReadIndex(t, old) != "<h1>old</h1>" {
		t.Fatal("回滚版本里不是原来的首页，等于把旧站弄丢了")
	}
	// 临时区不能留在站点父目录里
	ents, _ := os.ReadDir(filepath.Dir(site.RootPath))
	for _, e := range ents {
		if strings.Contains(e.Name(), aiDeploySuffix) {
			t.Fatalf("临时目录没清干净：%s", e.Name())
		}
	}
	if _, err := os.Stat(aiRecoveryPath()); err == nil {
		t.Fatal("成功了还留着恢复记录")
	}
}

// 验证不过：必须自动退回上一版，网站还得是老的。
func TestAIDeployVerifyFailureRollsBack(t *testing.T) {
	site := aiDeployEnv(t)
	// 第一次验证失败（新版本坏了），回滚后复验必须成功（老版本是好的）。
	calls := 0
	aiVerifyHook = func(Site, string) error {
		calls++
		if calls == 1 {
			return errTestVerify
		}
		return nil
	}

	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>broken</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	rec := aiNewDeployRec(c, "req-2")

	out := aiRunDeployment(rec.ID)
	if out.Status != aiStFailed || out.Error != "VERIFY_FAILED" {
		t.Fatalf("应该因验证失败而失败，实际 %s / %s", out.Status, out.Error)
	}
	if out.RollbackStatus != "done" || !out.RolledBack {
		t.Fatalf("应该已经自动回滚：%+v", out)
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>old</h1>" {
		t.Fatalf("回滚后首页应该还是老的，实际 %q", got)
	}
	if backs := aiRollbacks.list(site.ID); len(backs) != 0 {
		t.Fatal("失败的回滚不该留下可回滚版本")
	}
}

var errTestVerify = &testErr{"本机打不开"}

type testErr struct{ s string }

func (e *testErr) Error() string { return e.s }

// 预检之后有人手动改了线上文件：必须拒绝，且一个文件都不许动。
func TestAIDeployRejectsWhenSiteChanged(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }

	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>new</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	rec := aiNewDeployRec(c, "req-3")

	// 有人手工改了一行
	if err := os.WriteFile(filepath.Join(site.RootPath, "index.html"), []byte("<h1>手改</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := aiRunDeployment(rec.ID)
	if out.Status != aiStFailed || out.Error != "SITE_CHANGED" {
		t.Fatalf("应该报 SITE_CHANGED，实际 %s / %s", out.Status, out.Error)
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>手改</h1>" {
		t.Fatalf("拒绝时不该动文件，实际首页变成 %q", got)
	}
}

// 包在预检之后被换掉：指纹对不上，拒绝。
func TestAIDeployRejectsSwappedPackage(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }

	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>new</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	rec := aiNewDeployRec(c, "req-4")

	// 偷偷换包
	if err := os.WriteFile(filepath.Join(c.TempDir, "package.zip"), []byte("PK\x03\x04fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := aiRunDeployment(rec.ID)
	if out.Error != "PACKAGE_CHANGED" {
		t.Fatalf("应该报 PACKAGE_CHANGED，实际 %s", out.Error)
	}
}

// 只检查模式：连跑都不许跑。
func TestAIDeployRespectsInspectOnly(t *testing.T) {
	site := aiDeployEnv(t)
	db.AIDeploy[0].Mode = aiModeInspect
	aiVerifyHook = func(Site, string) error { return nil }
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>new</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	out := aiRunDeployment(aiNewDeployRec(c, "req-5").ID)
	if out.Status != aiStFailed || out.Error != "MODE_NOT_ALLOWED" {
		t.Fatalf("只检查模式必须拒绝，实际 %s / %s", out.Status, out.Error)
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>old</h1>" {
		t.Fatal("拒绝时不该动文件")
	}
}

// 站点被别的部署占着：明确报忙，不硬等。
func TestAIDeployReportsBusyWhenSiteLocked(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }
	if !aiSiteTryLock(site.ID) {
		t.Fatal("测试自己锁不上")
	}
	defer aiSiteUnlock(site.ID)

	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>new</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	out := aiRunDeployment(aiNewDeployRec(c, "req-6").ID)
	if out.Error != "SITE_BUSY" {
		t.Fatalf("应该报 SITE_BUSY，实际 %s", out.Error)
	}
}

// 回滚：能换回指定版本，且留一份“刚才那版”供再次回滚。
func TestAIDeployRollbackRestoresVersion(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }

	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>v2</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	first := aiRunDeployment(aiNewDeployRec(c, "req-7").ID)
	if first.Status != aiStSucceeded {
		t.Fatalf("第一版没发成功：%s %s", first.Error, first.Message)
	}
	backs := aiRollbacks.list(site.ID)
	if len(backs) != 1 {
		t.Fatal("没有可回滚版本")
	}
	entry, ok := aiRollbacks.get(backs[0].ID)
	if !ok {
		t.Fatal("查不到回滚版本")
	}

	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Kind: "rollback",
		Status: aiStQueued, BackupID: entry.ID, RestoreFrom: entry.Dir,
		ExpectedCur: first.ID, CreatedAt: now()}
	aiDeploys.put(rec)
	parent := filepath.Dir(site.RootPath)
	out := aiRunRollback(rec, site, parent2(parent, entry.Dir))
	if out.Status != aiStSucceeded {
		t.Fatalf("回滚应该成功，实际 %s / %s / %s", out.Status, out.Error, out.Message)
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>old</h1>" {
		t.Fatalf("回滚后应该是老首页，实际 %q", got)
	}
	// 刚才那一版也得留着，不然回滚错了就回不去
	if n := len(aiRollbacks.list(site.ID)); n != 2 {
		t.Fatalf("回滚后应该有两个版本可退，实际 %d", n)
	}
}

// 回滚版本列表上的“文件 N 个”必须是那一版自己的数字。
// 之前数的是刚换上去那一版，列表上写着“上一版 2 个文件”，点回去其实是 1 个——
// 人就是照着这个数字判断该点哪个，错了会点错版本。
func TestAIRollbackEntryCountsItsOwnFiles(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }

	// 老站只有 index.html，新包多带一个 css
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>v2</h1>"},
		{name: "css/a.css", body: "body{}"},
	})
	c := aiFakeCheck(t, site, pkg)
	first := aiRunDeployment(aiNewDeployRec(c, "req-cnt").ID)
	if first.Status != aiStSucceeded {
		t.Fatalf("发布失败：%s %s", first.Error, first.Message)
	}
	backs := aiRollbacks.list(site.ID)
	if len(backs) != 1 {
		t.Fatalf("应该正好一个可回滚版本，实际 %d", len(backs))
	}
	// 备份的是老站，老站就 1 个文件
	if backs[0].Files != 1 {
		t.Fatalf("回滚版本文件数应该记老站的 1 个，实际 %d", backs[0].Files)
	}
	entry, _ := aiRollbacks.get(backs[0].ID)

	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Kind: "rollback",
		Status: aiStQueued, BackupID: entry.ID, RestoreFrom: entry.Dir,
		ExpectedCur: first.ID, CreatedAt: now()}
	aiDeploys.put(rec)
	parent := filepath.Dir(site.RootPath)
	out := aiRunRollback(rec, site, parent2(parent, entry.Dir))
	if out.Status != aiStSucceeded {
		t.Fatalf("回滚失败：%s %s", out.Status, out.Message)
	}
	// 回滚后新存的那份是刚才的 2 文件版本；本次记录也应记 1 个（换回老站的内容）
	if out.Files != 1 {
		t.Fatalf("回滚记录应记换上去的 1 个文件，实际 %d", out.Files)
	}
	var kept *aiRollbackEntry
	for _, b := range aiRollbacks.list(site.ID) {
		if b.DeploymentID == rec.ID {
			e := b
			kept = &e
		}
	}
	if kept == nil {
		t.Fatal("回滚没有把刚才那一版留一份")
	}
	if kept.Files != 2 {
		t.Fatalf("刚才那一版是 2 个文件，列表却记 %d", kept.Files)
	}
}

// 回滚版本过期（线上已经又变了）：报 STALE_ROLLBACK，不动手。
func TestAIDeployRollbackStaleGuard(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>v2</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	first := aiRunDeployment(aiNewDeployRec(c, "req-8").ID)
	if first.Status != aiStSucceeded {
		t.Fatal("前置发布失败")
	}
	entry := aiRollbacks.list(site.ID)[0]

	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments/x/rollback",
		strings.NewReader(`{"backup_id":"`+entry.ID+`","expected_current_deployment_id":"old-one"}`))
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiAIDeployRollback(w, asAdmin(req))

	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data, _ := body["data"].(map[string]any)
	if data["error"] != "STALE_ROLLBACK" {
		t.Fatalf("应该报 STALE_ROLLBACK，实际 %v（%s）", data["error"], w.Body.String())
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>v2</h1>" {
		t.Fatal("报过期时不该动文件")
	}
}

// 重启收尾：旧站已挪走、新站没就位，必须把旧的换回来。
func TestAIRecoverInterruptedRestoresOldRoot(t *testing.T) {
	site := aiDeployEnv(t)
	parent := filepath.Dir(site.RootPath)
	backupDir := filepath.Join(parent, aiRandDirName(aiRollbackSuffix))
	if err := os.Rename(site.RootPath, backupDir); err != nil {
		t.Fatal(err)
	}
	aiDeploys.put(AIDeployRecord{ID: "dep-x", SiteID: site.ID, Status: aiStSwitching, CreatedAt: now()})
	if err := aiWriteRecovery(aiRecovery{
		DeploymentID: "dep-x", SiteID: site.ID, Root: site.RootPath,
		StagingDir: filepath.Join(parent, "nope"), BackupDir: backupDir,
		Phase: "old_moved", CreatedAt: now(),
	}); err != nil {
		t.Fatal(err)
	}

	aiRecoverInterrupted()

	if got := aiReadIndex(t, site.RootPath); got != "<h1>old</h1>" {
		t.Fatalf("重启收尾没把旧站换回来，首页是 %q", got)
	}
	rec, _ := aiDeploys.get("dep-x")
	if rec.Status != aiStFailed || rec.RollbackStatus != "done" {
		t.Fatalf("记录没标成已恢复：%+v", rec)
	}
	if _, err := os.Stat(aiRecoveryPath()); err == nil {
		t.Fatal("收尾完还留着恢复记录")
	}
}

// 取消：等待确认的单能取消，已经换文件的不能。
func TestAIDeployCancelRules(t *testing.T) {
	site := aiDeployEnv(t)
	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Status: aiStWaitingConfirm, CreatedAt: now()}
	aiDeploys.put(rec)

	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments/"+rec.ID+"/cancel", nil)
	req.SetPathValue("id", "1")
	req.SetPathValue("deployment_id", rec.ID)
	w := httptest.NewRecorder()
	apiAIDeployCancel(w, asAdmin(req))
	got, _ := aiDeploys.get(rec.ID)
	if got.Status != aiStCancelled {
		t.Fatalf("等待确认的应该能取消，实际 %s", got.Status)
	}

	moving := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Status: aiStSwitching, CreatedAt: now()}
	aiDeploys.put(moving)
	req2 := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments/"+moving.ID+"/cancel", nil)
	req2.SetPathValue("id", "1")
	req2.SetPathValue("deployment_id", moving.ID)
	w2 := httptest.NewRecorder()
	apiAIDeployCancel(w2, asAdmin(req2))
	after, _ := aiDeploys.get(moving.ID)
	if after.Status != aiStSwitching {
		t.Fatal("正在换文件的不能取消")
	}
}

// 幂等：同一个 request_id 再来一次，返回原来那条，不新建。
func TestAIDeployIdempotentSameRequest(t *testing.T) {
	site := aiDeployEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>new</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	old := aiNewDeployRec(c, "same-req")
	old.PackageSHA256 = c.PackageSHA256
	old.BaseTreeHash = c.BaseTreeHash
	aiDeploys.put(old)

	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments",
		strings.NewReader(`{"check_id":"`+c.ID+`","request_id":"same-req"}`))
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiAIDeployCreate(w, asAdmin(req))

	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data, _ := body["data"].(map[string]any)
	if data["deployment_id"] != old.ID {
		t.Fatalf("应该返回原来那条 %s，实际 %v（%s）", old.ID, data["deployment_id"], w.Body.String())
	}
	if n := len(aiDeploys.snapshot()); n != 1 {
		t.Fatalf("不该新建记录，现在有 %d 条", n)
	}
}

// 没有待确认的单，就没人能确认；令牌更不能确认。
func TestAIDeployConfirmRequiresHumanAdmin(t *testing.T) {
	site := aiDeployEnv(t)
	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Status: aiStWaitingConfirm, CreatedAt: now()}
	aiDeploys.put(rec)

	// 令牌身份
	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments/"+rec.ID+"/confirm", nil)
	req.SetPathValue("id", "1")
	req.SetPathValue("deployment_id", rec.ID)
	req = withAPIToken(req, &APIToken{ID: 1, Level: apiLevelDeploy, SiteID: site.ID})
	w := httptest.NewRecorder()
	apiAIDeployConfirm(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data, _ := body["data"].(map[string]any)
	if data["error"] != "ADMIN_REQUIRED" {
		t.Fatalf("令牌不该能确认，实际 %v", data["error"])
	}
	got, _ := aiDeploys.get(rec.ID)
	if got.Status != aiStWaitingConfirm {
		t.Fatal("被拒后状态不该变")
	}
}

// 部署进行中，删站/改文件必须被拦住。
func TestAISiteBusyBlocksOtherWrites(t *testing.T) {
	site := aiDeployEnv(t)
	if !aiSiteTryLock(site.ID) {
		t.Fatal("锁不上")
	}
	defer aiSiteUnlock(site.ID)

	if !aiSiteIsBusy(site.ID) {
		t.Fatal("锁着却报不忙")
	}
	if _, busy := aiBusySiteOfPath(filepath.Join(site.RootPath, "index.html")); !busy {
		t.Fatal("站点里的路径应该报忙")
	}
	if _, busy := aiBusySiteOfPath(filepath.Join(filepath.Dir(site.RootPath), "别的站/x")); busy {
		t.Fatal("站外的路径不该报忙")
	}
	aiSiteUnlock(site.ID)
	if aiSiteIsBusy(site.ID) {
		t.Fatal("解锁后还报忙")
	}
}

// 太久没人确认的发布单要作废。
func TestAIExpireWaitingDeployments(t *testing.T) {
	site := aiDeployEnv(t)
	old := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Status: aiStWaitingConfirm,
		CreatedAt: time.Now().Add(-2 * time.Hour).Format("2006-01-02 15:04:05")}
	fresh := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Status: aiStWaitingConfirm, CreatedAt: now()}
	aiDeploys.put(old)
	aiDeploys.put(fresh)

	if n := aiExpireWaitingDeployments(); n != 1 {
		t.Fatalf("应该作废 1 条，实际 %d", n)
	}
	if r, _ := aiDeploys.get(old.ID); r.Status != aiStExpired {
		t.Fatalf("老单应该过期，实际 %s", r.Status)
	}
	if r, _ := aiDeploys.get(fresh.ID); r.Status != aiStWaitingConfirm {
		t.Fatal("新单不该被动")
	}
}

// 只留最近 3 个回滚版本，第 4 个的目录要被删掉。
func TestAIRollbackKeepsOnlyThree(t *testing.T) {
	site := aiDeployEnv(t)
	parent := filepath.Dir(site.RootPath)
	for i := 0; i < 5; i++ {
		dir := aiRandDirName(aiRollbackSuffix)
		full := filepath.Join(parent, dir)
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		aiRollbacks.add(aiRollbackEntry{ID: aiRandID(), SiteID: site.ID, Dir: dir,
			CreatedAt: time.Now().Add(time.Duration(i) * time.Second).Format("2006-01-02 15:04:05")})
	}
	dropped := aiRollbacks.prune(site.ID, aiKeepRollbackVersions)
	if len(dropped) != 2 {
		t.Fatalf("应该清掉 2 个，实际 %d", len(dropped))
	}
	if n := len(aiRollbacks.list(site.ID)); n != 3 {
		t.Fatalf("应该留 3 个，实际 %d", n)
	}
}

// 站点设置：HTTP 下不许开自动发布。
func TestAISettingsRejectAutoWithoutHTTPS(t *testing.T) {
	site := aiDeployEnv(t)
	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/settings",
		strings.NewReader(`{"enabled":true,"mode":"auto"}`))
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiAISettingsSet(w, asAdmin(req))

	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data, _ := body["data"].(map[string]any)
	if data["error"] != "HTTPS_REQUIRED" {
		t.Fatalf("没 HTTPS 时自动发布必须被拒，实际 %v", data["error"])
	}
	if aiSettingFor(site.ID).Mode == aiModeAuto {
		t.Fatal("被拒后不该改成 auto")
	}
}

// 整条链子走一遍：申请 → 等人确认 → 管理员点确认 → 真的换上去。
func TestAIDeployFullFlowConfirmMode(t *testing.T) {
	site := aiDeployEnv(t)
	db.AIDeploy[0].Mode = aiModeConfirm
	aiVerifyHook = func(Site, string) error { return nil }

	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>上线版</h1>"},
		{name: "css/site.css", body: "h1{color:red}"},
	})
	c := aiFakeCheck(t, site, pkg)

	// 1) 申请
	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments",
		strings.NewReader(`{"check_id":"`+c.ID+`","request_id":"flow-1"}`))
	req.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiAIDeployCreate(w, asAdmin(req))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data, _ := body["data"].(map[string]any)
	if data["status"] != aiStWaitingConfirm {
		t.Fatalf("确认模式下应该等着，实际 %v（%s）", data["status"], w.Body.String())
	}
	if data["needs_confirm"] != true {
		t.Fatal("应该提示需要确认")
	}
	depID, _ := data["deployment_id"].(string)
	// 还没换
	if aiReadIndex(t, site.RootPath) != "<h1>old</h1>" {
		t.Fatal("没确认之前不该动网站")
	}
	// 预检被这次申请用掉了，不能拿同一份预检再提一次
	again := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments",
		strings.NewReader(`{"check_id":"`+c.ID+`","request_id":"flow-2"}`))
	again.SetPathValue("id", "1")
	w2 := httptest.NewRecorder()
	apiAIDeployCreate(w2, asAdmin(again))
	var b2 map[string]any
	_ = json.Unmarshal(w2.Body.Bytes(), &b2)
	d2, _ := b2["data"].(map[string]any)
	if d2["error"] != "CHECK_EXPIRED" {
		t.Fatalf("同一份预检第二次应该报 CHECK_EXPIRED，实际 %v", d2["error"])
	}

	// 2) 管理员确认
	creq := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments/"+depID+"/confirm", nil)
	creq.SetPathValue("id", "1")
	creq.SetPathValue("deployment_id", depID)
	creq = withSession(creq, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	cw := httptest.NewRecorder()
	apiAIDeployConfirm(cw, creq)
	var cb map[string]any
	_ = json.Unmarshal(cw.Body.Bytes(), &cb)
	cd, _ := cb["data"].(map[string]any)
	if cd["status"] != aiStSucceeded {
		t.Fatalf("确认后应该发布成功，实际 %v（%s）", cd["status"], cw.Body.String())
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>上线版</h1>" {
		t.Fatalf("网站没换成新版本，实际 %q", got)
	}
	if _, err := os.Stat(filepath.Join(site.RootPath, "css/site.css")); err != nil {
		t.Fatal("样式文件没落盘")
	}
	if cd["confirmed_by"] != "admin" {
		t.Fatalf("没记下是谁确认的：%v", cd["confirmed_by"])
	}
}

// 解包区是 0700，复制出来的树也是 0700——归一之后必须是 nginx 能读的样子。
func TestAINormalizeTreeFixesInheritedMode(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "unpacked")
	if err := os.MkdirAll(filepath.Join(src, "css"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "css", "a.css"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(base, "staging")
	if err := aiCopyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	// 复制之后确实还带着 0700，这就是真机上出事的那个状态
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o700 {
		t.Fatalf("前提不成立：复制后应是 0700，实际 %o", fi.Mode().Perm())
	}
	if err := aiNormalizeTree(dst, filepath.Join(base, "missing-old-site")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dst, filepath.Join(dst, "css")} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s 应是 0755，实际 %o", p, fi.Mode().Perm())
		}
	}
	for _, p := range []string{filepath.Join(dst, "index.html"), filepath.Join(dst, "css", "a.css")} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Fatalf("%s 应是 0644，实际 %o", p, fi.Mode().Perm())
		}
	}
}

// 带回滚的老站：退回去的那版同样得能读。
func TestAIRollbackNormalizesRestoredMode(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>v2</h1>"},
		{name: "sub/x.txt", body: "y"},
	})
	c := aiFakeCheck(t, site, pkg)
	rec := aiNewDeployRec(c, "req-rb")
	if out := aiRunDeployment(rec.ID); out.Status != aiStSucceeded {
		t.Fatalf("第一次发布应成功，实际 %s / %s", out.Status, out.Message)
	}
	backs := aiRollbacks.list(site.ID)
	if len(backs) != 1 {
		t.Fatalf("应留一个回滚版本，实际 %d", len(backs))
	}
	srcDir := filepath.Join(aiSiteParent(site), backs[0].Dir)
	rb := AIDeployRecord{
		ID: aiRandID(), SiteID: site.ID, Kind: "rollback",
		Status: aiStQueued, Message: "开始换回旧版",
		BackupID: backs[0].ID, RestoreFrom: backs[0].Dir,
		PrevDeploymentID: aiDeploys.latestSucceeded(site.ID),
		CreatedAt:        now(), Files: backs[0].Files, Bytes: backs[0].Bytes,
	}
	aiDeploys.put(rb)
	if out := aiRunRollback(rb, site, srcDir); out.Status != aiStSucceeded {
		t.Fatalf("回滚应成功，实际 %s / %s / %s", out.Status, out.Error, out.Message)
	}
	if fi, err := os.Stat(site.RootPath); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o755 {
		t.Fatalf("退回来的站点根目录应是 0755，实际 %o", fi.Mode().Perm())
	}
	if aiReadIndex(t, site.RootPath) != "<h1>old</h1>" {
		t.Fatal("退回来的不是老首页")
	}
}

// 删站要连 AI 发布留下的旧版备份一起清，不然父目录里永远堆着看不见的目录。
func TestAIPurgeSiteArtifactsOnDelete(t *testing.T) {
	site := aiDeployEnv(t)
	aiVerifyHook = func(Site, string) error { return nil }
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>v2</h1>"}})
	c := aiFakeCheck(t, site, pkg)
	if out := aiRunDeployment(aiNewDeployRec(c, "req-p1").ID); out.Status != aiStSucceeded {
		t.Fatalf("发布应成功：%s / %s", out.Status, out.Message)
	}
	backs := aiRollbacks.list(site.ID)
	if len(backs) != 1 {
		t.Fatalf("应有 1 份备份，实际 %d", len(backs))
	}
	dir := filepath.Join(aiSiteParent(site), backs[0].Dir)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("备份目录应该先存在")
	}
	if n := aiPurgeSiteArtifacts(site); n != 1 {
		t.Fatalf("应清掉 1 份，实际 %d", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("备份目录没删掉")
	}
	if left := aiRollbacks.list(site.ID); len(left) != 0 {
		t.Fatalf("回滚记录没清干净，还剩 %d 条", len(left))
	}
}
