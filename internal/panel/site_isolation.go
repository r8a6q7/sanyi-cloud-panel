package panel

// 站点隔离：一个站一套自己的 PHP 身份。
//
// 没隔离之前是什么样：全机只有一个 php-fpm 池，跑在 nginx 用户下，
// 所有站点的 PHP 代码都是同一个身份。站点目录是 755、文件是 644，
// 同一个用户读什么都算"读自己的"——换句话说，任何一个站的代码里被塞了后门，
// 就能把其他站的 wp-config.php 挨个读走，里面是数据库密码。
//
// 隔离之后一个站长这样：
//   - 一个系统用户 sw_<站名>（不许登录，只为降权跑代码）
//   - 一个 php-fpm 池 sanyi-<站名>，独立 socket，只为这个站服务
//   - open_basedir 只放行它自己的目录和 /tmp，别的站目录根本不在白名单里
//   - 站点目录属主是它自己，属组是 nginx（nginx 只读、不能改）
//
// 为什么不敢顺手把老站也改了：改属主 + 换 socket 要 reload php-fpm，
// 这一步做错，那台机器上所有 PHP 站一起白屏。老站一概不碰，只有新建的站走这条路。

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sisoUserPrefix = "sw_"
	sisoPoolPrefix = "sanyi-"
	// 系统包（RHEL 系 / OpenCloudOS / Rocky 的 php-fpm 包）默认把池放这儿。
	// 别的装法不在这儿，见 sisoPoolBaseFor。
	sisoPoolDir = "/etc/php-fpm.d"
	// 同一套装法下，站级 socket 单独放一个子目录，不能直接摊在 /run/php-fpm/ 里：
	// 那块目录是"全局 PHP 的 socket 在哪"的探测范围，扫描逻辑取扫到的第一个 .sock
	// 当整机 PHP 的 socket。站级 socket 混进去，会让所有没隔离的站被指到某个站的池上
	// ——真机上就这么串过一次（plain 站的配置指到了 isotest 的 socket）。
	sisoSockDir = "/run/php-fpm/sanyi"
	// 单站的进程上限：ondemand 模式下这是天花板，闲着的时候一个都不留。
	// 上下都夹一下——太小了 WordPress 稍微一忙就 502，太大了等于一个站能吃掉整机。
	sisoMinChildren = 2
	sisoMaxChildren = 10
)

// sisoDisabledFunctions 隔离池里禁掉的 PHP 函数。
//
// 为什么光有 open_basedir 不够：它只约束 PHP 自己的文件函数。代码里写一句
// exec("cat /www/wwwroot/别人站/wp-config.php")，那是另一个进程，open_basedir
// 管不着它——挡住这种读靠的是站点目录 0750 的权限。但 exec 还能拿来打内网、
// 跑挖矿、反弹 shell，这些目录权限一点都挡不住，只能从函数层面禁。
//
// 为什么这几项、不多不少：
//   - exec/shell_exec/system/passthru/proc_open/popen/proc_get_status/proc_nice/
//     proc_terminate/pcntl_*：起进程、控进程，一个正常网站用不上；
//   - dl：运行时加载任意扩展，等于把上面的限制全绕开。
//
// 明确没禁的：ini_set、putenv、curl_exec、file_get_contents、mail、symlink、
// readlink、syslog。这些 WordPress 和常见插件天天在用，禁了就是整站报错，
// 而且它们本身不构成"执行任意命令"。
const sisoDisabledFunctions = "exec,shell_exec,system,passthru,proc_open,popen," +
	"proc_get_status,proc_nice,proc_terminate,pcntl_exec,pcntl_fork,pcntl_signal,dl"

// sisoSiteTmpDir 这个站的私有临时目录。跟站点根不是一棵树，所以不用跟着属主链走。
func sisoSiteTmpDir(siteName string) string {
	return filepath.Join(sisoTmpRoot, sisoKey(siteName))
}

// sisoSiteLogDir 这个站的日志目录（放 PHP 的错误日志）。
func sisoSiteLogDir(siteName string) string {
	return filepath.Join(sisoLogRoot, sisoKey(siteName))
}

// sisoSitePHPErrorLog 这个站的 PHP 错误日志文件。面板的「网站日志」页读它。
func sisoSitePHPErrorLog(siteName string) string {
	return filepath.Join(sisoSiteLogDir(siteName), "php-error.log")
}

// 测试时要能换掉，别真去写 /etc。生产上就是下面两个探测函数。
var (
	sisoPoolDirFn = sisoPoolBaseFor
	sisoSockDirFn = sisoSockBaseFor
	// 只拿到站名、不知道版本的场合（页面显示、属主判断、预算统计）要扫"所有装法"，
	// 这个集合单独可换，测试里别去扫真机的 /etc。
	sisoPoolBasesFn = sisoPoolBasesReal
	sisoLookup      = user.Lookup
	sisoTimeout     = 20 * time.Second
	// 每个隔离站一份自己的临时目录。不能所有站一起用 /tmp：
	// /tmp 是 1777，谁都能列目录，能看到别人正在传什么名字的文件；
	// 上传的临时文件也先落在 /tmp 再挪进站点，落在共用地上就是"靠随机文件名躲"；
	// 而且 /tmp 会被系统定期清，正在传的大文件可能在半路被清掉。
	// 放在 webroot 之外：放里面得让 nginx 逐站 deny，漏一个就是能下载的目录。
	sisoTmpRoot = "/var/lib/sanyi-sites-tmp"
	// 每个隔离站一份自己的 PHP 错误日志。不写这行的话，池没有自己的 error_log，
	// PHP 报错全落到 php-fpm 主配置那个全局文件里——所有站混在一起，站长在面板
	// 上看不到，想查"为什么白屏"只能登服务器。
	// 目录放在 webroot 之外：放里面就是能被下载的日志，里面还有路径和库名。
	sisoLogRoot = "/var/lib/sanyi-sites-log"
)

