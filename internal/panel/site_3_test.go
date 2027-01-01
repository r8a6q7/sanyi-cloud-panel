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

// ===== 原 site_update_lock_test.go =====
// 改站（换端口、开 PHP、开 HTTPS、绑/解域名）以前整段占着全局写锁：
// 重写配置 + nginx -t + reload + 故意等 400ms 验真，全在锁里。
// 现在发布这一段挪到了锁外，锁里只做"复核没人动过 + 落账"。
//
// 钉法：把要 root 的外部命令换成本地替身，替身里当场试着拿全局写锁，
// 拿得到才算合格。谁把发布挪回锁里，这里立刻红。
func TestSiteUpdateDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("PUT", "/api/sites/21") {
		t.Fatal("改站应该由 handler 自己管锁（发布那 400ms 不能占着全局锁）")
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

	siteDir := filepath.Join(web, "edit1")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 21, Name: "edit1", RootPath: siteDir, Port: 8088, Status: 1}}

	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/21", strings.NewReader(`{"port":8123}`)))
	r.SetPathValue("id", "21")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	body := w.Body.String()
	if !strings.Contains(body, `"code":0`) {
		t.Fatalf("改端口没成功：%s", body)
	}
	if !lockFree {
		t.Fatal("改站期间全局写锁被占着（外部命令是在锁里跑的），改一次站又会冻住全站")
	}
	if db.Sites[0].Port != 8123 {
		t.Fatalf("台账里的端口没改：%d", db.Sites[0].Port)
	}
	conf, err := os.ReadFile(filepath.Join(nginxConfDir(), "edit1.conf"))
	if err != nil {
		t.Fatalf("配置没写：%v", err)
	}
	if !strings.Contains(string(conf), "listen 8123") {
		t.Fatalf("配置里还是老端口：\n%s", string(conf))
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "更新站点" && op.Detail == "21" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("改站没记操作日志")
	}
}

// 只改备注：一个字都不该碰 nginx（不发配置、不 reload），台账照改。
func TestSiteUpdateRemarkOnlyNeverPublishes(t *testing.T) {
	testSite(t)
	oldHook := runRootHook
	calls := 0
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		calls++
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Sites = []Site{{ID: 22, Name: "edit2", RootPath: NginxWebRoot + "/edit2", Port: 8088, Status: 1}}
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/22", strings.NewReader(`{"remark":"只改个备注"}`)))
	r.SetPathValue("id", "22")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("只改备注没成功：%s", w.Body.String())
	}
	if calls != 0 {
		t.Fatalf("只改备注却跑了 %d 次外部命令（nginx -t / reload），白卡半秒", calls)
	}
	if db.Sites[0].Remark != "只改个备注" {
		t.Fatalf("备注没存上：%q", db.Sites[0].Remark)
	}
}

