// MariaDB 数据库 + WordPress 博客部署。
// 不造轮子：装系统官方包，数据库用 mariadb 命令，WordPress 用 wp-cli。
// 安全口径：所有用户输入与生成的密码都作为独立参数传给进程，不拼进 shell。
package panel

import (
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// 支持系统上的官方包名（Ubuntu 22.04/24.04、Debian 12 通用）
	mariadbPackages = "mariadb-server"
	phpPackages     = "php-fpm php-mysql php-cli php-curl php-gd php-mbstring php-xml php-xmlrpc php-intl php-zip"
	wpCliURL        = "https://raw.githubusercontent.com/wp-cli/builds/gh-pages/phar/wp-cli.phar"
	wpCliPath       = "/usr/local/bin/wp"
	dbHost          = "127.0.0.1"
	dbNamePrefix    = "sanyi_"
	// 密码只用无歧义字符，避免引号/反斜杠干扰 SQL 与配置
	passAlphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// ---------- 执行器：以指定用户身份跑程序 ----------

// runAs 以给定系统用户身份执行；指定用户时统一用 sudo -u（生产为 root、本机为普通用户均可）。
func runAs(user, bin string, args []string, timeout time.Duration) (string, int, error) {
	if user != "" {
		bin, args = "sudo", append([]string{"-n", "-u", user, bin}, args...)
	}
	return runArgs(bin, args, timeout)
}

// runRootHook 是给单测留的替换口：CI 机器上不一定装了 nginx，也不能真往 /etc 里写，
// 写测试的人用自己的假执行器替掉即可。生产里它永远是 nil，照常走 sudo。
var runRootHook func(bin string, args []string, timeout time.Duration) (string, int, error)

// runRoot 需要 root 权限时：非 root 自动加 sudo -n。
func runRoot(bin string, args []string, timeout time.Duration) (string, int, error) {
	if runRootHook != nil {
		return runRootHook(bin, args, timeout)
	}
	if os.Geteuid() != 0 {
		bin, args = "sudo", append([]string{"-n", bin}, args...)
	}
	return runArgs(bin, args, timeout)
}

// ---------- 环境确保 ----------

func hasBin(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// phpCLI 找 php 可执行文件。
// 旧面板这类第三方装法常把 php 放在 /www/server/php/<版本>/bin/php，根本不在 PATH 里，
// 只认 PATH 会误判成"没装 PHP"，然后去装一遍，还把好好的站配成 502。
func phpCLI() string {
	if p, err := exec.LookPath("php"); err == nil {
		return p
	}
	var best string
	for _, pat := range []string{"/www/server/php/*/bin/php", "/usr/local/php*/bin/php", "/usr/bin/php[0-9]*"} {
		m, _ := filepath.Glob(pat)
		for _, p := range m {
			if p > best { // 路径里带版本号，取最大的那个
				best = p
			}
		}
	}
	return best
}

// phpModules 列出这个 php 实际带着哪些扩展。查不到就返回空表，交给后面的步骤自己报错。
func phpModules(phpBin string) map[string]bool {
	out := map[string]bool{}
	if phpBin == "" {
		return out
	}
	body, _, err := runRoot(phpBin, []string{"-m"}, 30*time.Second)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line != "" {
			out[line] = true
		}
	}
	return out
}

// wordPressNeedsPHP 跑 WordPress 必须有的扩展。
// 少一个都装不起来，但报错全是"数据库连不上""解压失败"，看报错根本猜不到缺扩展。
var wordPressNeedsPHP = []string{"mysqli", "curl", "mbstring", "zip"}

// wordPressNicePHP 缺了能跑、但会出具体毛病的扩展。
// gd 不在刚需里是故意的：它只影响传图片（缩略图、封面），缺了装不上也不该
// 把整个 WordPress 拦下来——站能开先用着，体检报告里会说清"图片会不对"。
var wordPressNicePHP = []string{"gd"}

// phpVerOfBin 这个 php 可执行文件是哪个版本的（"8.3"）。先看路径名，问不出来再问它自己。
func phpVerOfBin(bin string) string {
	if m := regexp.MustCompile(`php(\d+\.\d+)$`).FindStringSubmatch(filepath.Base(bin)); m != nil {
		return m[1]
	}
	out, code, err := runRoot(bin, []string{"-r", `echo PHP_MAJOR_VERSION.".".PHP_MINOR_VERSION;`}, 15*time.Second)
	if err != nil || code != 0 {
		return ""
	}
	v := strings.TrimSpace(out)
	if isPHPVersion(v) {
		return v
	}
	return ""
}

// installExtPkg 装一个 PHP 扩展。包名走 php_ext.go 那套（Debian 带版本号），
// 不再用 pkgmgr 里那张不分版本的老表——那张表在 Debian 上会装到别的 PHP 上。
func installExtPkg(pm pkgManager, ver, name string) bool {
	e, ok := phpExtByName(name)
	if !ok {
		return false
	}
	names := extPkgNames(e, ver, pm.isRPM())
	if len(names) == 0 {
		return false
	}
	_, err := pkgInstallFirst(3*time.Minute, names)
	return err == nil
}

// ensurePHPModules 缺哪个扩展就把对应的包装上。
// 刚需装不上就明确失败（装下去的 WordPress 是个连不上库的空壳，不如不装）；
// 非刚需尽力装，装不上留着让体检报告去提醒。
func ensurePHPModules(phpBin string) error {
	pm := detectPkgManager()
	if pm == "" {
		return fmt.Errorf("认不出这台机器的系统（apt / dnf / yum 都没有），装不了 PHP 扩展")
	}
	ver := phpVerOfBin(phpBin)
	if ver == "" {
		return fmt.Errorf("看不出这个 PHP 是几版，装扩展会装错地方，先停下")
	}
	mods := phpModules(phpBin)
	installedAny := false
	var stillMissing []string
	for _, ext := range wordPressNeedsPHP {
		if mods[ext] {
			continue
		}
		if installExtPkg(pm, ver, ext) {
			installedAny = true
			continue
		}
		stillMissing = append(stillMissing, ext)
	}
	if len(stillMissing) == 0 {
		// 装完再看一眼：包装上了但没启用（有些系统要单独 enable）也算没装
		mods = phpModules(phpBin)
		for _, ext := range wordPressNeedsPHP {
			if !mods[ext] {
				stillMissing = append(stillMissing, ext)
			}
		}
	}
	if len(stillMissing) > 0 {
		return fmt.Errorf("这台机器的 PHP 缺 %s 扩展，WordPress 用不了。装好再来（apt/dnf 里搜 php- 开头的对应包）",
			strings.Join(stillMissing, "、"))
	}
	// 非刚需：有就装，没有不吭声
	for _, ext := range wordPressNicePHP {
		if mods[ext] {
			continue
		}
		if installExtPkg(pm, ver, ext) {
			installedAny = true
		}
	}
	// 装过东西就 reload 一次，不然新扩展要等 PHP 下次重启才生效
	if installedAny {
		if svc := phpServiceFor(ver); svc != "" {
			_, _, _ = runRoot("systemctl", []string{"reload", svc}, 30*time.Second)
		}
	}
	return nil
}

// wpCliMirrors wp-cli 的下载源。国内机器上 raw.githubusercontent.com 时通时不通，
// 只写一个源等于"能不能装成功看运气"。
var wpCliMirrors = []string{
	wpCliURL,
	"https://github.com/wp-cli/builds/raw/gh-pages/phar/wp-cli.phar",
	"https://cdn.jsdelivr.net/gh/wp-cli/builds@gh-pages/phar/wp-cli.phar",
}

// ensureWpCli 把 wp-cli.phar 下到 /usr/local/bin/wp，多个源依次试。
func ensureWpCli() error {
	if _, err := os.Stat(wpCliPath); err == nil {
		return nil
	}
	tmp := wpCliPath + ".new"
	var lastErr string
	for _, u := range wpCliMirrors {
		out, code, err := runRoot("curl", []string{"-fsSL", "--max-time", "90", "-o", tmp, u}, 2*time.Minute)
		if err != nil || code != 0 {
			lastErr = firstLine(out)
			continue
		}
		// 下回来的东西得像个 PHP 文件，不然就是把错误页当程序装进去了
		if head, rerr := os.ReadFile(tmp); rerr != nil || !strings.Contains(string(head[:min(len(head), 200)]), "<?php") {
			lastErr = "下载回来的不是 wp-cli"
			_ = os.Remove(tmp)
			continue
		}
		if err := os.Chmod(tmp, 0o755); err != nil {
			lastErr = err.Error()
			continue
		}
		if err := os.Rename(tmp, wpCliPath); err != nil {
			lastErr = err.Error()
			continue
		}
		return nil
	}
	if lastErr == "" {
		lastErr = "所有下载源都不通"
	}
	return fmt.Errorf("wp-cli 没下下来（%s）。检查服务器能不能连外网，或手工把 wp-cli.phar 放到 %s", lastErr, wpCliPath)
}

// ensureAppStack 确认「MariaDB + PHP（含扩展）+ wp-cli」都在；缺了就按当前系统的包管理器装。
// 命令里不含任何用户输入。
func ensureAppStack() error {
	pm := detectPkgManager()
	if pm == "" {
		return fmt.Errorf("认不出这台机器的系统（apt / dnf / yum 都没有），装不了环境")
	}
	needDB := !hasBin("mariadb") || !hasBin("mariadbd")
	phpBin := phpCLI()
	needPHP := phpBin == "" || findFpmSocket() == ""
	if needDB || needPHP {
		pkgs := webStackPackages(pm, needDB, needPHP)
		failed := pkgInstallEach(10*time.Minute, pkgs)
		if needDB && (!hasBin("mariadb") || !hasBin("mariadbd")) {
			return fmt.Errorf("MariaDB 没装上。装不上的包：%s", strings.Join(failed, "、"))
		}
		if needPHP {
			phpBin = phpCLI()
			if phpBin == "" || findFpmSocket() == "" {
				return fmt.Errorf("PHP 没装上或没在跑。装不上的包：%s", strings.Join(failed, "、"))
			}
		}
	}
	// 有了 PHP 还得有跑 WordPress 要的那几个扩展：缺了报的错全是"数据库连不上"，最难查
	if err := ensurePHPModules(phpBin); err != nil {
		return err
	}
	if err := ensureWpCli(); err != nil {
		return err
	}
	if err := ensureMariaDBRunning(); err != nil {
		return err
	}
	return ensurePhpFpmRunning()
}

func ensureMariaDBRunning() error {
	// 生产由 systemd 管理；容器里手动拉起，仅监听本机。
	_, probeErr := dbQueryRows("SELECT 1;", acmeOtherTimeout)
	if probeErr == nil {
		return nil
	}
	if os.Geteuid() == 0 {
		_ = os.MkdirAll("/var/run/mysqld", 0o755)
	}
	// 日志跟着面板的日志目录走，不往系统 /tmp 里扔
	dbLog := filepath.Join(LogDir, "mariadbd.log")
	start := "mkdir -p /var/run/mysqld && chown mysql:mysql /var/run/mysqld && " +
		"nohup mariadbd --user=mysql --bind-address=127.0.0.1 >\"" + dbLog + "\" 2>&1 &"
	runCmdTimeout(start, acmeOtherTimeout)
	if err := waitFor(func() bool {
		_, e := dbQueryRows("SELECT 1;", 10*time.Second)
		return e == nil
	}, 30*time.Second); err != nil {
		return fmt.Errorf("数据库起不来：%v（详细日志见 %s）", probeErr, dbLog)
	}
	return nil
}

func ensurePhpFpmRunning() error {
	if sock := findFpmSocket(); sock != "" {
		return nil
	}
	runCmdTimeout("mkdir -p /run/php && (php-fpm -D || php-fpm8.1 -D || php-fpm8.2 -D)",
		acmeOtherTimeout)
	if err := waitFor(func() bool { return findFpmSocket() != "" }, 20*time.Second); err != nil {
		return fmt.Errorf("PHP-FPM 起不来，看看 php-fpm 装好了没")
	}
	return nil
}

// findFpmSocket 探测 PHP-FPM 的 socket 路径，兼容不同 PHP 版本。
func findFpmSocket() string {
	// 不同发行版 PHP-FPM 的 socket 位置不一样：
	//   Debian/Ubuntu → /run/php/php8.x-fpm.sock
	//   RHEL 系（OpenCloudOS / Rocky / Alma / CentOS）→ /run/php-fpm/www.sock
	// 只认第一种的话，国产/企业版系统上开 PHP 站点会退到 127.0.0.1:9000，
	// 而 php-fpm 默认根本不听 TCP，站点直接 502。
	for _, pat := range []string{
		"/run/php/php*-fpm.sock",
		"/run/php-fpm/*.sock",
		"/var/run/php-fpm/*.sock",
		"/run/php-fpm.sock",
		"/tmp/php-fpm.sock",
	} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return m[0]
		}
	}
	return ""
}

