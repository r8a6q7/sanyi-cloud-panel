package panel

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 backup_mirror_test.go =====
func TestCleanAbsDir(t *testing.T) {
	good := []string{"/mnt/usb/backup", "/root/sanyi-backup", "/data/a_b-1", "/"}
	bad := []string{
		"", "mnt/usb", "relative/dir", "/mnt/usb backup", "/data/../etc",
		"/data/a:b", "/data/`id`", "/data/$(id)", "/data/a;rm", "/data/a|b",
	}
	for _, p := range good {
		if !cleanAbsDir(p) {
			t.Errorf("这个路径应当放行：%q", p)
		}
	}
	for _, p := range bad {
		if cleanAbsDir(p) {
			t.Errorf("这个路径应当拦住：%q", p)
		}
	}
}

func TestMirrorCfgValidate(t *testing.T) {
	ok := mirrorCfg{Mode: mirrorModeSSH, Host: "203.0.113.10", User: "root", Port: 22, RemoteDir: "/root/bk"}
	if msg := ok.validate(); msg != "" {
		t.Fatalf("正常的配置不该报错：%s", msg)
	}
	ok.Host = "backup.example.com"
	if msg := ok.validate(); msg != "" {
		t.Fatalf("域名应当放行：%s", msg)
	}

	cases := []struct {
		name string
		c    mirrorCfg
	}{
		{"地址带了协议头", mirrorCfg{Mode: mirrorModeSSH, Host: "http://1.2.3.4", User: "root", Port: 22, RemoteDir: "/root/bk"}},
		{"用户名带大写", mirrorCfg{Mode: mirrorModeSSH, Host: "1.2.3.4", User: "Root", Port: 22, RemoteDir: "/root/bk"}},
		{"端口越界", mirrorCfg{Mode: mirrorModeSSH, Host: "1.2.3.4", User: "root", Port: 70000, RemoteDir: "/root/bk"}},
		{"远端目录不是绝对路径", mirrorCfg{Mode: mirrorModeSSH, Host: "1.2.3.4", User: "root", Port: 22, RemoteDir: "bk"}},
		{"目录带了空格", mirrorCfg{Mode: mirrorModeDir, Dir: "/mnt/my disk"}},
		{"模式不认识", mirrorCfg{Mode: "ftp"}},
	}
	for _, c := range cases {
		if msg := c.c.validate(); msg == "" {
			t.Errorf("%s：应当拦住，结果放行了", c.name)
		}
	}

	if msg := (mirrorCfg{Mode: mirrorModeOff}).validate(); msg != "" {
		t.Errorf("关掉的时候不该报错：%s", msg)
	}
}

// 密钥只生成一次：用户贴过公钥之后，面板重启、再保存配置都不能换钥匙。
func TestMirrorKeyIsReused(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	pub1, err := ensureMirrorKey()
	if err != nil {
		t.Fatalf("生成密钥失败：%v", err)
	}
	if !strings.HasPrefix(pub1, "ssh-ed25519 ") {
		t.Fatalf("公钥格式不对：%s", pub1)
	}
	st, err := os.Stat(mirrorKeyPath())
	if err != nil {
		t.Fatalf("私钥没落盘：%v", err)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Fatalf("私钥权限应当是 0600，实际 %o", mode)
	}
	pub2, err := ensureMirrorKey()
	if err != nil {
		t.Fatalf("第二次读密钥失败：%v", err)
	}
	if pub1 != pub2 {
		t.Fatal("两次拿到的公钥不一样，用户贴过的钥匙会失效")
	}
}