// 发布那半秒里，别人把这个站改了一遍：这次改动必须不落账，
// 而且要如实告诉用户"刚才在别处被改过"，不能闷头盖掉别人的改动。
func TestSiteUpdateConflictKeepsOtherWritersChange(t *testing.T) {
	testSite(t)
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	oldHook := runRootHook
	done := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 第一次外部命令时，模拟"另一个窗口刚把备注改了"
		if !done {
			done = true
			s := db.Sites[0]
			s.Remark = "别处改的"
			db.Sites[0] = s
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Sites = []Site{{ID: 23, Name: "edit3", RootPath: NginxWebRoot + "/edit3", Port: 8088, Status: 1}}
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/23", strings.NewReader(`{"port":8124,"remark":"我这次改的"}`)))
	r.SetPathValue("id", "23")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	body := w.Body.String()
	if !strings.Contains(body, `"code":1110`) {
		t.Fatalf("撞车应当回状态冲突（1110），实际：%s", body)
	}
	if !strings.Contains(body, "刚才在别处被改过") {
		t.Fatalf("没说清为什么没生效：%s", body)
	}
	// 别人的改动不能被盖掉，我这次也不能落
	if db.Sites[0].Remark != "别处改的" {
		t.Fatalf("别人的改动被覆盖了：%q", db.Sites[0].Remark)
	}
	if db.Sites[0].Port != 8088 {
		t.Fatalf("撞车却把我的端口改进去了：%d", db.Sites[0].Port)
	}
	for _, op := range db.Ops {
		if op.Action == "更新站点" {
			t.Fatalf("没落账却记了一条更新日志：%+v", op)
		}
	}
}

// 发布那半秒里这个站被删了：不能凭空改出一个站来，如实回话。
func TestSiteUpdateOnDeletedSite(t *testing.T) {
	testSite(t)
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		db.Sites = nil
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	db.Sites = []Site{{ID: 24, Name: "edit4", RootPath: NginxWebRoot + "/edit4", Port: 8088, Status: 1}}
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/24", strings.NewReader(`{"remark":"x"}`)))
	r.SetPathValue("id", "24")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)

	// 只改备注不发布，这半秒根本不存在，改动照常落账；
	// 换成要发布的动作才会撞上"站没了"。
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("只改备注不该失败：%s", w.Body.String())
	}
}

// ===== 原 site_toggle_lock_test.go =====
func toggleReq(id string, role string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/sites/"+id+"/toggle", nil)
	req.SetPathValue("id", id)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req = withAdminSession(req)
	w := httptest.NewRecorder()
	apiSitesToggle(w, req)
	return w
}

// 停用：摘配置期间全局写锁必须是空的，状态位要真落到台账里。
func TestSiteToggleDisableDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/sites/9/toggle") {
		t.Fatal("站点启停应该由 handler 自己管锁（摘配置那半秒不能占着全局锁）")
	}
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	dir := filepath.Join(web, "togg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 9, Name: "togg", RootPath: dir, Port: 8089, Status: 1}}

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

	w := toggleReq("9", "admin")
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("停用没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("摘配置期间全局写锁被占着，停一个站又会冻住全站")
	}
	if db.Sites[0].Status != 0 {
		t.Fatalf("台账状态没改成停用：%d", db.Sites[0].Status)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "启停站点" && strings.Contains(op.Detail, "停用") {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("改状态却没记操作日志")
	}
}

// 启用：发布期间锁必须是空的，状态位回到 1。
func TestSiteToggleEnableDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	dir := filepath.Join(web, "toge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 10, Name: "toge", RootPath: dir, Port: 8090, Status: 0}}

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

	w := toggleReq("10", "admin")
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("启用没成功：%s", w.Body.String())
	}
	if !lockFree {
		t.Fatal("发布期间全局写锁被占着，启用一个站又会冻住全站")
	}
	if db.Sites[0].Status != 1 {
		t.Fatalf("台账状态没改成启用：%d", db.Sites[0].Status)
	}
}

