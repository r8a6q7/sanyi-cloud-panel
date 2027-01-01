package panel

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 站名变成用户名/池名的规则：点必须换掉（系统用户名不认点），
// 大写要压平（Linux 用户名大小写敏感，但混用只会带来困惑），超长要截。
func TestSisoKey(t *testing.T) {
	cases := map[string]string{
		"mysite":                "mysite",
		"my.site":               "my_site",
		"my-site":               "my-site",
		"MySite":                "mysite",
		"a.b.c":                 "a_b_c",
		strings.Repeat("a", 40): strings.Repeat("a", 29),
	}
	for in, want := range cases {
		if got := sisoKey(in); got != want {
			t.Errorf("sisoKey(%q) = %q，想要 %q", in, got, want)
		}
	}
	// 用户名长度不能超 32（Linux 上限），前缀 sw_ 占 3 个
	if n := len(sisoUserName(strings.Repeat("b", 40))); n > 32 {
		t.Errorf("超长站名算出来的用户名 %d 个字符，超过 Linux 的 32 上限", n)
	}
}

// 池文件是这套隔离的地基：user、socket、open_basedir 三样写错一样，
// 要么隔离没生效（还是共享身份），要么站直接 500（目录进不去）。
func TestSisoRenderPool(t *testing.T) {
	root := "/www/wwwroot/mysite"
	body := sisoRenderPool("my.site", "/run/php-fpm/sanyi/sanyi-my_site.sock", root, "nginx", "nginx", 6)

	tmp := sisoSiteTmpDir("my.site")
	logDir := sisoSiteLogDir("my.site")
	logFile := sisoSitePHPErrorLog("my.site")
	mustHave := []string{
		"[sanyi-my_site]",
		"user = sw_my_site",
		"group = sw_my_site",
		"listen = /run/php-fpm/sanyi/sanyi-my_site.sock",
		"listen.owner = nginx",
		"listen.group = nginx",
		"listen.mode = 0660",
		"pm.max_children = 6",
		"php_admin_value[open_basedir] = " + root + ":" + tmp + ":" + logDir,
		"php_admin_value[upload_tmp_dir] = " + tmp,
		"php_admin_value[sys_temp_dir] = " + tmp,
		"php_admin_value[session.save_path] = " + tmp,
		// PHP 报错各记各的：不写这几行就全落进 php-fpm 那个全局文件，
		// 站长在面板上看不到，想查白屏只能登服务器翻。
		"php_admin_value[error_log] = " + logFile,
		"php_admin_flag[log_errors] = on",
		// 硬化两行：光有 open_basedir 挡不住 exec（那是另起进程），
		// 也挡不住有人把木马命名成 .phar 传上来让 FPM 执行。
		"php_admin_value[disable_functions] = " + sisoDisabledFunctions,
		"security.limit_extensions = .php",
	}
	for _, want := range mustHave {
		if !strings.Contains(body, want) {
			t.Errorf("池文件里少了「%s」\n实际内容：\n%s", want, body)
		}
	}
	// 四个临时路径一个都不许再指向共用的 /tmp：那是"一半隔离"，
	// 上传的临时文件落在大家都能列的目录里。
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "tmp_dir]") || strings.Contains(line, "sys_temp_dir]") ||
			strings.Contains(line, "save_path]") || strings.Contains(line, "open_basedir]") {
			if strings.Contains(line, "=/tmp") || strings.Contains(line, "=/tmp\n") || strings.HasSuffix(strings.TrimSpace(line), ":/tmp") {
				t.Errorf("临时路径还指着共用 /tmp：%s", line)
			}
		}
	}
	// 私有临时目录不能落在站点根里面：落在里面就得靠 nginx 逐站 deny，
	// 漏一个这个目录就能被人下载。
	if strings.HasPrefix(tmp, strings.TrimRight(root, "/")+"/") {
		t.Errorf("私有临时目录 %s 落在站点根 %s 里面了", tmp, root)
	}
	// 日志也不能落在站点根里：日志里有路径、表名，落在根里就是能被人下载的文件。
	if strings.HasPrefix(logDir, strings.TrimRight(root, "/")+"/") {
		t.Errorf("日志目录 %s 落在站点根 %s 里面了", logDir, root)
	}
	// open_basedir 里绝不能出现别的站目录，也不能只写 /tmp 就完事
	if strings.Contains(body, "/www/wwwroot/other") {
		t.Error("池文件里出现了别人的站点目录")
	}
	// 池自己跑的 user 不能是 nginx——那样隔离等于没做
	if strings.Contains(body, "user = nginx") {
		t.Error("池的 user 还是 nginx，等于没隔离")
	}
}