// 私钥文件坏了要能自愈：留一份坏的做证据，然后生成新的。
func TestMirrorKeyRegeneratesWhenBroken(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	if err := os.MkdirAll(filepath.Dir(mirrorKeyPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mirrorKeyPath(), []byte("这不是密钥"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, err := ensureMirrorKey()
	if err != nil {
		t.Fatalf("坏文件应当重生成而不是报错：%v", err)
	}
	if !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("重生出来的公钥不对：%s", pub)
	}
	bad, _ := filepath.Glob(mirrorKeyPath() + ".bad-*")
	if len(bad) != 1 {
		t.Fatalf("坏掉的私钥应当留一份做证据，实际 %d 个", len(bad))
	}
}

// 复制到另一个目录，并且只留最近几份。
func TestMirrorPushDirCopiesAndPrunes(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup-20260101-120000.tar.gz")
	if err := os.WriteFile(src, []byte("内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "usb")
	cfg := mirrorCfg{Mode: mirrorModeDir, Dir: dst, Keep: 2}

	// 先放两份更早的，再加一份"别人的文件"，验证只清我们的
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"backup-20251201-000000.tar.gz", "backup-20251215-000000.tar.gz", "别人的东西.txt"} {
		if err := os.WriteFile(filepath.Join(dst, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := mirrorPushDir(cfg, src); err != nil {
		t.Fatalf("推送失败：%v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dst, "backup-20260101-120000.tar.gz"))
	if string(got) != "内容" {
		t.Fatalf("目标文件内容不对：%q", got)
	}
	ents, _ := os.ReadDir(dst)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	joined := strings.Join(names, ",")
	if strings.Contains(joined, "backup-20251201") {
		t.Fatalf("最旧的那份应当被清掉，实际还在：%s", joined)
	}
	if !strings.Contains(joined, "backup-20251215") || !strings.Contains(joined, "backup-20260101") {
		t.Fatalf("最近两份应当留着，实际：%s", joined)
	}
	if !strings.Contains(joined, "别人的东西.txt") {
		t.Fatalf("不是我们的文件不能删：%s", joined)
	}
	// 临时名不能留在目标目录里
	if strings.Contains(joined, ".part") {
		t.Fatalf("传完还留着 .part 文件：%s", joined)
	}
}

// 目标目录不存在要自己建出来（U 盘上第一次用）。
func TestMirrorPushDirCreatesTarget(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup-20260101-120000.tar.gz")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "a", "b", "c")
	if err := mirrorPushDir(mirrorCfg{Mode: mirrorModeDir, Dir: dst, Keep: 7}, src); err != nil {
		t.Fatalf("应当自动建目录：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, filepath.Base(src))); err != nil {
		t.Fatalf("文件没到目标目录：%v", err)
	}
}

// scp 的端口是大写 -P，ssh 是小写 -p。
// 写错的时候 scp 会把端口数字当成源文件，报 `stat local "22"`——看着像文件丢了，
// 其实是参数放错位置。这条用例就是钉住它别被"统一大小写"改回去。
func TestMirrorSSHArgsPortFlag(t *testing.T) {
	cfg := mirrorCfg{Port: 2222}

	sshArgs := mirrorSSHArgs(cfg, "-p", "root@host", "echo hi")
	if !hasFlagValue(sshArgs, "-p", "2222") {
		t.Fatalf("ssh 应当用小写 -p 带端口：%v", sshArgs)
	}

	scpArgs := mirrorSSHArgs(cfg, "-P", "-C", "/tmp/a.tar.gz", "root@host:/d/")
	if !hasFlagValue(scpArgs, "-P", "2222") {
		t.Fatalf("scp 应当用大写 -P 带端口：%v", scpArgs)
	}
	for _, a := range scpArgs {
		if a == "-p" {
			t.Fatalf("scp 里出现小写 -p（那是保留时间戳），端口会被当成文件：%v", scpArgs)
		}
	}
}

func hasFlagValue(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return true
		}
	}
	return false
}

// 报错翻译：常见几种原地告诉用户怎么办，翻不出来就老实返回空，别硬编原因。
func TestMirrorHint(t *testing.T) {
	cases := []struct {
		raw  string
		want string // 空表示"这条不该硬翻"
	}{
		{"root@host: Permission denied (publickey).", "公钥"},
		{"ssh: connect to host 1.2.3.4 port 22: Connection refused", "端口"},
		{"ssh: connect to host 1.2.3.4 port 22: Connection timed out", "网络不通"},
		{"kex_exchange_identification: Connection closed by remote host", "掐了"},
		{"Host key verification failed.", "指纹"},
		{"No space left on device", "磁盘满了"},
		{"scp: stat local \"22\": No such file or directory", ""},
	}
	for _, c := range cases {
		got := mirrorHint(c.raw)
		if c.want == "" {
			if got != "" {
				t.Errorf("%q 不该硬翻，却给了 %q", c.raw, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%q 翻出来是 %q，应当包含 %q", c.raw, got, c.want)
		}
	}
}

// 没开异地备份时，这一步必须立刻返回、一个字都不多说，也不能碰任何文件。
func TestMirrorPushWithinOffIsNoop(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}}
	defer func() { db = old }()

	if msg := mirrorPushWithin(filepath.Join(t.TempDir(), "backup-x.tar.gz")); msg != "" {
		t.Fatalf("没开的时候不该有话说，却返回 %q", msg)
	}
}

// 开了但目标目录建不出来：要如实返回一句原因，不能装作成功。
func TestMirrorPushWithinReportsFailure(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{
		"mirror_mode": "dir",
		"mirror_dir":  "/proc/definitely-not-writable/x",
		"mirror_keep": "3",
	}}
	defer func() { db = old }()

	src := filepath.Join(t.TempDir(), "backup-20260101-000000.tar.gz")
	if err := os.WriteFile(src, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	msg := mirrorPushWithin(src)
	if msg == "" {
		t.Fatal("目标写不进去，应当返回一句原因")
	}
	if !strings.Contains(msg, "没送成") {
		t.Fatalf("话术不对：%q", msg)
	}
}

// ===== 原 backup_scope_test.go 的文件头注释 =====
// 备份范围解析的测试。重点不是「能备份」，是「选了站就得把它的命根子一起带上」，
// 以及「一个都没选的时候别悄悄备份成空包」。

// ===== 原 backup_scope_test.go =====
func TestParseBackupPlanAllByDefault(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{mkSite(1, 0, "a"), mkSite(2, 0, "b")}
		db.Dbs = []Database{{Name: "adb", SiteName: "a"}}
		db.Crons = []CronJob{{ID: 1, Command: "/www/wwwroot/a/run.sh"}}

		p, msg := parseBackupPlan(map[string]any{})
		if p == nil {
			t.Fatalf("空选择应当是全量，却报错：%s", msg)
		}
		if !p.All || len(p.Sites) != 2 || len(p.Dbs) != 1 || len(p.Crons) != 1 {
			t.Fatalf("全量包没把东西带全：all=%v sites=%d dbs=%d crons=%d",
				p.All, len(p.Sites), len(p.Dbs), len(p.Crons))
		}
	})
}

func TestParseBackupPlanSitePullsDeps(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{
			{Domain: "shop.example.com", Name: "shop", RootPath: "/www/wwwroot/shop"},
			{Domain: "blog.example.com", Name: "blog", RootPath: "/www/wwwroot/blog"},
		}
		db.Dbs = []Database{
			{Name: "shopdb", SiteName: "shop"},
			{Name: "blogdb", SiteName: "blog"},
			{Name: "loosedb", SiteName: ""},
		}
		db.Certs = []SSLCert{
			{Domain: "shop.example.com", CertPath: "/x/shop.crt"},
			{Domain: "WWW.blog.example.com", CertPath: "/x/blog.crt"},
		}
		db.Crons = []CronJob{
			{ID: 1, Command: "/www/wwwroot/shop/cron.sh"},
			{ID: 2, Command: "/www/wwwroot/blog/cron.sh"},
			{ID: 3, Command: "/usr/bin/echo hi"},
		}

		p, msg := parseBackupPlan(map[string]any{"sites": []any{"shop"}})
		if p == nil {
			t.Fatalf("选一个站不该失败：%s", msg)
		}
		if len(p.Sites) != 1 || p.Sites[0].Name != "shop" {
			t.Fatalf("站点没对上：%+v", p.Sites)
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "shopdb" {
			t.Fatalf("站点自己的库没带上：%+v", p.Dbs)
		}
		if len(p.Certs) != 1 || p.Certs[0].Domain != "shop.example.com" {
			t.Fatalf("证书没按域名带上：%+v", p.Certs)
		}
		if len(p.Crons) != 1 || p.Crons[0].ID != 1 {
			t.Fatalf("跑这个站的计划任务没带上：%+v", p.Crons)
		}
	})
}

func TestParseBackupPlanDbOnly(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Domain: "a.com", Name: "a", RootPath: "/www/wwwroot/a"}}
		db.Dbs = []Database{{Name: "onlydb", SiteName: "a"}}

		p, msg := parseBackupPlan(map[string]any{"dbs": []any{"onlydb"}})
		if p == nil {
			t.Fatalf("只勾库是合法用法，不该失败：%s", msg)
		}
		if len(p.Sites) != 0 {
			t.Fatal("只勾库却把网站也带上了，方向反了")
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "onlydb" {
			t.Fatalf("库没选上：%+v", p.Dbs)
		}
	})
}

func TestParseBackupPlanRejectsUnknownSite(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Domain: "a.com", Name: "a"}}
		p, msg := parseBackupPlan(map[string]any{"sites": []any{"a", "ghost"}})
		if p != nil {
			t.Fatal("选了不存在的站应当直接拦住，别备份出一份残缺的包")
		}
		if !strings.Contains(msg, "刷新") {
			t.Fatalf("提示要能指导用户，实际：%s", msg)
		}
	})
}