// 动 nginx 这半秒里站被别处改过：不硬改状态，如实说，并按台账现状重发配置。
func TestSiteToggleKeepsLedgerWhenChanged(t *testing.T) {
	web := testSite(t)
	oldDemo := DemoMode
	DemoMode = false
	t.Cleanup(func() { DemoMode = oldDemo })

	dir := filepath.Join(web, "togc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 11, Name: "togc", RootPath: dir, Port: 8091, Status: 1}}

	oldHook := runRootHook
	moved := false
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		// 替身里模拟"另一个请求正好在摘配置这半秒里改了同一个站"。
		// 用 TryLock：末尾复位兜底页那段是本协程自己拿着读锁，不能再抢写锁。
		if !moved && storeMu.TryLock() {
			db.Sites[0].Remark = "别处改过"
			moved = true
			storeMu.Unlock()
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	w := toggleReq("11", "admin")
	if !strings.Contains(w.Body.String(), `"code":1110`) {
		t.Fatalf("台账在这半秒被改过，应当回 1110，实际：%s", w.Body.String())
	}
	if db.Sites[0].Status != 1 {
		t.Fatalf("台账被硬改了：状态 %d", db.Sites[0].Status)
	}
	if db.Sites[0].Remark != "别处改过" {
		t.Fatalf("别处改的字段被覆盖了：%+v", db.Sites[0])
	}
	for _, op := range db.Ops {
		if op.Action == "启停站点" {
			t.Fatal("没改成就记了一条启停日志")
		}
	}
}

// 不存在的站：如实说，不写台账。
func TestSiteToggleMissingSite(t *testing.T) {
	testSite(t)
	w := toggleReq("404", "admin")
	if !strings.Contains(w.Body.String(), "站点不存在") {
		t.Fatalf("停用不存在的站回话不对：%s", w.Body.String())
	}
}

// ===== 原 site_orphan_dirs_test.go =====
func setupOrphanDirs(t *testing.T) {
	t.Helper()
	withTestStore(t)
	// NginxWebRoot 已经被 withTestStore 指到临时目录
	mk := func(p string, files ...string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(p, f), []byte("0123456789"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk(filepath.Join(NginxWebRoot, "keepme"), "index.html")
	mk(filepath.Join(NginxWebRoot, "stray"), "a.txt", "b.txt")
	mk(filepath.Join(NginxWebRoot, ".sanyi-expired"), "x.conf")
	if err := os.WriteFile(filepath.Join(NginxWebRoot, "loose.zip"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 1, Name: "keepme", Domain: "keep.example", Status: 1}}
	db.Apps = nil
}

func TestFindOrphanSiteDirs(t *testing.T) {
	setupOrphanDirs(t)
	items := findOrphanSiteDirs(orphanKnownPaths())

	got := map[string]orphanDir{}
	for _, it := range items {
		got[it.Name] = it
	}
	if _, ok := got["keepme"]; ok {
		t.Fatalf("台账里的站点目录被当成孤儿了，一键清理会把正在用的站删掉")
	}
	if _, ok := got[".sanyi-expired"]; ok {
		t.Fatalf("面板自己的 .sanyi-* 目录被当成孤儿了")
	}
	stray, ok := got["stray"]
	if !ok {
		t.Fatalf("台账里没有的目录必须列出来，实际：%v", items)
	}
	if stray.Size != 20 || stray.Entries < 3 {
		t.Fatalf("大小/条目数算错了：size=%d entries=%d（两个 10 字节文件 + 目录本身）", stray.Size, stray.Entries)
	}
	if f, ok := got["loose.zip"]; !ok || f.IsDir {
		t.Fatalf("网站目录下散落的文件也该列出来，并标成不是目录：%+v", f)
	}
	// 占得多的排前面
	if len(items) > 1 && items[0].Size < items[len(items)-1].Size {
		t.Fatalf("该按占用从大到小排")
	}
}

// 站点根被挪到别处（RootPath 写了别的路径）时，wwwroot 下那个同名目录就没人管了，
// 必须算孤儿——不然它永远清不掉。
func TestOrphanDirsHonorCustomRootPath(t *testing.T) {
	setupOrphanDirs(t)
	elsewhere := t.TempDir()
	db.Sites = []Site{{ID: 1, Name: "keepme", Domain: "keep.example", Status: 1, RootPath: elsewhere}}

	items := findOrphanSiteDirs(orphanKnownPaths())
	found := false
	for _, it := range items {
		if it.Name == "keepme" {
			found = true
		}
	}
	if !found {
		t.Fatalf("站点根搬到别处以后，wwwroot 下那个同名目录已经没人用了，该列出来")
	}
}

func TestPurgeOrphanSiteDirs(t *testing.T) {
	setupOrphanDirs(t)
	req := httptest.NewRequest(http.MethodPost, "/api/sites/orphans/dirs/purge", nil)
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	apiSiteOrphanDirsPurge(w, r)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("该清干净，实际 code=%v msg=%v", resp["code"], resp["msg"])
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "stray")); !os.IsNotExist(err) {
		t.Fatalf("孤儿目录没删掉")
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "loose.zip")); !os.IsNotExist(err) {
		t.Fatalf("孤立的散文件没删掉")
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "keepme", "index.html")); err != nil {
		t.Fatalf("台账里的站点文件被误删了：%v", err)
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, ".sanyi-expired", "x.conf")); err != nil {
		t.Fatalf("面板自己的目录被误删了：%v", err)
	}
}