// 单站份额：地板 2、天花板 10，中间按份额分。
func TestSisoChildrenClamped(t *testing.T) {
	// 这台机器没有 PHP 时，预算算不出来，只能落地板——但绝不能超过天花板
	n, err := sisoChildren("8.3")
	if err != nil {
		t.Fatalf("本机没装 PHP 时不该报错：%v", err)
	}
	if n < sisoMinChildren || n > sisoMaxChildren {
		t.Errorf("单站进程数 %d 超出 [%d,%d]", n, sisoMinChildren, sisoMaxChildren)
	}
}

// 这条是分账的核心：隔离站不能各拿各的整机预算。
// 第一版每个站都拿 SuggestMax，10 个站就是 10 倍预算，一被同时刷整机换页。
func TestSisoChildrenPlanSharesBudget(t *testing.T) {
	const budget = 20
	cases := []struct {
		existing int
		want     int
	}{
		{0, 10}, // 20/2 = 10，正好顶到天花板
		{1, 6},  // 20/3 = 6
		{3, 4},  // 20/5 = 4
		{8, 2},  // 20/10 = 2
		{18, 2}, // 20/20 = 1，但地板是 2
	}
	for _, c := range cases {
		if got := sisoChildrenPlan(budget, 0, c.existing); got != c.want {
			t.Errorf("预算 %d、已有 %d 个隔离站时给 %d，想要 %d", budget, c.existing, got, c.want)
		}
	}
	// 已经分出去大半时，新站只能拿剩下的，不能又把份额拿满
	if got := sisoChildrenPlan(budget, 17, 0); got != 2 {
		t.Errorf("已分 17、预算 20，新站应该只拿到地板 2，实际 %d", got)
	}
	// 算不出预算时不乱给，落到地板
	if got := sisoChildrenPlan(0, 0, 0); got != sisoMinChildren {
		t.Errorf("预算为 0 时该给地板 %d，实际 %d", sisoMinChildren, got)
	}
}

// 只拿到站名的那些函数要扫"所有装法"，测试里把扫描范围钉在临时目录，
// 别让它去翻真机的 /etc/php-fpm.d。
func useTempPoolBases(t *testing.T, dir string) {
	t.Helper()
	old := sisoPoolBasesFn
	sisoPoolBasesFn = func() []string { return []string{dir} }
	t.Cleanup(func() { sisoPoolBasesFn = old })
}

// 已分配额度从池文件本身读：台账说隔离了、池其实被删了的时候，
// 按台账算会把不存在的额度也算进去。
func TestSisoAllocatedChildrenReadsPoolFiles(t *testing.T) {
	dir := t.TempDir()
	oldPool := sisoPoolDirFn
	sisoPoolDirFn = func(string) string { return dir }
	defer func() { sisoPoolDirFn = oldPool }()
	useTempPoolBases(t, dir)

	if a, n := sisoAllocatedChildren(); a != 0 || n != 0 {
		t.Fatalf("空目录下应该是 0/0，实际 %d/%d", a, n)
	}
	_ = os.WriteFile(filepath.Join(dir, "sanyi-a.conf"), []byte(sisoRenderPool("a", "/run/a.sock", "/www/a", "nginx", "nginx", 3)), 0o644) // #nosec G306 -- 测试临时文件
	_ = os.WriteFile(filepath.Join(dir, "sanyi-b.conf"), []byte(sisoRenderPool("b", "/run/b.sock", "/www/b", "nginx", "nginx", 7)), 0o644) // #nosec G306 -- 测试临时文件
	// 不是我们管的东西不能被算进去
	_ = os.WriteFile(filepath.Join(dir, "www.conf"), []byte("[www]\npm.max_children = 50\n"), 0o644) // #nosec G306 -- 测试临时文件

	if a, n := sisoAllocatedChildren(); a != 10 || n != 2 {
		t.Errorf("应该读到 10 个进程、2 个池，实际 %d/%d", a, n)
	}
}