// sisoPoolBaseFor 这个版本的 PHP，池文件该写进哪个目录。
//
// 为什么不写死一个路径：PHP 有起码三种装法，池目录各不相同。
//   - RHEL 系系统包：/etc/php-fpm.d（php-fpm.conf 里 include 的就是它）
//   - Remi 源多版本：/etc/opt/remi/php83/php-fpm.d
//   - Debian / Ubuntu：/etc/php/8.3/fpm/pool.d
//
// 写错的后果不是"没生效"这么轻：把池写进别的 master 也在扫的目录，
// 那个 master 读到 user = sw_xxx 的池会当场启动失败，那台机器上它管的站全白屏。
//
// 判断依据用 socket，不用目录猜：socket 是这个版本真的在跑的证据。
// 从它的路径能一眼看出是哪套装法，也就知道池该落哪。
func sisoPoolBaseFor(ver string) string {
	return sisoPoolBaseFromSock(phpSocketFor(ver), ver)
}

// sisoPoolBaseFromSock 判断逻辑单独拎出来：能不能认对装法，靠的就是这一个函数，
// 而它只看 socket 路径，跟"本机到底装没装"无关，可以直接拿假路径测。
func sisoPoolBaseFromSock(sock, ver string) string {
	switch {
	case sock == "":
		return "" // 这个版本没在跑，别写池，写了也没人读
	case strings.HasPrefix(sock, "/run/php/php") && strings.HasSuffix(sock, "-fpm.sock"):
		// Debian 系的固定形状：/run/php/php8.3-fpm.sock
		return "/etc/php/" + ver + "/fpm/pool.d"
	case strings.HasPrefix(sock, "/var/opt/remi/php"):
		return "/etc/opt/remi/php" + strings.ReplaceAll(ver, ".", "") + "/php-fpm.d"
	default:
		return sisoPoolDir
	}
}

// sisoSockBaseFor 站级 socket 放哪个目录。
//
// 通用规律：放在"这个版本的全局 socket"旁边，再开一个 sanyi 子目录。
// php-fpm 的 master 对自己 socket 所在目录一定有写权限，放这儿最稳，
// 也自动跟着装法走（Debian 在 /run/php/sanyi，Remi 在自己的 run 目录下）。
func sisoSockBaseFor(ver string) string {
	return sisoSockBaseFromSock(phpSocketFor(ver))
}

func sisoSockBaseFromSock(sock string) string {
	if sock == "" {
		// 探不到也先给个默认位置：这个函数的结果会写进 nginx 配置，
		// 返回空会让下游拿到一个空路径。真正的"能不能建池"由 sisoInstall 判。
		return sisoSockDir
	}
	return filepath.Join(filepath.Dir(sock), "sanyi")
}

// sisoPoolBases 本机所有可能在用的池目录，用来"找这个站的池到底在哪"。
//
// 建池、删池要知道具体版本，走 sisoPoolDirFn(ver)；但页面显示、属主判断、
// 预算统计这些只拿到站名的地方，得把每种装法都扫一遍——不然换了个 PHP 版本
// 之后，旧池明明还在，页面却说"没隔离"。
func sisoPoolBases() []string { return sisoPoolBasesFn() }

func sisoPoolBasesReal() []string {
	out := []string{}
	for _, pat := range []string{"/etc/opt/remi/php*/php-fpm.d", "/etc/php/*/fpm/pool.d"} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			out = append(out, m...)
		}
	}
	return append(out, sisoPoolDir)
}

// sisoKey 把站名变成能当系统用户名和池名的样子。
//
// 站点名允许点、横线、下划线（my.site / my-site / my_site），系统用户名只认
// 字母数字下划线和横线，所以点要换掉。长度也得管：Linux 用户名最多 32 个字符，
// 前面还压着 "sw_" 三个，站名部分最多留 29。
func sisoKey(siteName string) string {
	k := strings.ToLower(strings.TrimSpace(siteName))
	k = strings.NewReplacer(".", "_", " ", "_").Replace(k)
	if len(k) > 29 {
		k = k[:29]
	}
	return k
}

func sisoUserName(siteName string) string { return sisoUserPrefix + sisoKey(siteName) }
func sisoPoolName(siteName string) string { return sisoPoolPrefix + sisoKey(siteName) }

// sisoPoolPath 这个站这个版本的池文件在哪。没探测到装法时返回空。
func sisoPoolPath(siteName, phpVer string) string {
	base := sisoPoolDirFn(phpVer)
	if base == "" {
		return ""
	}
	return filepath.Join(base, sisoPoolName(siteName)+".conf")
}

// sisoSockPath 这个站的 PHP socket。nginx 的 fastcgi_pass 指的就是它。
func sisoSockPath(siteName, phpVer string) string {
	dir := sisoSockDirFn(phpVer)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, sisoPoolName(siteName)+".sock")
}