// 删之前再确认一次台账：锁外那几秒里刚好建了同名站，就不能删。
func TestPurgeSkipWhenSiteAppearsMeanwhile(t *testing.T) {
	setupOrphanDirs(t)
	// 模拟"就在点清理的这几秒里，有人建了个叫 stray 的站"
	db.Sites = append(db.Sites, Site{ID: 2, Name: "stray", Domain: "stray.example", Status: 1})

	req := httptest.NewRequest(http.MethodPost, "/api/sites/orphans/dirs/purge", nil)
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiSiteOrphanDirsPurge(w, r)

	if _, err := os.Stat(filepath.Join(NginxWebRoot, "stray", "a.txt")); err != nil {
		t.Fatalf("这个目录刚被登记成站点，不该删：%v", err)
	}
}

// ===== 原 site_dir_repair_test.go =====
func TestSiteDirMissing(t *testing.T) {
	web := testSite(t)
	made := filepath.Join(web, "hasshell")
	if err := os.MkdirAll(made, 0o755); err != nil {
		t.Fatal(err)
	}
	if siteDirMissing(Site{Name: "hasshell", RootPath: made}) {
		t.Fatal("目录在的站被标成目录缺失")
	}
	if !siteDirMissing(Site{Name: "ghost", RootPath: filepath.Join(web, "nope")}) {
		t.Fatal("目录不在的站没被标出来")
	}
	if !siteDirMissing(Site{Name: "noinput", RootPath: ""}) {
		t.Fatal("根目录都没填的站也应该算问题站")
	}
	db.Sites = []Site{
		{ID: 1, Name: "hasshell", RootPath: made},
		{ID: 2, Name: "ghost", RootPath: filepath.Join(web, "nope")},
	}
	got := missingDirSites()
	if len(got) != 1 || got[0].Name != "ghost" {
		t.Fatalf("缺失清单不对：%+v", got)
	}
}

func repairReq(id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/sites/"+id+"/repair-dir", nil)
	req.SetPathValue("id", id)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req = withAdminSession(req)
	w := httptest.NewRecorder()
	apiSiteRepairDir(w, req)
	return w
}