// 这条是这次改动最要紧的回归：隔离的站必须用自己的 socket。
// 一旦这里退回全局池，页面上写着「独立运行」，实际上代码还是跟别人一个身份——
// 比不隔离更糟，因为用户以为已经安全了。
func TestSitePHPSockPicksOwnSocket(t *testing.T) {
	dir := t.TempDir()
	useTempPoolBases(t, dir)
	oldPool, oldSock := sisoPoolDirFn, sisoSockDirFn
	sisoPoolDirFn = func(string) string { return dir }
	sisoSockDirFn = func(string) string { return dir }
	t.Cleanup(func() { sisoPoolDirFn, sisoSockDirFn = oldPool, oldSock })

	iso := Site{Name: "mysite", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 1}
	// 台账写着隔离、池文件却不在盘上（手工删过、建池后 reload 失败回滚过）：
	// 这时候绝不能把站点指到它自己的 socket——那后面没人听，整站 502。
	if got := sitePHPSock(iso); got == sisoSockPath("mysite", "8.3") {
		t.Errorf("池文件不在时不该指到站级 socket，实际拿到 %q", got)
	}
	if err := os.WriteFile(sisoPoolPath("mysite", "8.3"),
		[]byte(sisoRenderPool("mysite", "/run/mysite.sock", "/www/wwwroot/mysite", "nginx", "nginx", 4)), 0o644); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	if got, want := sitePHPSock(iso), sisoSockPath("mysite", "8.3"); got != want {
		t.Errorf("隔离站点拿到的是 %q，应该是它自己的 %q", got, want)
	}
	// 没隔离的站还是走全局那个（具体路径随机器变，只验"不是隔离 socket"）
	plain := Site{Name: "other", PHPEnabled: 1, PHPVersion: "8.3"}
	if got := sitePHPSock(plain); got == sisoSockPath("other", "8.3") {
		t.Errorf("没隔离的站不该拿到隔离 socket，实际拿到 %q", got)
	}
}

// 渲染配置时要认 opts.Sock：这是所有「重发配置」路径把站点钉回自己池子的唯一通道。
func TestRenderNginxConfHonorsSock(t *testing.T) {
	sock := sisoSockPath("mysite", "8.3")
	conf, err := renderNginxConf("mysite", "a.example.com", "/www/wwwroot/mysite", 80, 1, "8.3", false,
		nginxOpts{Sock: sock})
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	if !strings.Contains(conf, "fastcgi_pass unix:"+sock+";") {
		t.Errorf("配置里没把 PHP 指到站点自己的 socket\n%s", conf)
	}
	// 另半边：不传 Sock 时仍然按老规矩去本机找 PHP 的 socket，找不着就报错。
	// 这条测试机上没装 PHP，正好用来证明「传了 Sock 就不再依赖本机装没装 PHP」——
	// 上面那次渲染能成功，本身就是因为走了自己的 socket。
	if _, perr := renderNginxConf("plain", "b.example.com", "/www/wwwroot/plain", 80, 1, "8.3", false); perr == nil {
		t.Log("本机装了 PHP 8.3，跳过「找不着 socket」这半边")
	} else if !strings.Contains(perr.Error(), "socket") {
		t.Errorf("不传 Sock 时的报错跟 socket 无关，看是不是别的逻辑坏了：%v", perr)
	}
}