// sisoFoundPools 盘上实际存在这个站的池文件，可能 0 个、也可能不止一个
// （改过 PHP 版本或换过装法，旧目录里的没清干净）。
func sisoFoundPools(siteName string) []string {
	name := sisoPoolName(siteName) + ".conf"
	var out []string
	for _, base := range sisoPoolBases() {
		p := filepath.Join(base, name)
		if fileExists(p) {
			out = append(out, p)
		}
	}
	return out
}

// sisoChildrenPlan 单站进程份额。
//
// 口径跟应用内存那套一模一样（D-20261222-40）：**预算按槽位预先切，每站拿自己
// 那份，再跟"还剩多少"取小**，不能各拿各的。第一版每个隔离站都直接拿整机的
// SuggestMax 再夹到 10——10 个隔离站就是 100 个进程，而预算只够十几二十个，
// 一被同时刷就整机换页。
//
//   - suggestMax 全机 PHP 进程预算（可用内存八成分给 PHP，除以每个 worker 的内存）
//   - allocated 已经写在池文件里的进程数之和
//   - existing  已经存在的隔离站个数
//
// slots 里 +2 是给"本站"和"共享池"各留一份，别把预算全切给隔离站。
func sisoChildrenPlan(suggestMax, allocated, existing int) int {
	if suggestMax <= 0 {
		return sisoMinChildren
	}
	slots := existing + 2
	share := suggestMax / slots
	rest := suggestMax - allocated - 1 // 留 1 个给没隔离的站用的共享池
	n := share
	if rest < n {
		n = rest
	}
	if n < sisoMinChildren {
		n = sisoMinChildren
	}
	if n > sisoMaxChildren {
		n = sisoMaxChildren
	}
	return n
}

// sisoAllocatedChildren 盘上所有隔离池已经占了多少进程数、一共几个池。
//
// 读的是池文件本身，不是台账：台账里的 Isolated 只说明"当初选了隔离"，
// 池被手工删掉或没建成的时候，按台账算会把不存在的额度也算进去。
//
// 每种装法的目录都扫：同一台机器上可能既有系统包的 PHP，也有 Remi 装的另一个
// 版本，它们吃的是同一块内存，预算必须合并算，不能各算各的。
func sisoAllocatedChildren() (allocated, sites int) {
	for _, base := range sisoPoolBases() {
		files, _ := filepath.Glob(filepath.Join(base, sisoPoolPrefix+"*.conf"))
		for _, f := range files {
			raw, err := os.ReadFile(f) // #nosec G304 -- 只读自己生成在池目录里的文件
			if err != nil {
				continue
			}
			sites++
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(line)
				if !strings.HasPrefix(line, "pm.max_children") {
					continue
				}
				if i := strings.Index(line, "="); i > 0 {
					if n, e := strconv.Atoi(strings.TrimSpace(line[i+1:])); e == nil {
						allocated += n
					}
				}
			}
		}
	}
	return allocated, sites
}

// sisoSiteUsage 一个隔离站占了多少进程位。
type sisoSiteUsage struct {
	Name     string `json:"name"`
	Children int    `json:"children"`
}

// sisoUsage 这个 PHP 版本下，独立身份的站已经占走的进程位合计。
type sisoUsage struct {
	Sites    []sisoSiteUsage `json:"sites"`
	Children int             `json:"children"`
}

// sisoUsageFor 这个 PHP 版本下，独立身份的站已经占了多少进程位。
//
// 为什么必须扣：这些站各有一个自己的池，占的进程是真从同一块内存里出的。
// 不扣的话，页面会把整版额度都建议给共享池，隔离站再各拿一份，等于按两倍
// 预算在开进程，一被同时刷就整机换页。
func sisoUsageFor(ver string, sites []Site) sisoUsage {
	var u sisoUsage
	base := sisoPoolDirFn(ver)
	if base == "" {
		return u
	}
	byKey := map[string]string{}
	for _, s := range sites {
		byKey[sisoKey(s.Name)] = s.Name
	}
	files, _ := filepath.Glob(filepath.Join(base, sisoPoolPrefix+"*.conf"))
	sort.Strings(files)
	for _, f := range files {
		n := 0
		if raw, err := os.ReadFile(f); err == nil { // #nosec G304 -- 只读自己生成在池目录里的文件
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(line)
				if !strings.HasPrefix(line, "pm.max_children") {
					continue
				}
				if i := strings.Index(line, "="); i > 0 {
					n, _ = strconv.Atoi(strings.TrimSpace(line[i+1:]))
				}
			}
		}
		key := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), sisoPoolPrefix), ".conf")
		name := byKey[key]
		if name == "" {
			name = key
		}
		u.Sites = append(u.Sites, sisoSiteUsage{Name: name, Children: n})
		u.Children += n
	}
	return u
}