// 补目录只建壳：目录不在就建出来、记一笔；目录在就一个文件都不动。
func TestRepairDirBuildsShellOnly(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/sites/7/repair-dir") {
		t.Fatal("补目录要读台账、还要跟建站排队，锁应该自己管")
	}
	oldOwn := repairDirOwn
	repairDirOwn = func(site Site, root string) error { return nil }
	t.Cleanup(func() { repairDirOwn = oldOwn })

	root := filepath.Join(web, "shellme")
	db.Sites = []Site{{ID: 7, Name: "shellme", RootPath: root, Port: 8097, Status: 1}}
	db.Ops = nil

	w := repairReq("7")
	if !strings.Contains(w.Body.String(), `"repaired":true`) {
		t.Fatalf("没补成：%s", w.Body.String())
	}
	if !dirExists(root) {
		t.Fatal("说补好了，目录却不在")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatalf("补出来的是空壳，不该有任何文件：%d 个", len(entries))
	}
	logged := false
	for _, op := range db.Ops {
		if op.Action == "补站点目录" && strings.Contains(op.Detail, "shellme") {
			logged = true
		}
	}
	if !logged {
		t.Fatal("补了目录却没记操作日志")
	}

	// 再来一次：目录已经在，直接说不用修，别去动它。
	// 先往里面放个文件，确认不会被清掉。
	keep := filepath.Join(root, "index.html")
	if err := os.WriteFile(keep, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	w = repairReq("7")
	if !strings.Contains(w.Body.String(), `"repaired":false`) {
		t.Fatalf("目录在的时候应该直接说不用修：%s", w.Body.String())
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "hello" {
		t.Fatalf("已有文件被动了：%v %q", err, b)
	}
}

func TestRepairDirRefusesNoRoot(t *testing.T) {
	testSite(t)
	db.Sites = []Site{{ID: 8, Name: "noroot", Port: 8098, Status: 1}}
	w := repairReq("8")
	if !strings.Contains(w.Body.String(), "没记根目录") {
		t.Fatalf("根目录没填就建目录会建到奇怪的地方，应当拒绝：%s", w.Body.String())
	}
}

// 体检不能把"目录不在"说成"根目录是空的"——用户照着传文件也对不上。
func TestHealthFilesSaysDirMissing(t *testing.T) {
	web := testSite(t)
	it := healthFiles(filepath.Join(web, "gone"))
	if it.Status != healthBad {
		t.Fatalf("目录不在应当是红：%+v", it)
	}
	if !strings.Contains(it.Detail, "已经不在了") {
		t.Fatalf("说反了，用户会以为是空目录：%q", it.Detail)
	}
	if !strings.Contains(it.Fix, "补一个空目录") {
		t.Fatalf("要给出补目录这条路：%q", it.Fix)
	}
}

// ===== 原 site_cert_brief_test.go =====
func TestSiteCertBriefStates(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			cp := filepath.Join(dir, "fullchain.pem")
			kp := filepath.Join(dir, "key.pem")
			for _, p := range []string{cp, kp} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			db.Certs = nil // 先当台账是空的

			// 1. 没绑域名：不该说"没加锁"，该说"没域名"——让人先去绑域名
			if st, tx := siteCertBrief(""); st != "nohost" || !strings.Contains(tx, "域名") {
				t.Fatalf("空域名应该是 nohost/没域名，实际 %q/%q", st, tx)
			}
			if st, _ := siteCertBrief("   "); st != "nohost" {
				t.Fatalf("空白域名也该当没域名，实际 %q", st)
			}

			// 2. 有域名、台账里没有：没有
			if st, tx := siteCertBrief("nocert.test"); st != "none" {
				t.Fatalf("没证书应该是 none，实际 %q/%q", st, tx)
			}

			// 3. 台账有、文件在、离到期还远：有效
			db.Certs = []SSLCert{{
				ID: 1, Domain: "ok.test", CertPath: cp, KeyPath: kp,
				ValidTo: time.Now().AddDate(0, 2, 0).Format("2006-01-02 15:04:05"),
			}}
			if st, tx := siteCertBrief("ok.test"); st != "ok" || !strings.HasPrefix(tx, "有效至") {
				t.Fatalf("长期有效应该是 ok/有效至…，实际 %q/%q", st, tx)
			}

			// 4. 十天内到期：要提前提醒，别等过期才亮红
			db.Certs[0].ValidTo = time.Now().Add(5*24*time.Hour + 2*time.Hour).Format("2006-01-02 15:04:05")
			if st, tx := siteCertBrief("ok.test"); st != "soon" || !strings.Contains(tx, "5") {
				t.Fatalf("快到期应该是 soon/还剩 5 天，实际 %q/%q", st, tx)
			}

			// 5. 到期时间按本机时区算：离到期 3 小时，不能被 UTC 差出 8 小时算成"已过期"
			db.Certs[0].ValidTo = time.Now().Add(3 * time.Hour).Format("2006-01-02 15:04:05")
			if st, _ := siteCertBrief("ok.test"); st != "soon" {
				t.Fatalf("还剩 3 小时应该算 soon，实际 %q", st)
			}

			// 6. 真的过期了
			db.Certs[0].ValidTo = time.Now().Add(-time.Hour).Format("2006-01-02 15:04:05")
			if st, tx := siteCertBrief("ok.test"); st != "expired" || !strings.Contains(tx, "过期") {
				t.Fatalf("过期应该是 expired/已过期，实际 %q/%q", st, tx)
			}

			// 7. 台账写着有、证书文件被删了：不能显示成绿的——
			//    配置里引着不存在的证书，nginx 起不来，站是打不开的
			if err := os.Remove(cp); err != nil {
				t.Fatal(err)
			}
			if st, _ := siteCertBrief("ok.test"); st != "none" {
				t.Fatalf("证书文件没了就该回到 none，实际 %q", st)
			}
		})
	})
}