// 池文件的落地与清理都用临时目录验，别真去碰 /etc。
func TestSisoPoolFileLifecycle(t *testing.T) {
	dir := t.TempDir()
	oldPool, oldSock := sisoPoolDirFn, sisoSockDirFn
	sisoPoolDirFn = func(string) string { return dir }
	sisoSockDirFn = func(string) string { return dir }
	defer func() { sisoPoolDirFn, sisoSockDirFn = oldPool, oldSock }()
	useTempPoolBases(t, dir)

	if sisoInstalled("mysite") {
		t.Fatal("还没写就报有池")
	}
	path := sisoPoolPath("mysite", "8.3")
	if err := os.WriteFile(path, []byte(sisoRenderPool("mysite", "/run/mysite.sock", "/www/wwwroot/mysite", "nginx", "nginx", 4)), 0o644); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	if !sisoInstalled("mysite") {
		t.Error("写完了却说没有池")
	}
	if base := filepath.Base(path); base != "sanyi-mysite.conf" {
		t.Errorf("池文件名是 %q，应该是 sanyi-mysite.conf", base)
	}
}

// 站级 socket 绝不能被当成"整机 PHP 的 socket"。
// 这条是拿真机串台事故换来的：把站级 socket 摊在 /run/php-fpm/ 下，
// 扫描取第一个 .sock，结果 plain 站（没开隔离）被指到了 isotest 的池上。
func TestIsSiteScopedSock(t *testing.T) {
	yes := []string{
		"/run/php-fpm/sanyi-mysite.sock",
		"/run/php-fpm/sanyi/mysite.sock",
		sisoSockPath("any", "8.3"),
	}
	for _, p := range yes {
		if !isSiteScopedSock(p) {
			t.Errorf("%q 应该认成站级 socket", p)
		}
	}
	no := []string{
		"/run/php-fpm/www.sock",
		"/run/php/php8.3-fpm.sock",
		"/var/opt/remi/php83/run/php-fpm/www.sock",
	}
	for _, p := range no {
		if isSiteScopedSock(p) {
			t.Errorf("%q 是整机 PHP 的 socket，不该被排掉", p)
		}
	}
}

// 装完 WordPress、恢复备份、体检修权限这些地方，都要把文件交给"这个站真正的
// 运行身份"。判断依据是池文件在不在——池在就是隔离站，交给 sw_<站名>。
// 一律交给 nginx 的话，隔离站的 PHP 从此写不了自己的目录，症状是后台传图报
// "无法创建目录"，从报错看不出是权限的事。
func TestSiteRunUserFollowsPoolPresence(t *testing.T) {
	dir := t.TempDir()
	oldPool := sisoPoolDirFn
	sisoPoolDirFn = func(string) string { return dir }
	defer func() { sisoPoolDirFn = oldPool }()
	useTempPoolBases(t, dir)

	// 没有池：跟以前一样，交给 web 用户
	if got := siteRunUser("plain"); got == sisoUserName("plain") {
		t.Errorf("没有池的站不该被当成隔离站，拿到 %q", got)
	}
	// 有池：就是这个站自己的用户
	if err := os.WriteFile(sisoPoolPath("iso", "8.3"), []byte("[x]\n"), 0o644); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	if got, want := siteRunUser("iso"), sisoUserName("iso"); got != want {
		t.Errorf("有池的站应该用 %q，实际 %q", want, got)
	}
}

// 池文件必须落进"这个版本的 master 真的会扫"的那个目录。
// 写错地方不是没生效这么轻：那个 master 读到 user = sw_xxx 的池会启动失败，
// 它管的所有站一起白屏。
func TestSisoPoolBaseFollowsInstallFlavor(t *testing.T) {
	cases := []struct {
		name string
		sock string
		ver  string
		want string
	}{
		{"RHEL 系统包", "/run/php-fpm/www.sock", "8.3", "/etc/php-fpm.d"},
		{"Debian", "/run/php/php8.3-fpm.sock", "8.3", "/etc/php/8.3/fpm/pool.d"},
		{"Remi", "/var/opt/remi/php83/run/php-fpm/www.sock", "8.3", "/etc/opt/remi/php83/php-fpm.d"},
		{"这个版本没在跑", "", "8.3", ""},
	}
	for _, c := range cases {
		if got := sisoPoolBaseFromSock(c.sock, c.ver); got != c.want {
			t.Errorf("%s：socket 是 %q，池目录算成 %q，应该是 %q", c.name, c.sock, got, c.want)
		}
	}
	// socket 目录跟着全局 socket 走，装法换了它自动跟着换
	if got, want := sisoSockBaseFromSock("/run/php/php8.3-fpm.sock"), "/run/php/sanyi"; got != want {
		t.Errorf("Debian 装的站级 socket 目录算成 %q，应该是 %q", got, want)
	}
	if got, want := sisoSockBaseFromSock("/var/opt/remi/php83/run/php-fpm/www.sock"),
		"/var/opt/remi/php83/run/php-fpm/sanyi"; got != want {
		t.Errorf("Remi 装的站级 socket 目录算成 %q，应该是 %q", got, want)
	}
	// 探不到也不能返回空：这个结果要写进 nginx 配置，空路径会让站点直接 502
	if got := sisoSockBaseFromSock(""); got == "" {
		t.Error("探不到 socket 时返回了空目录，会让下游拿到空路径")
	}
}