// sisoPoolBudget 这一版 PHP 的池能开几个进程——跟 PHP 设置页是同一本账。
//
// 以前这里用 measureCapacity(0)，页面却按 php.ini 的内存上限算，两边能差好几倍。
// 真机上就这么撞过：页面说这一版只能养 7 个，两个隔离站却各拿了 10 和 9，
// 19 个进程乘 64M 就把 2G 的机器吃穿了。同一台机器上不许有两套账。
//
// extra 是"还没进台账、马上要建的那一个"：分池是按各版本的站点数加权的，
// 少算它会让这一版多分到一点，建出来的池就偏大。
func sisoPoolBudget(phpVer string, extra int) int {
	storeMu.RLock()
	var sites []Site
	if db != nil { // 单测里没起存储，不能拿它当常态
		sites = append([]Site(nil), db.Sites...)
	}
	storeMu.RUnlock()
	for i := 0; i < extra; i++ {
		sites = append(sites, Site{Name: "__pending" + strconv.Itoa(i), PHPEnabled: 1, PHPVersion: phpVer})
	}
	cap := measureCapacity(sisoMemLimitFor(phpVer))
	if cap.TotalMB <= 0 {
		return cap.SuggestMax
	}
	plan := buildCapacityPlan(cap.TotalMB, runtime.NumCPU(), cap.PerWorkerMB,
		!cap.Estimated, "", poolDemandsFrom(sites, scanPHPVersions()), dockerInstalled())
	if sh, ok := poolShareOf(plan.Pools, phpVer); ok && sh.Children > 0 {
		return int(sh.Children)
	}
	return cap.SuggestMax
}

// sisoMemLimitFor 这个版本的 php.ini 里写着多少内存上限。读不到就当没上限。
func sisoMemLimitFor(ver string) int64 {
	p := phpIniPathOf(ver)
	if p == "" {
		return 0
	}
	raw, err := readTextFile(p)
	if err != nil {
		return 0
	}
	return parseIniSize(iniValue(raw, "memory_limit"))
}

// sisoChildren 本站该开几个，以及"还开不开得下"。
//
// 预算分完了就明说开不下，不再拿地板硬塞：地板存在的意义是"别让一个站小到
// 一忙就 502"，不是"不管账上还剩多少都先塞两个"。真机上撞过——预算 7 个，
// 因为每个新站都按地板塞 2 个，塞到 4 个隔离站、合计 9 个，超了快三成。
func sisoChildren(phpVer string) (int, error) {
	budget := sisoPoolBudget(phpVer, 1)
	allocated, existing := sisoAllocatedChildren()
	if budget > 0 && allocated >= budget {
		return 0, fmt.Errorf("这台机器按内存只养得起 %d 个 PHP 进程，现在独立身份的站已经把份额占满了（已占 %d 个）。"+
			"这个站要么去掉「独立运行身份」再建一次，要么先删掉不用的独立站", budget, allocated)
	}
	return sisoChildrenPlan(budget, allocated, existing), nil
}

// sisoRenderPool 一个池的全文。
//
// sockPath 由调用方传：socket 在哪取决于这个版本的装法，函数自己推不出上下文。
// owner/group 是 nginx 的用户组：socket 得让 nginx 连得上，所以 listen.owner
// 必须给它，mode 0660 也只放给这个组。池自己跑的 user 是 sw_<站>，跟 nginx
// 不是一个身份——这正是隔离的意义。
func sisoRenderPool(siteName, sockPath, root, nginxUser, nginxGroup string, children int) string {
	key := sisoKey(siteName)
	userName := sisoUserPrefix + key
	tmpDir := sisoSiteTmpDir(siteName)
	logDir := sisoSiteLogDir(siteName)
	logFile := sisoSitePHPErrorLog(siteName)
	return "; 由三亿控云面板生成，删站时会一起带走。别手改，改站点设置会覆盖它。\n" +
		"[" + sisoPoolName(siteName) + "]\n" +
		"user = " + userName + "\n" +
		"group = " + userName + "\n" +
		"listen = " + sockPath + "\n" +
		"listen.owner = " + nginxUser + "\n" +
		"listen.group = " + nginxGroup + "\n" +
		"listen.mode = 0660\n" +
		// ondemand：来请求才起进程，闲下来就退。小机器上这一条比 dynamic 省得多，
		// 而且跟容量账里"常驻只算启动时分配的那些"的口径一致。
		"pm = ondemand\n" +
		"pm.max_children = " + strconv.Itoa(children) + "\n" +
		"pm.process_idle_timeout = 10s\n" +
		"pm.max_requests = 500\n" +
		// 只能碰自己的目录和自己的临时目录。别的站目录压根不在白名单里，
		// 就算代码里写死 /www/wwwroot/别人站/wp-config.php 也读不出来。
		// 临时目录也各是各的：共用 /tmp 时上传的临时文件落在大家都能列的地方，
		// 隔离只做了一半。
		// 日志目录也要放行：open_basedir 管的是 PHP 的文件操作，error_log 写不进去
		// 就等于没有日志。这个目录 0700、属主是站点自己，别的站进不来。
		"php_admin_value[open_basedir] = " + root + ":" + tmpDir + ":" + logDir + "\n" +
		"php_admin_value[upload_tmp_dir] = " + tmpDir + "\n" +
		"php_admin_value[sys_temp_dir] = " + tmpDir + "\n" +
		"php_admin_value[session.save_path] = " + tmpDir + "\n" +
		// PHP 自己的报错（Fatal error、Warning）落到这个站自己的文件里，
		// 面板「网站日志 → PHP 报错」直接能看，不用登服务器翻全局日志。
		"php_admin_value[error_log] = " + logFile + "\n" +
		"php_admin_flag[log_errors] = on" +
		// 命令执行类函数全禁。这一行是 php_admin_value，子目录里的 .user.ini
		// 和代码里的 ini_set 都改不掉它——要放宽必须登服务器改池文件。
		// 注意它会整个覆盖 php.ini 里原有的 disable_functions（admin 值不叠加），
		// 所以这里必须把该禁的都写全，不能指望系统默认还留着什么。
		"\nphp_admin_value[disable_functions] = " + sisoDisabledFunctions +
		// 只让 FPM 认 .php 这一个扩展名。不设这一行（默认 .php/.phar/.phtml 都认），
		// 有人把木马命名成 shell.phar 传上来，nginx 那边一个配置没兜住就直接执行了。
		// 有了它，非 .php 的请求 FPM 当场回 403，既不执行也不会把源码吐出来。
		"\nsecurity.limit_extensions = .php" +
		"\ncatch_workers_output = yes\n"
}