// 一张证书管主域名 + www 时，列表里两个站（或者同一个站的 www 写法）
// 都该认出这张证书，不能只认"名字一模一样"的那条台账。
func TestSiteCertBriefCoversWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			cp := filepath.Join(dir, "c.pem")
			kp := filepath.Join(dir, "k.pem")
			for _, p := range []string{cp, kp} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			db.Certs = []SSLCert{{
				ID: 2, Domain: "pair.test", Domains: []string{"pair.test", "www.pair.test"},
				CertPath: cp, KeyPath: kp,
				ValidTo: time.Now().AddDate(0, 3, 0).Format("2006-01-02 15:04:05"),
			}}
			if st, _ := siteCertBrief("www.pair.test"); st != "ok" {
				t.Fatalf("证书覆盖 www 时也该认，实际 %q", st)
			}
		})
	})
}

// ===== 原 site_update_rollback_test.go =====
// 只改备注、只改归属这种台账字段，不该去碰 nginx。
// 以前是全量重发一遍配置：nginx 那边一时出错（端口被占、证书文件没了），
// 用户改个备注也会收到一堆看不懂的报错，备注还存不进去。
func TestSiteUpdateRemarkOnlySkipsNginx(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "web1")
		s.Port = 80
		s.Remark = "老备注"
		db.Sites = []Site{s}

		calls := 0
		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			calls++
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"remark":"新备注"}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("只改备注就失败了：%s", w.Body.String())
		}
		if db.Sites[0].Remark != "新备注" {
			t.Fatalf("备注没写进去：%q", db.Sites[0].Remark)
		}
		if calls != 0 {
			t.Fatalf("只改备注却调了 %d 次系统命令，不该碰 nginx", calls)
		}
	})
}

// 改端口前就要拦：面板自己占着的端口当场上报，而且台账里不能留下新端口。
// 以前是先写内存、再发布、失败直接返回，内存里已经是新端口了，
// 页面显示 8888、nginx 里还是老的 8083，两边对不上。
func TestSiteUpdatePortBlockedKeepsLedger(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "web1")
		s.Port = 80
		db.Sites = []Site{s}

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		body := `{"port":` + itoa(Port) + `}`
		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":1`) {
			t.Fatalf("用面板自己的端口竟然没拦住：%s", w.Body.String())
		}
		if db.Sites[0].Port != 80 {
			t.Fatalf("被拦住后台账还是被改了：%d", db.Sites[0].Port)
		}
	})
}

// 端口合法但发布失败：内存里的端口必须退回原值，不然页面和现实彻底脱节。
func TestSiteUpdatePublishFailRollsBack(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "web1")
		s.Port = 80
		db.Sites = []Site{s}

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "permission denied", 1, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"port":8085}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":1`) {
			t.Fatalf("发布失败却报成功：%s", w.Body.String())
		}
		if db.Sites[0].Port != 80 {
			t.Fatalf("发布失败后台账留着新端口 %d，页面会和 nginx 对不上", db.Sites[0].Port)
		}
	})
}