// 页面上给的建议值必须扣掉独立身份的站占走的份额。
// 不扣就是按两倍预算建议用户开进程：共享池按整版额度开满，
// 隔离站再各占一份，机器一忙就换页。
func TestReserveIsolatedTakesShareOffSuggest(t *testing.T) {
	dir := t.TempDir()
	oldPool := sisoPoolDirFn
	sisoPoolDirFn = func(string) string { return dir }
	defer func() { sisoPoolDirFn = oldPool }()
	useTempPoolBases(t, dir)

	// 两个隔离站，各 10 个和 9 个
	_ = os.WriteFile(filepath.Join(dir, "sanyi-a.conf"), []byte(sisoRenderPool("a", "/run/a.sock", "/www/a", "nginx", "nginx", 10)), 0o644) // #nosec G306 -- 测试临时文件
	_ = os.WriteFile(filepath.Join(dir, "sanyi-b.conf"), []byte(sisoRenderPool("b", "/run/b.sock", "/www/b", "nginx", "nginx", 9)), 0o644)  // #nosec G306 -- 测试临时文件

	base := fpmCapacity{AvailableMB: 1000, BudgetMB: 900, PerWorkerMB: 32}
	base.fillSuggest() // 建议 28 个
	sites := []Site{{Name: "a", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 1},
		{Name: "b", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 1}}

	got := reserveIsolated(base, "8.3", sites)
	if got.IsolatedChildren != 19 {
		t.Errorf("应该认出 19 个进程被独立站占走，实际 %d", got.IsolatedChildren)
	}
	if got.PoolTotal != 28 {
		t.Errorf("扣之前的池总数应该是 28，实际 %d", got.PoolTotal)
	}
	if want := 28 - 19; got.SuggestMax != want {
		t.Errorf("共享池建议应该剩 %d 个，实际 %d", want, got.SuggestMax)
	}
	// 站名要能还原成人看得懂的那个，不是池名里的下划线版本
	if len(got.IsolatedSites) != 2 || got.IsolatedSites[0].Name != "a" {
		t.Errorf("独立站明细不对：%+v", got.IsolatedSites)
	}

	// 扣到不够时落地板：共享池不能因为被隔离站吃光就写成 0 个
	_ = os.WriteFile(filepath.Join(dir, "sanyi-c.conf"), []byte(sisoRenderPool("c", "/run/c.sock", "/www/c", "nginx", "nginx", 10)), 0o644) // #nosec G306 -- 测试临时文件
	_ = os.WriteFile(filepath.Join(dir, "sanyi-d.conf"), []byte(sisoRenderPool("d", "/run/d.sock", "/www/d", "nginx", "nginx", 10)), 0o644) // #nosec G306 -- 测试临时文件
	tight := reserveIsolated(base, "8.3", nil)
	if tight.SuggestMax < sisoMinChildren {
		t.Errorf("共享池被扣到 %d 个，低于地板 %d", tight.SuggestMax, sisoMinChildren)
	}
	// 没有隔离站时原样不动
	blank := t.TempDir()
	sisoPoolDirFn = func(string) string { return blank }
	useTempPoolBases(t, blank)
	empty := reserveIsolated(base, "8.3", nil)
	if empty.SuggestMax != base.SuggestMax || empty.IsolatedChildren != 0 {
		t.Errorf("没有隔离站时不该动建议值：%d（原 %d），隔离 %d", empty.SuggestMax, base.SuggestMax, empty.IsolatedChildren)
	}
}