// sisoEnsureUser 建这个站的系统用户。已经有了就直接过（重复建站、重发配置都会走到）。
func sisoEnsureUser(siteName string) error {
	name := sisoUserName(siteName)
	if u, err := sisoLookup(name); err == nil && u != nil {
		return nil
	}
	out, code, err := appSvcRun("useradd", "--system", "--no-create-home",
		"--shell", "/usr/sbin/nologin", "--comment", "三亿控云站点 "+siteName, name)
	if err != nil || code != 0 {
		return fmt.Errorf("建站点专用用户 %s 失败：%s", name, firstLine(out))
	}
	return nil
}

// sisoRemoveUser 删站时把这个用户一起带走。它没有家目录、没有登录能力，删了不留东西。
func sisoRemoveUser(siteName string) {
	_, _, _ = appSvcRun("userdel", sisoUserName(siteName))
}

// sisoReload 让 php-fpm 认一遍池目录。
//
// 用 reload 不用 restart：reload 会让 master 重新读池文件、新池开始监听，
// 已经在跑的 worker 把手上的请求做完再退。restart 会把所有站正在处理的请求
// 一起掐断——为一个新站去断别人的站，不能这么干。
func sisoReload(ver string) error {
	svc := detectPHPService(ver)
	if svc == "" {
		// 找不到带版本的服务名就试通用的；两个都没有，池写进去了也没人读
		svc = "php-fpm"
	}
	out, code, err := appSvcSystemctl("reload", svc)
	if err != nil || code != 0 {
		return fmt.Errorf("php-fpm 没重新加载（%s）：%s", svc, firstLine(out))
	}
	return nil
}

// sisoInstall 把一个站装成独立池。失败要把已经做了一半的东西撤回，
// 不能留个"用户建了、池没生效"的半吊子状态。
func sisoInstall(siteName, root, phpVer string) error {
	if !appSvcSystemdReady() {
		return fmt.Errorf("这台机器没有在跑 systemd，管不了 php-fpm 的池")
	}
	poolDir := sisoPoolDirFn(phpVer)
	sockDir := sisoSockDirFn(phpVer)
	if poolDir == "" {
		// 探测不到就不写。写错目录会让那个 master 启动失败，整机 PHP 一起完蛋，
		// 比"这个站没隔离"严重得多。
		return fmt.Errorf("这台机器的 PHP %s 面板认不出装在哪（找不到它的 socket），不敢往里放池文件。"+
			"这个站先别勾「独立运行身份」再建一次", phpVer)
	}
	// 先算账再动手：预算不够、目录认不出这些"会拒"的判断，全部放在
	// 建账号之前。反过来的话账号已经建好了却被拒，机器上就多一个没人用的
	// 系统账号——用户看不见，也不会去清。
	children, cerr := sisoChildren(phpVer)
	if cerr != nil {
		return cerr
	}
	if err := sisoEnsureUser(siteName); err != nil {
		return err
	}
	// 私有临时目录。父目录必须 0711："能进、不能列"——0710 会让别的站进不去
	// 也算安全，但 0700 是灾难：父目录没有 x 位，站点用户连自己的子目录都进不去，
	// 症状是上传、session、什么临时文件全失败，报错还只说"临时目录不可写"。
	tmpDir := sisoSiteTmpDir(siteName)
	if err := sisoMakeTmpDir(siteName); err != nil {
		sisoRemoveUser(siteName)
		return err
	}
	// 日志目录和临时目录一起撤：留着就是个没人管、用户也看不见的空目录。
	if err := sisoMakeLogDir(siteName); err != nil {
		_ = os.RemoveAll(tmpDir)
		sisoRemoveUser(siteName)
		return err
	}
	// 后面任何一步失败，这两个目录跟着撤。
	tmpKeep := false
	defer func() {
		if !tmpKeep {
			_ = os.RemoveAll(tmpDir)
			_ = os.RemoveAll(sisoSiteLogDir(siteName))
		}
	}()
	// socket 要让网页服务器连得上，所以这里问的是"网页服务器是谁"，不是"PHP 是谁"。
	// 两个身份已经分开了，问错就把 socket 交给 PHP 自己，nginx 连不上——全站 502。
	acc := webServerInfo()
	nginxUser, nginxGroup := "nginx", "nginx"
	if acc != nil {
		nginxUser = acc.Name
		nginxGroup = acc.Name
		// 组名和用户名不一定一样（nginx:www 这种），拿 gid 反查一次才靠得住
		if g, gerr := user.LookupGroupId(strconv.Itoa(acc.GID)); gerr == nil && g.Name != "" {
			nginxGroup = g.Name
		}
	}
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		return fmt.Errorf("建 socket 目录失败：%v", err)
	}
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		return fmt.Errorf("建池目录失败：%v", err)
	}
	body := sisoRenderPool(siteName, filepath.Join(sockDir, sisoPoolName(siteName)+".sock"),
		root, nginxUser, nginxGroup, children)
	path := filepath.Join(poolDir, sisoPoolName(siteName)+".conf")
	// 先写临时文件再改名：php-fpm 的 master 会定时扫池目录，读到写了一半的
	// 文件会当场报错，那时整台机器的 PHP 都受影响。
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil { // #nosec G306 -- 池文件 644 是 php-fpm 的常规要求，内容不含密钥
		return fmt.Errorf("池文件写不进去：%v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("池文件落地失败：%v", err)
	}
	if err := sisoReload(phpVer); err != nil {
		_ = os.Remove(path)
		sisoRemoveUser(siteName)
		return err
	}
	tmpKeep = true
	return nil
}