func TestParseBackupPlanEmptyIsAllNotNothing(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Domain: "a.com", Name: "a"}}
		// 前端传了三个空数组：等价于没选，按全量走，不能备份成空包
		p, _ := parseBackupPlan(map[string]any{"sites": []any{}, "dbs": []any{}, "crons": []any{}})
		if p == nil || !p.All {
			t.Fatal("三个空数组应当按全量处理")
		}
	})
}

func TestScopeDesc(t *testing.T) {
	p := &backupPlan{Sites: []Site{{}, {}}, Dbs: []Database{{}}}
	got := p.scopeDesc()
	if !strings.Contains(got, "2 个网站") || !strings.Contains(got, "1 个库") {
		t.Fatalf("描述不准确：%s", got)
	}
}

// 外部库不能进全量包。理由是硬的：本机 dump 按库名走 mariadb-dump，
// 那台机器上的库在本机根本不存在，一 dump 就失败——整份备份跟着作废。
// 换句话说，只要登记过一个云数据库，不修这条的话「全量备份」从此永远失败。
func TestFullBackupSkipsExternalDBs(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{mkSite(1, 0, "a")}
		db.Dbs = []Database{
			{ID: 1, Name: "localdb", SiteName: "a"},
			{ID: 2, Name: "clouddb", SiteName: "a", External: true, Host: "10.0.0.8", Port: 3307},
		}

		p, msg := parseBackupPlan(map[string]any{"all": "1"})
		if p == nil {
			t.Fatalf("全量解析失败：%s", msg)
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "localdb" {
			t.Fatalf("外部库不该进包，实际带了 %d 个：%+v", len(p.Dbs), p.Dbs)
		}
		if len(p.ExtSkipped) != 1 || p.ExtSkipped[0] != "clouddb" {
			t.Fatalf("被跳过的外部库要记下来，实际：%v", p.ExtSkipped)
		}
		if !strings.Contains(p.scopeDesc(), "外部库不在包里") {
			t.Fatalf("包说明得讲清楚少了一个库，实际：%q", p.scopeDesc())
		}
	})
}