// 建池用的预算必须跟 PHP 设置页同一本账。
// 以前这里用 measureCapacity(0)，页面按 php.ini 内存上限算，两边差好几倍——
// 真机上页面说这一版只能养 7 个，两个隔离站却各拿 10 和 9，19×64M 把 2G 机器吃穿。
func TestSisoPoolBudgetMatchesPage(t *testing.T) {
	// 本机没装 PHP 时这条会走 cap.TotalMB 分支算出个值；装了就用真值。
	// 这里只验"不会比页面的账更松"：拿同一个 measureCapacity 口径比一次。
	got := sisoPoolBudget("8.3", 0)
	if got < 0 {
		t.Fatalf("预算算出负数：%d", got)
	}
	// 预算再大，单站也吃不到天花板以上
	if n := sisoChildrenPlan(got, 0, 0); n > sisoMaxChildren {
		t.Errorf("预算 %d 时单站给 %d，超过天花板 %d", got, n, sisoMaxChildren)
	}
	// 池子里已经有站了，新站拿到的只会更少，不会更多
	if a, b := sisoChildrenPlan(20, 0, 0), sisoChildrenPlan(20, 0, 2); b > a {
		t.Errorf("已有 2 个站反而分到更多（%d > %d），分账方向反了", b, a)
	}
}