// sisoMakeTmpDir 给这个站建私有临时目录，交给它自己的身份，只有它自己能读写。
func sisoMakeTmpDir(siteName string) error {
	dir := sisoSiteTmpDir(siteName)
	if err := os.MkdirAll(sisoTmpRoot, 0o711); err != nil {
		return fmt.Errorf("建临时目录的根失败：%v", err)
	}
	// 根目录之前要是被建成 0700（老的、或者手工建的），这里顺手纠回来：
	// 不改的话站点用户进不去自己的目录，一切都写不了。
	if err := os.Chmod(sisoTmpRoot, 0o711); err != nil {
		return fmt.Errorf("临时目录根的权限设不住：%v", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("建站点临时目录失败：%v", err)
	}
	u, err := sisoLookup(sisoUserName(siteName))
	if err != nil || u == nil {
		return fmt.Errorf("找不到站点用户 %s", sisoUserName(siteName))
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return fmt.Errorf("站点用户 %s 的 uid/gid 读不出来", sisoUserName(siteName))
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		return fmt.Errorf("站点临时目录交不给 %s：%v", sisoUserName(siteName), err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("站点临时目录的权限设不住：%v", err)
	}
	return nil
}

// sisoMakeLogDir 建这个站的日志目录并交给站点用户。
// 权限跟临时目录同一套口径：根 0711（能进、不能列），子目录 0700。
// 日志里有文件路径、表名，让别的站列得出来也算泄露。
func sisoMakeLogDir(siteName string) error {
	dir := sisoSiteLogDir(siteName)
	if err := os.MkdirAll(sisoLogRoot, 0o711); err != nil {
		return fmt.Errorf("建日志目录的根失败：%v", err)
	}
	if err := os.Chmod(sisoLogRoot, 0o711); err != nil {
		return fmt.Errorf("日志目录根的权限设不住：%v", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("建站点日志目录失败：%v", err)
	}
	u, err := sisoLookup(sisoUserName(siteName))
	if err != nil || u == nil {
		return fmt.Errorf("找不到站点用户 %s", sisoUserName(siteName))
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return fmt.Errorf("站点用户 %s 的 uid/gid 读不出来", sisoUserName(siteName))
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		return fmt.Errorf("站点日志目录交不给 %s：%v", sisoUserName(siteName), err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("站点日志目录的权限设不住：%v", err)
	}
	return nil
}

// sisoUninstall 删站时把池和用户一起撤掉。
// 池文件先删、再 reload：reload 之后 php-fpm 才真的不管这个站了。
//
// 扫所有装法目录删，不只按当前版本算：改过 PHP 版本、换过装法之后，
// 旧目录里可能还留着同名池，那是个没人管但还在吃预算的僵尸。
func sisoUninstall(siteName, phpVer string) error {
	var bad []string
	removed := false
	for _, p := range sisoFoundPools(siteName) {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			bad = append(bad, "池文件没删掉")
			continue
		}
		removed = true
	}
	if removed {
		if err := sisoReload(phpVer); err != nil {
			bad = append(bad, err.Error())
		}
	}
	// socket 是 php-fpm 自己建的，池没了它会被收走；这里兜一下没走的。
	// 只在 socket 真正所在的目录里找——池目录里根本没有 .sock，
	// 在那儿循环一遍纯属白跑。
	if sockDir := sisoSockDirFn(phpVer); sockDir != "" {
		_ = os.Remove(filepath.Join(sockDir, sisoPoolName(siteName)+".sock"))
	}
	// 私有临时目录、日志目录跟着站一起走。留着就是个没人认、也进不去的空目录。
	_ = os.RemoveAll(sisoSiteTmpDir(siteName))
	_ = os.RemoveAll(sisoSiteLogDir(siteName))
	sisoRemoveUser(siteName)
	if len(bad) > 0 {
		return fmt.Errorf("%s", strings.Join(bad, "、"))
	}
	return nil
}

// sisoRebind 站点换了 PHP 版本，把它那套独立身份搬到新版本上。
//
// 为什么必须有这一步：池文件是按版本放在不同目录里的（/etc/php/8.3/fpm/pool.d
// 和 /etc/php/8.4/fpm/pool.d 是两处）。只改台账里的版本号，配置里的 socket
// 就会指向新版本目录下一个没人听的 sock——站点当场 502，页面上还写着"独立运行"，
// 报错只说上游不可用，从界面完全看不出是版本换过。
func sisoRebind(siteName, root, oldVer, newVer string) error {
	if newVer == "" || oldVer == newVer {
		return nil
	}
	if !sisoInstalled(siteName) {
		return nil // 本来就没有池，按普通站处理
	}
	// 先在新版本上建池：这一步失败就原样退回去，站点还在旧版本上正常跑，
	// 不能出现"旧池删了、新池没建起来"的空窗。
	if err := sisoInstall(siteName, root, newVer); err != nil {
		return err
	}
	// 新池已经在跑（sisoInstall 里 reload 过），再清掉其他版本目录里的旧池。
	want := sisoPoolPath(siteName, newVer)
	for _, p := range sisoFoundPools(siteName) {
		if p == want {
			continue
		}
		_ = os.Remove(p)
	}
	if oldVer != "" {
		_ = sisoReload(oldVer) // 让老版本那个 master 放开这个池
	}
	return nil
}

// sisoDropPool 站点把 PHP 关掉了：独立身份没有代码可跑，整套撤掉。
//
// 撤完必须把目录属主交回 nginx：sisoUninstall 会把 sw_<站名> 这个系统用户删了，
// 目录上留着的属主就成了一个不存在的 uid，nginx 读不到，站点从"能开"变成 404。
func sisoDropPool(siteName, phpVer, root string) error {
	if !sisoInstalled(siteName) {
		return nil
	}
	if err := sisoUninstall(siteName, phpVer); err != nil {
		return err
	}
	if root != "" {
		_ = chownWebTree(root)
	}
	return nil
}

// sisoOwnTree 把整棵站点目录交给这个站的用户，属组给 nginx。
//
// 目录 750：属主（PHP）能进能改，属组（nginx）能进能读；其他人一律进不来。
// 文件 640：PHP 读写，nginx 只读。这比原来 755/644 收了一档——
// 原来"谁都能读"是共享一个用户时代留下的，现在不需要了。
//
// 符号链接不跟进去改（Lchown），不能因为站里放了条链接就把别人目录的属主改掉。
func sisoOwnTree(root, siteName string) error {
	// 目录都不在，就没"交属主"这回事。以前这里会静默成功：
	// WalkDir 对不存在的根只回调一次带错的项、而回调把它吞掉，
	// 于是一键改独立在缺目录的站上"成功了"，其实一个文件都没交过去。
	// 真相是站点打不开，而页面上写着独立。报出来，调用方自己决定是跳过还是拦。
	if !dirExists(root) {
		return fmt.Errorf("这个网站的目录在服务器上已经不在了（%s）", root)
	}
	u, err := sisoLookup(sisoUserName(siteName))
	if err != nil || u == nil {
		return fmt.Errorf("找不到站点用户 %s", sisoUserName(siteName))
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return fmt.Errorf("站点用户 %s 的 uid/gid 读不出来", sisoUserName(siteName))
	}
	// 属组给网页服务器：静态文件要靠它递出去。
	// 这里必须是 webServerInfo 而不是 webUserInfo：后者是 PHP 身份（共享池换上
	// 独立身份之后就不再是 nginx 了），把目录属组给 PHP 自己的组，等于让
	// "所有共用身份的站"又能读这一站，隔离就白做了。
	ngid := gid
	if acc := webServerInfo(); acc != nil {
		ngid = acc.GID
	}
	var firstErr error
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			// #nosec G122 -- Lchown 只改链接自己的属主，不跟进去
			if e := os.Lchown(p, uid, ngid); e != nil && firstErr == nil {
				firstErr = e
			}
			// 目录必须带 setgid 位（0o2750）。这不是讲究：php-fpm 的 umask 是 027，
			// 它建出来的文件是 0640、目录是 0750，而属组是它自己的组。不带 setgid，
			// 后台上传的图片属组就是 sw_站名，nginx 不在这个组里，图片当场 403——
			// 文件确实传上去了，前台显示破图，报错里一点看不出是权限。
			// 带 setgid 之后，PHP 在这棵树里建的文件和子目录属组自动是 nginx，
			// 而 PHP 进程本身不在 nginx 组里，读不到别的站的 640 文件，隔离还在。
			//
			// 注意必须写成 0o750|os.ModeSetgid，不能写 0o2750：Go 的特殊位在
			// FileMode 的高段，0o2750 那个 02000 会被 syscallMode 直接丢掉——
			// 看着写了 setgid，实际一点没设。单测就是在这上面栽出来的。
			if e := os.Chmod(p, 0o750|os.ModeSetgid); e != nil && firstErr == nil { // #nosec G122 -- 只对刚建的目录/文件改权限；属主用 Lchown 不跟链接，Chmod 改的是条目本身
				firstErr = e
			}
			return nil
		}
		// #nosec G122 -- 同上
		if e := os.Lchown(p, uid, ngid); e != nil && firstErr == nil {
			firstErr = e
		}
		if e := os.Chmod(p, 0o640); e != nil && firstErr == nil { // #nosec G122 -- 只对刚建的目录/文件改权限；属主用 Lchown 不跟链接，Chmod 改的是条目本身
			firstErr = e
		}
		return nil
	})
	if firstErr != nil {
		return fmt.Errorf("站点目录权限没改对：%v", firstErr)
	}
	return nil
}