// 自选「只备库」时，手选外部库也不能进包
func TestSelectiveBackupSkipsExternalDBs(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{
			{ID: 1, Name: "localdb"},
			{ID: 2, Name: "clouddb", External: true, Host: "10.0.0.8"},
		}
		p, msg := parseBackupPlan(map[string]any{"dbs": []any{"localdb", "clouddb"}})
		if p == nil {
			t.Fatalf("解析失败：%s", msg)
		}
		if len(p.Dbs) != 1 || p.Dbs[0].Name != "localdb" {
			t.Fatalf("外部库不该进包，实际：%+v", p.Dbs)
		}
	})
}

// 站目录不在了：自选备份要点名报错，全量备份跳过但要写进说明。
// 静默跳过最坑——用户看到"备份成功"，真出事要恢复才发现包里一个文件都没有。
func TestBackupEntriesRefuseMissingSiteDir(t *testing.T) {
	withTestDB(t, func() {
		base := t.TempDir()
		have := filepath.Join(base, "have")
		if err := os.MkdirAll(have, 0o755); err != nil {
			t.Fatal(err)
		}
		db.Sites = []Site{
			{Name: "have", RootPath: have},
			{Name: "ghost", RootPath: filepath.Join(base, "gone")},
		}

		p, msg := parseBackupPlan(map[string]any{"sites": []any{"ghost"}})
		if p == nil {
			t.Fatalf("选一个存在的站不该在解析阶段失败：%s", msg)
		}
		if _, _, err := p.entries(); err == nil || !strings.Contains(err.Error(), "已经不在了") {
			t.Fatalf("自选备份的站目录不在，必须当场说清楚，不能备成空包：%v", err)
		}

		all, msg := parseBackupPlan(map[string]any{})
		if all == nil {
			t.Fatalf("全量备份解析失败：%s", msg)
		}
		_, man, err := all.entries()
		if err != nil {
			t.Fatalf("全量备份不该因为一个站目录丢了就整份做不成：%v", err)
		}
		hit := false
		for _, n := range man.Notes {
			if strings.Contains(n, "ghost") && strings.Contains(n, "已经不在了") {
				hit = true
			}
		}
		if !hit {
			t.Fatalf("全量备份跳过了 ghost，却没在说明里写出来：%v", man.Notes)
		}
	})
}

// ===== 原 backup_app_test.go =====
func appTestApp(name, domain, target string) App {
	return App{ID: 1, Name: name, Kind: "proxy", Domain: domain, Path: "/",
		Target: target, Status: 1, Run: appSvcRunManual, CreatedAt: "2026-12-29 10:00:00"}
}

func TestParseBackupPlanIncludesApps(t *testing.T) {
	withTestDB(t, func() {
		db.Apps = []App{
			appTestApp("order", "order.example.com", "127.0.0.1:3000"),
			appTestApp("crm", "crm.example.com", "127.0.0.1:3001"),
		}

		// 全量：两条都要在
		p, msg := parseBackupPlan(map[string]any{"all": "1"})
		if p == nil {
			t.Fatalf("全量解析失败：%s", msg)
		}
		if len(p.Apps) != 2 {
			t.Fatalf("全量包没带应用：%d 条", len(p.Apps))
		}
		if !strings.Contains(p.scopeDesc(), "2 个应用") {
			t.Fatalf("包描述要写清带了几条应用，实际：%q", p.scopeDesc())
		}

		// 自选：只勾一条
		p, msg = parseBackupPlan(map[string]any{"apps": []any{"order"}})
		if p == nil {
			t.Fatalf("自选应用解析失败：%s", msg)
		}
		if len(p.Apps) != 1 || p.Apps[0].Name != "order" {
			t.Fatalf("自选应用没选对：%+v", p.Apps)
		}
		// 只勾一条应用也要能出包，不能被"一个都没选"拦住
		if !strings.Contains(p.scopeDesc(), "1 个应用") {
			t.Fatalf("自选描述不对：%q", p.scopeDesc())
		}

		// 勾了已经不存在的应用：必须报错，不许悄悄少备
		if p2, why := parseBackupPlan(map[string]any{"apps": []any{"gone"}}); p2 != nil {
			t.Fatalf("勾了不存在的应用应当报错，实际放过了：%+v", p2.Apps)
		} else if !strings.Contains(why, "gone") {
			t.Fatalf("报错要说清是哪个应用，实际：%s", why)
		}
	})
}