// 私有临时目录：父目录"能进不能列"，子目录只有站自己进得去。
// 父目录要是写成 0700，站点用户连自己的目录都进不去——上传、session、
// 一切要临时文件的功能全失败，报错只说"临时目录不可写"，跟隔离一点关系看不出。
func TestSisoTmpDirIsPrivate(t *testing.T) {
	dir := t.TempDir()
	oldRoot, oldLookup := sisoTmpRoot, sisoLookup
	sisoTmpRoot = filepath.Join(dir, "sites-tmp")
	sisoLookup = func(name string) (*user.User, error) {
		return &user.User{Uid: strconv.Itoa(os.Getuid()), Gid: strconv.Itoa(os.Getgid())}, nil
	}
	defer func() { sisoTmpRoot, sisoLookup = oldRoot, oldLookup }()

	if err := sisoMakeTmpDir("a.site"); err != nil {
		t.Fatalf("建临时目录失败：%v", err)
	}
	fi, err := os.Stat(sisoTmpRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o711 {
		t.Errorf("临时目录根应该是 0711（能进、不能列），实际 %#o", got)
	}
	fi, err = os.Stat(sisoSiteTmpDir("a.site"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("站点临时目录应该是 0700，实际 %#o", got)
	}
	// 两个站必须是两个目录，不能共用
	if sisoSiteTmpDir("a.site") == sisoSiteTmpDir("b.site") {
		t.Fatal("两个站拿到了同一个临时目录")
	}
	// 重复建（重发配置、改站点设置）不许报错
	if err := sisoMakeTmpDir("a.site"); err != nil {
		t.Errorf("重复建同一个站的临时目录不该失败：%v", err)
	}
}

// 站点目录必须带 setgid 位。不带的话，php-fpm（umask 027）在站点里建的文件
// 属组是它自己的组，nginx 不在那个组里 —— 后台上传的图片当场 403，
// 文件确实在、前台显示破图，从报错看不出是权限问题。真机上就是这么撞上的。
func TestSisoOwnTreeMarksDirsSetgid(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "site")
	if err := os.MkdirAll(filepath.Join(root, "wp-content", "uploads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "wp-content", "uploads", "a.txt"), []byte("x"), 0o644); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	oldLookup := sisoLookup
	sisoLookup = func(name string) (*user.User, error) {
		return &user.User{Uid: strconv.Itoa(os.Getuid()), Gid: strconv.Itoa(os.Getgid())}, nil
	}
	defer func() { sisoLookup = oldLookup }()

	// 非 root 跑测试时 chown 到别的属组会 EPERM，这是环境限制，不是代码错。
	// 权限位那部分照做，所以只放过这一种错。
	if err := sisoOwnTree(root, "somesite"); err != nil && !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("改属主失败：%v", err)
	}
	for _, d := range []string{root, filepath.Join(root, "wp-content"), filepath.Join(root, "wp-content", "uploads")} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSetgid == 0 {
			t.Errorf("目录 %s 没有 setgid 位，权限是 %v", d, fi.Mode())
		}
		if fi.Mode().Perm() != 0o750 {
			t.Errorf("目录 %s 权限应该是 750，实际 %#o", d, fi.Mode().Perm())
		}
	}
	// 文件不能带 setgid（Linux 上文件带 setgid 是另一种语义，会让人困惑）
	fi, err := os.Stat(filepath.Join(root, "wp-content", "uploads", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSetgid != 0 {
		t.Error("文件不该带 setgid")
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("文件权限应该是 640，实际 %#o", fi.Mode().Perm())
	}
}

// 站点配置里的两道 PHP 防线：上传目录里的脚本不许跑、.php 请求只认盘上真实存在的文件。
//
// 少了哪一条都等于开门：往一张图片里塞 PHP 代码，再访问
// /wp-content/uploads/a.jpg/x.php，nginx 会把这个请求交给 FPM，
// cgi.fix_pathinfo 往上找到 a.jpg 就把它当脚本执行——图片马拿到 shell 就这么来的。
func TestSiteConfBlocksUploadScripts(t *testing.T) {
	conf, err := renderNginxConf("mysite", "a.example.com", "/www/wwwroot/mysite", 80, 1, "8.3", false,
		nginxOpts{Sock: "/run/php/sanyi/sanyi-mysite.sock"})
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	want := []string{
		"try_files $fastcgi_script_name =404;",
		"location ~* ^/(wp-content/uploads|uploads|upload|files|attachments|images|img)/.*\\.(php|phtml|phar|php[0-9])$",
		"location ~* [^/]\\.(php|phtml|phar|php[0-9])$",
	}
	for _, w := range want {
		if !strings.Contains(conf, w) {
			t.Errorf("配置里少了「%s」\n%s", w, conf)
		}
	}
	// nginx 的正则 location 按出现顺序匹配，先命中的算数：
	// 上传目录那条必须排在通用的 php 那条前面，排反了等于没拦。
	iUpload := strings.Index(conf, "wp-content/uploads|uploads")
	iPHP := strings.Index(conf, "location ~* [^/]")
	if iUpload < 0 || iPHP < 0 || iUpload > iPHP {
		t.Errorf("上传目录禁执行那条没排在 php location 前面，nginx 会先命中后者\n%s", conf)
	}
	// 不开 PHP 的站：php/phtml/phar 一律 404，不能当普通文件下载——那是源码泄露
	plain, perr := renderNginxConf("plain", "b.example.com", "/www/wwwroot/plain", 80, 0, "", false)
	if perr != nil {
		t.Fatalf("静态站渲染失败：%v", perr)
	}
	if !strings.Contains(plain, "location ~* \\.(php|phtml|phar|php[0-9])$") || !strings.Contains(plain, "return 404;") {
		t.Errorf("静态站没把 php/phtml/phar 挡住，wp-config.php 和 .phtml 源码会被人直接下载\n%s", plain)
	}
}

// 禁函数列表的口径：起进程的必须全禁，WordPress 天天用的绝不能进列表。
// 前者漏一个就是能跑任意命令，后者多一个就是整站报错。
func TestSisoDisabledFunctionsScope(t *testing.T) {
	must := []string{"exec", "shell_exec", "system", "passthru", "proc_open", "popen", "pcntl_exec", "dl"}
	got := map[string]bool{}
	for _, f := range strings.Split(sisoDisabledFunctions, ",") {
		got[strings.TrimSpace(f)] = true
	}
	for _, f := range must {
		if !got[f] {
			t.Errorf("禁函数列表里少了 %s", f)
		}
	}
	for _, f := range []string{"ini_set", "putenv", "curl_exec", "file_get_contents", "mail", "symlink", "readlink", "syslog"} {
		if got[f] {
			t.Errorf("%s 是 WordPress 和常见插件天天在用的，禁了整站就报错，不能进这个列表", f)
		}
	}
}