// sisoInstalled 这个站的池现在在不在盘上。页面拿它显示"独立"还是"跟别人共用"。
func sisoInstalled(siteName string) bool {
	return len(sisoFoundPools(siteName)) > 0
}

// siteIsolatedLive 这个站"真的"跑在自己的身份上：台账勾了独立、开着 PHP、
// 盘上那个池文件也确实在。
//
// 为什么不能只判台账：搬机器、从备份恢复、有人手工删过 /etc 里的池文件，
// 这些情况下 Isolated 还是 1，池却早没了。只判台账的话，界面写着"独立运行"、
// 用户当成"已经隔离安全了"，实际代码跟别人一个身份——比不隔离更糟。
// 列表显示、配置里的 socket、目录属主，三处必须用同一个口径。
func siteIsolatedLive(s Site) bool {
	return s.Isolated == 1 && s.PHPEnabled == 1 && sisoInstalled(s.Name)
}

// sitePHPSock 一个站该用哪个 PHP socket。
//
// 隔离过的站用自己的 socket，其余用全局那个。所有"重新生成站点配置"的地方
// 都必须走这个函数——漏一处，那个路径重发一次配置就把站点悄悄退回了共享池，
// 页面上还写着"独立"，等于撒谎。
//
// 判断必须看盘上的池文件在不在（siteIsolatedLive），不能只看台账的 Isolated：
// 池被手工删掉、装池那一步 reload 失败被回滚（台账却已经落了 Isolated=1）、
// 或者换了 PHP 版本导致旧版本的池没跟着重建，这些情况下台账都还写着"独立"，
// 而 socket 后面根本没人听——配置指过去就是整站 502，报错只说"上游不可用"，
// 从界面完全看不出是隔离没装成。
func sitePHPSock(s Site) string {
	if siteIsolatedLive(s) {
		if p := sisoSockPath(s.Name, s.PHPVersion); p != "" {
			return p
		}
	}
	return phpSocketFor(s.PHPVersion)
}