func TestAppFilesSubOnlyInsideWebRoot(t *testing.T) {
	oldWeb := NginxWebRoot
	defer func() { NginxWebRoot = oldWeb }()
	NginxWebRoot = t.TempDir()

	// 网站目录里的：进包，相对段给恢复用
	dir := filepath.Join(NginxWebRoot, "order")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := App{Name: "order", Run: appSvcRunManual, WorkDir: dir}
	if _, sub, webSub := appFilesSub(a); sub != "files/app-order" || webSub != "order" {
		t.Fatalf("网站目录里的程序目录应当进包，实际 sub=%q webSub=%q", sub, webSub)
	}

	// 网站目录外面的（/opt）：只记台账，不进包
	out := t.TempDir()
	if err := os.MkdirAll(filepath.Join(out, "crm"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := App{Name: "crm", Run: appSvcRunManual, WorkDir: filepath.Join(out, "crm")}
	if _, sub, _ := appFilesSub(b); sub != "" {
		t.Fatalf("网站目录外的程序目录不该进包，实际 sub=%q", sub)
	}
}

func TestAppRestoreDirUsesWebSub(t *testing.T) {
	oldWeb := NginxWebRoot
	defer func() { NginxWebRoot = oldWeb }()
	newRoot := t.TempDir()
	NginxWebRoot = newRoot

	// 包里带了相对段：按这台机器的网站目录落，不照抄原机器绝对路径
	got := appRestoreDir(manifestApp{Name: "order", WorkDir: "/www/wwwroot/order", WebSub: "order"})
	if got != filepath.Join(newRoot, "order") {
		t.Fatalf("应当按本机网站目录定位，实际：%s", got)
	}

	// 没带文件、原目录也不合法（不在允许的根下）：退回网站目录下的同名子目录
	got = appRestoreDir(manifestApp{Name: "crm", WorkDir: "/etc/crm"})
	if got != filepath.Join(newRoot, "crm") {
		t.Fatalf("不合规的目录不该照它建，实际：%s", got)
	}
}

func TestRewriteAppCommand(t *testing.T) {
	got := rewriteAppCommand("/www/wwwroot/order/server -port 3000", "/www/wwwroot/order", "/data/www/order")
	if got != "/data/www/order/server -port 3000" {
		t.Fatalf("命令里的旧目录要跟着换，实际：%q", got)
	}
	// 跟目录无关的命令不动
	if got := rewriteAppCommand("/usr/bin/php-fpm", "/www/order", "/data/order"); got != "/usr/bin/php-fpm" {
		t.Fatalf("不相干的命令不该改：%q", got)
	}
}

func TestEntriesCarryAppManifest(t *testing.T) {
	oldData, oldWeb := DataDir, NginxWebRoot
	defer func() { DataDir, NginxWebRoot = oldData, oldWeb }()
	dir := t.TempDir()
	DataDir = filepath.Join(dir, "data")
	NginxWebRoot = filepath.Join(dir, "wwwroot")
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	appDirPath := filepath.Join(NginxWebRoot, "order")
	if err := os.MkdirAll(appDirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDirPath, "marker.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	withTestDB(t, func() {
		a := appTestApp("order", "order.example.com", "127.0.0.1:3000")
		a.WorkDir = appDirPath
		p := &backupPlan{All: true, Apps: []App{a}}

		entries, man, err := p.entries()
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, e := range entries {
			names[e.name] = true
		}
		if !names["files/app-order/marker.txt"] && !names["files/app-order"] {
			t.Fatalf("应用的程序目录没进包：%v", names)
		}
		if len(man.Apps) != 1 {
			t.Fatalf("清单里没有应用那一条：%+v", man.Apps)
		}
		m := man.Apps[0]
		if m.FilesSub != "files/app-order" || !m.HasFiles || m.WebSub != "order" {
			t.Fatalf("清单里的应用信息不全：%+v", m)
		}
	})
}

func TestAppPrecheckBlocksDomainClash(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{mkSite(1, 0, "shop")}
		man := &backupManifest{Apps: []manifestApp{
			{Name: "order", Domain: "shop.example.com", Target: "127.0.0.1:3000"},
		}}
		issues := appPrecheck(man, false)
		blocked := false
		for _, it := range issues {
			if it.Level == "block" && strings.Contains(it.Text, "shop") {
				blocked = true
			}
		}
		if !blocked {
			t.Fatalf("应用域名撞站点必须拦住，实际结论：%+v", issues)
		}
	})
}

func TestAppPrecheckWarnsMissingFiles(t *testing.T) {
	withTestDB(t, func() {
		man := &backupManifest{Apps: []manifestApp{
			{Name: "order", Domain: "order.example.com", Target: "127.0.0.1:3000"},
		}}
		issues := appPrecheck(man, false)
		warned := false
		for _, it := range issues {
			if it.Level == "warn" && strings.Contains(it.Text, "程序文件没进包") {
				warned = true
			}
		}
		if !warned {
			t.Fatalf("没带程序的包要说清楚，实际结论：%+v", issues)
		}
	})
}