// ===== 原 site_paste_test.go =====
// 整页粘进来要原样写，不能再套一层壳——套了就成"页面里又套了个页面"，
// 豆包/AI 生成的那种整页 HTML 都会带 <!doctype html>，走的就是这条。
func TestWrapPastedHTMLKeepsFullPage(t *testing.T) {
	full := "<!doctype html>\n<html><body><h1>你好</h1></body></html>"
	if got := wrapPastedHTML(full); got != full {
		t.Fatalf("整页被改动了：%q", got)
	}
	upper := "<HTML><body>Hi</body></HTML>"
	if got := wrapPastedHTML(upper); got != upper {
		t.Fatalf("大写 <HTML> 被当成片段套壳了：%q", got)
	}
}

// 只粘中间一段内容时，要补上 charset 和手机适配，否则中文乱码、手机上缩成一条。
func TestWrapPastedHTMLWrapsFragment(t *testing.T) {
	got := wrapPastedHTML("<p>只有一段</p>")
	for _, want := range []string{"<!doctype html>", `<meta charset="utf-8">`, "<p>只有一段</p>", "viewport"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺 %q：%s", want, got)
		}
	}
}

// 面板的约定：表单不对也回 200，靠 body 里的 code=1 告诉前端"这事儿没成"。
// 所以这里断言的是内容，不是 HTTP 状态码。
func assertBizFail(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	body := rec.Body.String()
	if !strings.Contains(body, `"code":1`) {
		t.Fatalf("居然当成成功了：%s", body)
	}
	if !strings.Contains(body, want) {
		t.Fatalf("提示不对，想看到 %q，实际：%s", want, body)
	}
}

func postPaste(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/sites/paste", apiSitesPaste)
	rec := httptest.NewRecorder()
	storeGuard(mux).ServeHTTP(rec, testReq("POST", "/api/sites/paste", body))
	return rec
}

// 空内容必须当场拦住：放过去就是个空白站，用户还以为建成了。
func TestPasteSiteRejectsEmpty(t *testing.T) {
	withTestDB(t, func() {
		rec := postPaste(t, `{"name":"p1","html":"   "}`)
		assertBizFail(t, rec, "还没粘内容")
	})
}

// 超过 5MB 要拦住，并且告诉他大在哪、该怎么办。
func TestPasteSiteRejectsTooLarge(t *testing.T) {
	withTestDB(t, func() {
		huge := strings.Repeat("a", maxPasteHTML+10)
		rec := postPaste(t, `{"name":"p2","html":"`+huge+`"}`)
		assertBizFail(t, rec, "超过上限")
	})
}

// 名字这类校验必须在动 nginx 之前拦住：测试机上没有 nginx 权限，
// 这条能过就说明"表单不对"是在建站之前就挡下了（真机才不会卡在半路）。
func TestPasteSiteRejectsBadNameBeforeTouchingNginx(t *testing.T) {
	withTestDB(t, func() {
		rec := postPaste(t, `{"name":"","html":"<p>hi</p>"}`)
		assertBizFail(t, rec, "站点名称不能为空")
		if len(db.Sites) != 0 {
			t.Fatalf("校验没拦住，台账里被塞了 %d 个站", len(db.Sites))
		}
	})
}

// 已经用过的站名要拒绝，别让两个站抢同一个目录和同一份配置。
func TestPasteSiteRejectsDuplicateName(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{ID: 1, Name: "taken", Status: 1}}
		rec := postPaste(t, `{"name":"taken","html":"<p>hi</p>"}`)
		assertBizFail(t, rec, "已经用过")
	})
}