// chownSiteTree 把一棵树交给"这个站真正的运行身份"。
//
// 以前所有地方都直接调 chownWebTree，一律交给 nginx。隔离站 PHP 跑的是
// sw_<站名>，被改回 nginx 之后 PHP 就读不了、也写不了自己的文件——
// 症状是后台传图、装插件、更新主题全报"无法创建目录"，从报错完全看不出是权限。
//
// 判断依据用池文件在不在，不去查台账：池在 = 这个站真的隔离运行着。
// 这样不用担心调用方有没有持锁、台账是不是最新。
func chownSiteTree(siteName, root string) error {
	if siteName != "" && sisoInstalled(siteName) {
		return sisoOwnTree(root, siteName)
	}
	return chownWebTree(root)
}

// chownSiteFile 单个文件版，用在只写了 index.html 这种场景。
func chownSiteFile(siteName, p string) {
	if siteName != "" && sisoInstalled(siteName) {
		if u, err := sisoLookup(sisoUserName(siteName)); err == nil && u != nil {
			uid, e1 := strconv.Atoi(u.Uid)
			gid, e2 := strconv.Atoi(u.Gid)
			if e1 == nil && e2 == nil {
				ngid := gid
				if acc := webServerInfo(); acc != nil {
					ngid = acc.GID
				}
				_ = os.Lchown(p, uid, ngid)
				_ = os.Chmod(p, 0o640)
				return
			}
		}
	}
	chownWeb(p)
}

// siteRunUser 这个站的 PHP 真实跑在哪个用户下。
//
// 隔离站是 sw_<站名>，其余是 nginx。凡是"用网站身份试一下能不能写/能不能读"
// 的检查都必须用它——拿 nginx 去试一个隔离站，会得出"能写"的假结论，
// 而用户后台上传照样报错。
func siteRunUser(siteName string) string {
	if siteName != "" && sisoInstalled(siteName) {
		return sisoUserName(siteName)
	}
	if a := webUserInfo(); a != nil {
		return a.Name
	}
	return ""
}

// sisoRepairOnBoot 台账勾了独立、这台机器上却没有对应的池，把池建回来。
//
// 什么时候会这样：搬机器、从备份恢复台账（备份里只有站点文件，没有 /etc 里的池）、
// 有人手工删过池文件。不修的话，站能打开（sitePHPSock 会退回共享池），但用户以为
// 它隔离着——"看着安全、实际没有"比明说没有更糟。
//
// 启动时跑一遍，有池的站只做一次目录扫描，成本很低。建不起来不挡启动：
// 机器上没装 PHP、预算已满都可能失败，日志里留一句，站照常能开。
func sisoRepairOnBoot() int {
	if DemoMode || db == nil {
		return 0
	}
	storeMu.RLock()
	sites := append([]Site(nil), db.Sites...)
	storeMu.RUnlock()
	fixed := 0
	for _, s := range sites {
		if s.Isolated != 1 || s.PHPEnabled != 1 || s.PHPVersion == "" || s.Name == "" {
			continue
		}
		if sisoInstalled(s.Name) {
			continue
		}
		root := siteDocRoot(s)
		if err := sisoInstall(s.Name, root, s.PHPVersion); err != nil {
			log.Printf("启动自检：%s 的独立运行环境没建起来：%v", s.Name, err)
			continue
		}
		if err := sisoOwnTree(root, s.Name); err != nil {
			log.Printf("启动自检：%s 的目录属主没交给它自己的身份：%v", s.Name, err)
		}
		fixed++
	}
	return fixed
}