// ===== 原 backup_verify_extra_test.go =====
func TestVerifySQLDump(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "good.sql")
	if err := os.WriteFile(good, []byte("CREATE TABLE t (id int);\n-- Dump completed on 2027-01-01  1:00:00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, msg := verifySQLDump(good); got != backupVerifyOK {
		t.Fatalf("正常 dump 应判能解开，实际 bad：%s", msg)
	}

	// 老版本或不同参数不带那句注释：末尾落在完整语句上也认
	noMark := filepath.Join(dir, "nomark.sql")
	if err := os.WriteFile(noMark, []byte("CREATE TABLE t (id int);\nINSERT INTO t VALUES (1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, msg := verifySQLDump(noMark); got != backupVerifyOK {
		t.Fatalf("末尾是完整语句应判能解开，实际 bad：%s", msg)
	}

	// 导出中途断掉：有内容，但末尾半截、也没有完成标记
	cut := filepath.Join(dir, "cut.sql")
	if err := os.WriteFile(cut, []byte("CREATE TABLE t (id int);\nINSERT INTO t VALUES (1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := verifySQLDump(cut); got != backupVerifyBad {
		t.Fatal("半截的 SQL 应判打不开")
	}

	empty := filepath.Join(dir, "empty.sql")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := verifySQLDump(empty); got != backupVerifyBad {
		t.Fatal("空文件应判打不开")
	}

	if got, _ := verifySQLDump(filepath.Join(dir, "none.sql")); got != backupVerifyBad {
		t.Fatal("文件不在应判打不开")
	}
}

func TestVerifyPreRestoreSnapshot(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "pre-restore-good.tar.gz")
	writeTarGz(t, good, map[string]string{
		"store/store.json":          `{"sites":[],"apps":[],"seq":{}}`,
		"nginx/sanyibind-test.conf": "server { listen 80; }",
	})
	if got, msg := verifyPreRestoreSnapshot(good); got != backupVerifyOK {
		t.Fatalf("正常快照应判能解开，实际 bad：%s", msg)
	}

	// 少了台账：恢复回去站点和账号都不会回来
	noStore := filepath.Join(dir, "no-store.tar.gz")
	writeTarGz(t, noStore, map[string]string{"nginx/a.conf": "server { listen 80; }"})
	if got, msg := verifyPreRestoreSnapshot(noStore); got != backupVerifyBad {
		t.Fatalf("没有台账的快照应判打不开，实际 ok：%s", msg)
	}

	// 台账在，但内容坏了（写一半）
	broken := filepath.Join(dir, "broken-store.tar.gz")
	writeTarGz(t, broken, map[string]string{"store/store.json": `{"sites":[{"id":1`})
	if got, _ := verifyPreRestoreSnapshot(broken); got != backupVerifyBad {
		t.Fatal("台账解析不出来的快照应判打不开")
	}

	notGz := filepath.Join(dir, "plain.tar")
	if err := os.WriteFile(notGz, []byte("not gzip at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := verifyPreRestoreSnapshot(notGz); got != backupVerifyBad {
		t.Fatal("不是 gzip 的快照应判打不开")
	}
}

// 面板开了「备份加密」时，恢复前快照也是密文包。校验必须照样能过——
// 用 gzip 直接去解密文会报 invalid header，那就成了"能恢复的包被判成坏的"，
// 紧接着恢复被自己拦下（这个坑是真踩过的，所以留一条测）。
func TestVerifyPreRestoreSnapshotEncrypted(t *testing.T) {
	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()
	if _, err := backupKeyEnsure(); err != nil {
		t.Fatalf("生不出备份钥匙：%v", err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "store.json")
	if err := os.WriteFile(src, []byte(`{"sites":[],"seq":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "enc.tar.gz")
	if err := createTarGzOpt(pkg, []archiveEntry{{src: src, name: "store/store.json"}}, true); err != nil {
		t.Fatalf("打加密包失败：%v", err)
	}
	if got, msg := verifyPreRestoreSnapshot(pkg); got != backupVerifyOK {
		t.Fatalf("加密快照应判能解开，实际 bad：%s", msg)
	}
}

// 「试恢复」碰到恢复前快照，不能拿整站包的标准去骂它"认不出清单"。
// 快照本来就没 manifest.json，要按快照的标准给结论，并把结论记进台账。
func TestAPIBackupCheckOnPreRestoreSnapshot(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		oldData, oldWeb := DataDir, NginxWebRoot
		DataDir, NginxWebRoot = dir, filepath.Join(dir, "www")
		t.Cleanup(func() { DataDir, NginxWebRoot = oldData, oldWeb })
		if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "store.json")
		if err := os.WriteFile(src, []byte(`{"sites":[],"seq":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		name := "pre-restore-test.tar.gz"
		if err := createTarGzOpt(filepath.Join(backupsDir(), name),
			[]archiveEntry{{src: src, name: "store/store.json"}}, false); err != nil {
			t.Fatal(err)
		}
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		db.Backups = []BackupItem{{ID: 7, Filename: name, Kind: preRestoreKind}}

		r := reqAs(t, admin)
		r.SetPathValue("id", "7")
		w := httptest.NewRecorder()
		apiBackupCheck(w, r)
		body := w.Body.String()
		if w.Code != 200 {
			t.Fatalf("快照该能验，实际 %d：%s", w.Code, body)
		}
		if !strings.Contains(body, "恢复前快照") {
			t.Fatalf("结论该说明这是快照：%s", body)
		}
		if !strings.Contains(body, `"verdict":"ok"`) {
			t.Fatalf("能解开的快照该判 ok：%s", body)
		}
		if strings.Contains(body, "认不出清单") {
			t.Fatalf("不该拿整站包的标准说认不出清单：%s", body)
		}
		if got := db.Backups[0].VerifyState; got != backupVerifyOK {
			t.Fatalf("台账该记成已验，实际 %d（%s）", got, db.Backups[0].VerifyMsg)
		}
	})
}

// ===== 原 backup_verify_test.go 的文件头注释 =====
// 备份落盘校验的测试。
//
// 这一层的价值只有一句话：**列表上说"能解开"的包，恢复时真的能解开；说"打不开"的，
// 确实是废包**。所以用例按"盘上真会遇到的那几种包"来造：
// 好包、传了一半的包、根本不是包的乱码、越界路径的坏包、文件已经不在了。

// ===== 原 backup_verify_test.go =====
// 好包：做完备份就该判"能解开"，而且不给人添无谓的提醒。
func TestVerifyBackupPackageOK(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyOK {
		t.Fatalf("好包该判能解开，实际 state=%d msg=%q", state, msg)
	}
	if msg != "" {
		t.Fatalf("能解开的包不该带失败原因：%q", msg)
	}
	if backupVerifyText(state) != "已验：能解开" {
		t.Fatalf("人话不对：%s", backupVerifyText(state))
	}
}

// 传了一半的包：这是最阴的一种——文件在、大小看着像，解到一半才知道废了。
func TestVerifyBackupPackageTruncated(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 40 {
		t.Fatalf("测试用的包太小，截不出有意义的样本：%d 字节", len(raw))
	}
	if err := os.WriteFile(p, raw[:len(raw)/2], 0o600); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyBad {
		t.Fatalf("截断的包必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if msg == "" {
		t.Fatal("判了打不开却不说原因，用户不知道下一步干什么")
	}
}

// 根本不是备份包：gzip 头都对不上。
func TestVerifyBackupPackageGarbage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "not-a-backup.tar.gz")
	if err := os.WriteFile(p, []byte("这不是备份包，是别的东西"), 0o600); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyBad {
		t.Fatalf("乱码文件必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if msg == "" {
		t.Fatal("判了打不开却不说原因")
	}
}

// 越界路径的坏包：体检判 bad，落盘校验也必须跟着判打不开——两处结论不能打架。
func TestVerifyBackupPackageEscapePath(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/site1/index.php", body: "x"},
		{name: "../../etc/passwd", body: "root:x:0:0"},
		{name: "manifest.json", body: `{"kind":"selective"}`},
	})
	state, msg := verifyBackupPackage(p)
	if state != backupVerifyBad {
		t.Fatalf("越界路径的包必须判打不开，实际 state=%d msg=%q", state, msg)
	}
}

// 文件已经不在了（被手工删掉、被清理抢走）：不能当成"没问题"。
func TestVerifyBackupPackageMissingFile(t *testing.T) {
	dir := t.TempDir()
	state, msg := verifyBackupPackage(filepath.Join(dir, "不存在.tar.gz"))
	if state != backupVerifyBad {
		t.Fatalf("文件不在必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if msg == "" {
		t.Fatal("判了打不开却不说原因")
	}
}

// 三档人话都要有，界面和告警都靠它，别出现空字符串。
func TestBackupVerifyTextAllStates(t *testing.T) {
	for _, st := range []int{backupVerifyNone, backupVerifyOK, backupVerifyBad} {
		if backupVerifyText(st) == "" {
			t.Fatalf("状态 %d 没有人话说明", st)
		}
	}
	if backupVerifyText(backupVerifyNone) != "没验过" {
		t.Fatalf("未验状态说错了：%s", backupVerifyText(backupVerifyNone))
	}
	if backupVerifyText(backupVerifyBad) != "打不开" {
		t.Fatalf("坏包状态说错了：%s", backupVerifyText(backupVerifyBad))
	}
}

// 加密包只传了一半：得说"包不完整"，不能说"开头不是压缩格式"。
// 后者会让用户以为自己拿错了文件，跑去找文件，其实只是没传完。
func TestVerifyBackupPackageEncryptedTruncated(t *testing.T) {
	dir := newCryptTestDir(t)
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "files", "site1"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("站点文件内容", 2048)
	if err := os.WriteFile(filepath.Join(src, "files", "site1", "index.php"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "enc.tar.gz")
	if err := createTarGzOpt(pkg, []archiveEntry{{src: src, name: "site"}}, true); err != nil {
		t.Fatalf("加密打包失败：%v", err)
	}
	if !backupFileEncrypted(pkg) {
		t.Fatal("打出来的不是加密包，用例前提不成立")
	}
	raw, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkg, raw[:len(raw)/3], 0o600); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	state, msg := verifyBackupPackage(pkg)
	if state != backupVerifyBad {
		t.Fatalf("截断的加密包必须判打不开，实际 state=%d msg=%q", state, msg)
	}
	if strings.Contains(msg, "开头不是正常的压缩格式") {
		t.Fatalf("加密包断了却说成「不是压缩格式」，会让人以为拿错文件：%q", msg)
	}
	if !strings.Contains(msg, "断") && !strings.Contains(msg, "不完整") {
		t.Fatalf("没点出「包不完整」这个真实原因：%q", msg)
	}
}

// ===== 原 backup_job_test.go =====
// 备份改成后台任务后，最要紧的一条承诺是：备份在跑的时候，面板别的页面不能跟着卡。
// 这几个测试就是拿这条承诺开刀的。

func TestBackupJobStateMachine(t *testing.T) {
	old := backupJob
	backupJob = &backupJobState{}
	defer func() { backupJob = old }()

	if !backupJob.begin() {
		t.Fatal("第一次应该能开始")
	}
	if backupJob.begin() {
		t.Fatal("已经在跑了，第二次必须拒绝——不能同时跑两个备份")
	}
	backupJob.setStage("打包中")
	s := backupJob.snapshot()
	if !s["running"].(bool) || s["stage"] != "打包中" {
		t.Fatalf("进度不对：%v", s)
	}

	backupJob.failWith("磁盘满了")
	s = backupJob.snapshot()
	if s["running"].(bool) {
		t.Fatal("失败后必须变回不在跑")
	}
	if s["fail"] != "磁盘满了" {
		t.Fatalf("失败原因没记下来：%v", s["fail"])
	}
	if !backupJob.begin() {
		t.Fatal("失败之后必须能重新开始")
	}

	backupJob.succeed(7, "备份完成")
	s = backupJob.snapshot()
	if s["running"].(bool) || s["last_id"].(int) != 7 {
		t.Fatalf("成功状态不对：%v", s)
	}
}

func TestHeavyGateExclusive(t *testing.T) {
	releaseHeavy()
	defer releaseHeavy()

	if msg := beginHeavy(); msg != "" {
		t.Fatalf("空着的时候应该能占：%s", msg)
	}
	if msg := beginHeavy(); msg == "" {
		t.Fatal("已经占着的时候必须拒绝，不能放第二个大活进来")
	}
	releaseHeavy()
	if msg := beginHeavy(); msg != "" {
		t.Fatalf("放掉之后应该能再占：%s", msg)
	}
}

// TestBackupRunsOutsideStoreLock 是本轮改造的核心验收：
// 备份正打包一个大文件时，普通请求必须秒回，而不是等备份跑完。
func TestBackupRunsOutsideStoreLock(t *testing.T) {
	withBackupsDir(t)

	web := t.TempDir()
	oldWeb := NginxWebRoot
	NginxWebRoot = web
	defer func() { NginxWebRoot = oldWeb }()

	bigDir := filepath.Join(web, "bigsite")
	if err := os.MkdirAll(bigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 必须写随机数据，不能写稀疏文件：全零的文件 gzip 一秒就压完了，
	// 测试会假伪装成"通过"，其实根本没撑出窗口。
	f, err := os.Create(filepath.Join(bigDir, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, rand.Reader, 60<<20); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	db.Sites = append(db.Sites, Site{ID: 1, Name: "bigsite", Domain: "big.example.com", RootPath: bigDir, Status: 1})
	db.Seq["sites"] = 1

	releaseHeavy()
	oldJob := backupJob
	backupJob = &backupJobState{}
	defer func() { backupJob = oldJob; releaseHeavy() }()

	if !backupJob.begin() {
		t.Fatal("起不来")
	}
	go runBackupJob(map[string]any{"all": "1"}, "", "admin")

	// 等它真进到打包阶段
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := backupJob.snapshot(); s["running"].(bool) && s["stage"] != "准备中" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !backupJob.snapshot()["running"].(bool) {
		t.Skip("这台机器太快，备份已经跑完了，测不出窗口")
	}

	// 最硬的证据在这里：备份正在跑的时候，全局写锁必须是空的。
	// 改造前它从头到尾攥着 storeMu，这里 TryLock 一定失败；
	// 改造后慢活全在锁外，锁应该随手就能拿到。
	if !storeMu.TryLock() {
		t.Fatal("备份正在跑，全局写锁却拿不到——说明慢活还在锁里")
	}
	storeMu.Unlock()

	// 端到端再看一眼：这时候发一个普通请求，必须秒回。
	// 改造前这里会一直等到备份结束（压缩几十兆随机数据要好几秒），改造后必须毫秒级返回。
	h := storeGuard(http.HandlerFunc(apiBackupList))
	start := time.Now()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminReq("GET", "/api/backups"))
	cost := time.Since(start)
	if !backupJob.snapshot()["running"].(bool) {
		t.Fatal("请求回来的时候备份已经跑完了，这个测试没量到该量的东西（是不是文件造得太小）")
	}
	if cost > 800*time.Millisecond {
		t.Fatalf("备份在跑的时候，普通请求花了 %v，说明还被锁着", cost)
	}

	// 备份还没完的时候，恢复必须被挡住，免得两边同时动文件
	if msg := beginHeavy(); msg == "" {
		t.Fatal("备份正在跑，恢复不该被放行")
	}

	// 等备份跑完，确认台账真记了一条、包真落盘
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && backupJob.snapshot()["running"].(bool) {
		time.Sleep(50 * time.Millisecond)
	}
	s := backupJob.snapshot()
	if s["running"].(bool) {
		t.Fatal("备份超时没跑完")
	}
	if s["fail"] != "" {
		t.Fatalf("备份失败了：%v", s["fail"])
	}
	if len(db.Backups) != 1 {
		t.Fatalf("台账里应该有 1 条备份记录，实际 %d", len(db.Backups))
	}
	fp := filepath.Join(backupsDir(), db.Backups[0].Filename)
	if fi, err := os.Stat(fp); err != nil || fi.Size() == 0 {
		t.Fatalf("备份文件没落地或者空的：%v", err)
	}
}