// waitFor 轮询条件直到成立或超时。
func waitFor(cond func() bool, max time.Duration) error {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		if cond() {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("等待超时")
}

// ---------- 随机密码与标识 ----------

func randomPassword(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	var sb strings.Builder
	for _, v := range b {
		sb.WriteByte(passAlphabet[int(v)%len(passAlphabet)])
	}
	return sb.String()
}

// dbIdent 把站点名转成合法的数据库名/用户名片段。
func dbIdent(siteName string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(siteName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	id := sb.String()
	if id == "" {
		id = "site"
	}
	// MySQL 标识符最长 64，预留前缀与去重空间
	if len(id) > 16 {
		id = id[:16]
	}
	return id
}

// uniqueDbIdent 生成不与现有库重名的标识（重名追加序号）。
func uniqueDbIdent(base string) string {
	used := map[string]bool{}
	for _, d := range db.Dbs {
		used[d.Name] = true
	}
	name := dbNamePrefix + base
	if !used[name] {
		return name
	}
	for i := 2; i < 100; i++ {
		cand := fmt.Sprintf("%s%s%d", dbNamePrefix, base, i)
		if !used[cand] {
			return cand
		}
	}
	return name
}

// ---------- 建库建用户 ----------

// provisionDatabase 为站点建独立库和独立用户，只允许本机连接；返回台账记录。
func provisionDatabase(siteName string) (*Database, error) {
	if err := ensureAppStack(); err != nil {
		return nil, err
	}
	dbName := uniqueDbIdent(dbIdent(siteName))
	dbUser := dbName
	if len(dbUser) > 32 {
		dbUser = dbUser[:32]
	}
	dbPass := randomPassword(24)

	// 用独立参数执行，密码由我们生成、字符集安全，单引号包裹无注入风险。
	stmts := []string{
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;", dbName),
		fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'localhost' IDENTIFIED BY '%s';", dbUser, dbPass),
		// 再执行一次 ALTER，保证密码与台账一致；用户已存在时 CREATE 不会更新密码。
		fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s';", dbUser, dbPass),
		fmt.Sprintf("GRANT ALL PRIVILEGES ON `%s`.* TO '%s'@'localhost';", dbName, dbUser),
		"FLUSH PRIVILEGES;",
	}
	for _, sql := range stmts {
		if _, code, err := runRoot("mariadb", []string{"--default-character-set", "utf8mb4", "-e", sql},
			acmeOtherTimeout); err != nil || code != 0 {
			return nil, fmt.Errorf("建库没成功：%s", sql)
		}
	}
	rec := &Database{
		Name: dbName, DbType: "MariaDB", Charset: "utf8mb4",
		Account: dbUser, Password: dbPass, Host: "localhost",
		SiteName: siteName, Size: "0.00 MB",
		Remark: "WordPress 专用，仅本机可连", CreatedAt: now(),
	}
	rec.ID = db.next("databases")
	db.Dbs = append(db.Dbs, *rec)
	db.save()
	return rec, nil
}

// ---------- WordPress 部署 ----------

// WordPressOptions 部署所需的人话参数，都有默认值，用户可以不填。
type WordPressOptions struct {
	// SiteName 站点名。装完要把文件交给这个站的运行身份——隔离站是 sw_<站名>，
	// 一律交给 nginx 会让隔离站的 PHP 从此写不了自己的目录。
	SiteName   string
	SiteRoot   string
	SiteDomain string
	// SiteURL 带协议的完整地址（https://...）。空 = 按 http 拼 SiteDomain。
	// 站点开了「只让 https」或已经有证书时，调用方要传这个，否则库里记成
	// http 地址，装完第一次打开就被 301 甩回 http，后台还连不上。
	SiteURL string
	DB      *Database
	// DBHost 数据库地址，空 = 本机 127.0.0.1。外部库传 "主机:端口"。
	DBHost     string
	Title      string
	AdminUser  string
	AdminPass  string
	AdminEmail string
}

// dbHostOf 这次装到哪个数据库地址：外部库用台账里的主机:端口，本机用固定值。
func dbHostOf(opts WordPressOptions) string {
	if h := strings.TrimSpace(opts.DBHost); h != "" {
		return h
	}
	return dbHost
}

// wpInstallSiteURL 装 WordPress 时写进库里的地址。
// 调用方给了带协议的完整地址就用它；否则按老规矩拼 http://。
func wpInstallSiteURL(opts WordPressOptions) string {
	if u := strings.TrimSpace(opts.SiteURL); u != "" {
		return u
	}
	return "http://" + opts.SiteDomain
}

// deployWordPress 下载、配置、安装 WordPress，并设好中文和伪静态。
func deployWordPress(opts WordPressOptions) error {
	if err := ensureAppStack(); err != nil {
		return err
	}
	root := strings.TrimRight(opts.SiteRoot, "/")
	// 先建好目录（root 可穿透 0700 数据目录，避免 www-data 因父目录不可穿越而失败）。
	if _, code, err := runRoot("bash", []string{"-c", "mkdir -p " + shellQuote(root)},
		acmeOtherTimeout); err != nil || code != 0 {
		return fmt.Errorf("站点目录建不起来，无法继续")
	}

	// wp 以 root 运行并加 --allow-root：不受目录穿越限制，装完统一把文件交给网站用户。
	// 用 php 显式去跑那个 phar：php 不在 PATH 时（旧面板就是），直接调 wp 会找不到解释器。
	phpBin := phpCLI()
	wp := func(extra ...string) (string, int, error) {
		args := append([]string{wpCliPath, "--path=" + root, "--no-color", "--allow-root"}, extra...)
		return runRoot(phpBin, args, 8*time.Minute)
	}

	// 1) 下载中文版
	if _, code, err := wp("core", "download", "--locale=zh_CN"); err != nil && code != 0 {
		return fmt.Errorf("WordPress 没下载下来，检查网络")
	}
	// 2) 生成配置
	if _, code, err := wp("config", "create",
		"--dbname="+opts.DB.Name,
		"--dbuser="+opts.DB.Account,
		"--dbpass="+opts.DB.Password,
		"--dbhost="+dbHostOf(opts),
		"--dbcharset=utf8mb4", "--force"); err != nil && code != 0 {
		return fmt.Errorf("数据库配置没生成成功")
	}
	// 3) 安装
	siteURL := wpInstallSiteURL(opts)
	if _, code, err := wp("core", "install",
		"--url="+siteURL,
		"--title="+opts.Title,
		"--admin_user="+opts.AdminUser,
		"--admin_password="+opts.AdminPass,
		"--admin_email="+opts.AdminEmail,
		"--skip-email"); err != nil && code != 0 {
		return fmt.Errorf("WordPress 没装成功，多半是数据库连不上")
	}
	// 4) 伪静态（中文包已随中文版下载生效）
	if _, code, err := wp("rewrite", "structure", "/%postname%/"); err != nil && code != 0 {
		return fmt.Errorf("伪静态没设好，不影响使用")
	}
	// 装完把整个站点目录交给 nginx/php 的运行用户，nginx 才能正常读写。
	// 用户不是写死的 www-data：旧面板叫 www，OpenCloudOS 叫 nginx，写死就这一步必失败。
	if err := chownSiteTree(opts.SiteName, root); err != nil {
		return fmt.Errorf("WordPress 装好了，但文件权限没改对：%v", err)
	}
	return nil
}

// ---------- 数据库备份/恢复 ----------

// dumpDatabase 用 mariadb-dump 导出单个库到指定文件。
func dumpDatabase(rec Database, dest string) error {
	args := []string{"--single-transaction", "--default-character-set=utf8mb4",
		"--result-file=" + dest, rec.Name}
	if _, code, err := runRoot("mariadb-dump", args, 3*time.Minute); err != nil || code != 0 {
		return fmt.Errorf("数据库 %s 没导出成功", rec.Name)
	}
	return nil
}

// importDatabase 把 SQL 文件通过标准输入导回对应库。
// 失败时把 mariadb 那句真话带出来：只回一句"没导回去"，用户不知道该去哪儿修
// （库被手删了、盘满了、还是 dump 坏了，处理方式完全不同）。
func importDatabase(rec Database, sqlFile string) error {
	base := []string{"--default-character-set=utf8mb4", rec.Name}
	if os.Geteuid() != 0 {
		// 非 root：用该库自己的账号导入，密码作为独立参数，SQL 走 stdin。
		args := append([]string{"-u", rec.Account, "-p" + rec.Password, "-h", "127.0.0.1"}, base...)
		out, code, err := runArgsStdin("mariadb", args, sqlFile, 3*time.Minute)
		if err != nil || code != 0 {
			return fmt.Errorf("数据库 %s 没导回去%s", rec.Name, dbErrTail(out))
		}
		return nil
	}
	// root：经 sudo 调 mariadb，SQL 走 stdin。
	args := append([]string{"-n", "mariadb"}, base...)
	out, code, err := runArgsStdin("sudo", args, sqlFile, 3*time.Minute)
	if err != nil || code != 0 {
		return fmt.Errorf("数据库 %s 没导回去%s", rec.Name, dbErrTail(out))
	}
	return nil
}

// dbErrTail 从 mariadb 的输出里挑一句能看的，拼成"，报错是：xxx"。
// 挑不到就不拼，别把一大段英文原样甩给用户。
func dbErrTail(out string) string {
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "ERROR") || strings.Contains(ln, "No space left") {
			// 报错里不会带密码（密码走参数，SQL 走 stdin），但库名会露出来，本来也是自己的库
			return "，报错是：" + ln
		}
	}
	return ""
}