// ===== 原 site_files_missing_test.go =====
func TestFilesListSaysDirMissing(t *testing.T) {
	withTestDB(t, func() {
		_, a, _ := scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		// 目录整个没了（搬机器只搬了台账、被人手删过）
		if err := os.RemoveAll(a.RootPath); err != nil {
			t.Fatal(err)
		}
		got := listAs(t, site, "/api/files?path=")
		if got.Code == 0 {
			t.Fatalf("目录都不在了还回空目录，用户会以为文件被自己弄丢了：%+v", got.Data.Entries)
		}
		r := reqAs(t, site)
		r.URL, _ = r.URL.Parse("/api/files?path=")
		w := httptest.NewRecorder()
		apiFilesList(w, r)
		body := w.Body.String()
		if !strings.Contains(body, "找不到了") || !strings.Contains(body, "补一个空目录") {
			t.Fatalf("要说清目录不在、并指回补目录那条路：%s", body)
		}
	})
}

func TestFilesListSaysSubDirMissing(t *testing.T) {
	withTestDB(t, func() {
		_, _, _ = scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		// 站根在，只是某个子目录没了：说"这个目录不在了"，别把人指去补整个站
		r := reqAs(t, site)
		r.URL, _ = r.URL.Parse("/api/files?path=gone/sub")
		w := httptest.NewRecorder()
		apiFilesList(w, r)
		body := w.Body.String()
		if !strings.Contains(body, "这个目录不在了") {
			t.Fatalf("子目录不在要单独说一句：%s", body)
		}
		if strings.Contains(body, "补一个空目录") {
			t.Fatalf("子目录不在不该让人去补整站根目录：%s", body)
		}
	})
}

// ===== 原 site_cert_state_test.go =====
// parseNginxTLSBlocks 是"加密锁那一格"的地基：切错了，列表就会瞎报。
func TestParseNginxTLSBlocks(t *testing.T) {
	out := strings.Join([]string{
		"# configuration file /etc/nginx/nginx.conf:",
		"http {",
		"    # configuration file /etc/nginx/conf.d/demo1-tls.conf:",
		"    server {",
		"        listen 80;",
		"        server_name _;",
		"        root /www/wwwroot/demo1;",
		"    }",
		"    server {",
		"        listen 443 ssl;",
		"        server_name demo1.com www.demo1.com;",
		"        root /www/wwwroot/demo1;",
		"        ssl_certificate /var/lib/sanyi-panel/ssl/demo/fullchain.pem;",
		"        ssl_certificate_key /var/lib/sanyi-panel/ssl/demo/privkey.pem;",
		"        location / {",
		"            try_files $uri $uri/ =404;",
		"        }",
		"    }",
		"}",
	}, "\n")

	blocks := parseNginxTLSBlocks(out)
	if len(blocks) != 2 {
		t.Fatalf("应该切出 2 个 server 块，实际 %d：%+v", len(blocks), blocks)
	}
	plain, tls := blocks[0], blocks[1]
	if plain.has443 || plain.cert != "" {
		t.Fatalf("80 那个块不该有 443/证书：%+v", plain)
	}
	if plain.root != "/www/wwwroot/demo1" {
		t.Fatalf("根目录没认出来：%q", plain.root)
	}
	if !tls.has443 {
		t.Fatalf("443 没认出来：%+v", tls)
	}
	if tls.cert != "/var/lib/sanyi-panel/ssl/demo/fullchain.pem" {
		t.Fatalf("证书路径没认出来：%q", tls.cert)
	}
	if len(tls.names) != 2 || tls.names[0] != "demo1.com" || tls.names[1] != "www.demo1.com" {
		t.Fatalf("server_name 没切干净：%v", tls.names)
	}
	if tls.file != "demo1-tls.conf" {
		t.Fatalf("来源文件名不对：%q", tls.file)
	}
}

// 配置里没写 443 的站，不能被当成有证书。
func TestParseNginxTLSBlocksNoTLS(t *testing.T) {
	out := "# configuration file /etc/nginx/conf.d/sanyi-a.conf:\nserver {\n    listen 80;\n    server_name a.com;\n}\n"
	blocks := parseNginxTLSBlocks(out)
	if len(blocks) != 1 || blocks[0].has443 {
		t.Fatalf("不该识别出 443：%+v", blocks)
	}
}
