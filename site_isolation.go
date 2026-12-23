package main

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
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	sisoUserPrefix = "sw_"
	sisoPoolPrefix = "sanyi-"
	sisoPoolDir    = "/etc/php-fpm.d"
	// 站级 socket 单独放一个子目录，不能直接摊在 /run/php-fpm/ 里：
	// 那块目录是"全局 PHP 的 socket 在哪"的探测范围，扫描逻辑取扫到的第一个 .sock
	// 当整机 PHP 的 socket。站级 socket 混进去，会让所有没隔离的站被指到某个站的池上
	// ——真机上就这么串过一次（plain 站的配置指到了 isotest 的 socket）。
	sisoSockDir = "/run/php-fpm/sanyi"
	// 单站的进程上限：ondemand 模式下这是天花板，闲着的时候一个都不留。
	// 上下都夹一下——太小了 WordPress 稍微一忙就 502，太大了等于一个站能吃掉整机。
	sisoMinChildren = 2
	sisoMaxChildren = 10
)

// 测试时要能换掉，别真去写 /etc
var (
	sisoPoolDirFn = func() string { return sisoPoolDir }
	sisoSockDirFn = func() string { return sisoSockDir }
	sisoLookup    = user.Lookup
	sisoTimeout   = 20 * time.Second
)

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

func sisoPoolPath(siteName string) string {
	return filepath.Join(sisoPoolDirFn(), sisoPoolName(siteName)+".conf")
}

// sisoSockPath 这个站的 PHP socket。nginx 的 fastcgi_pass 指的就是它。
func sisoSockPath(siteName string) string {
	return filepath.Join(sisoSockDirFn(), sisoPoolName(siteName)+".sock")
}

// sisoChildren 单站开几个进程。数从容量账来，不自己拍：
// 拍大了等于一个站能把整机内存吃干，拍小了 WordPress 一有并发就 502。
func sisoChildren() int {
	c := measureCapacity(0)
	n := c.SuggestMax
	if n < sisoMinChildren {
		n = sisoMinChildren
	}
	if n > sisoMaxChildren {
		n = sisoMaxChildren
	}
	return n
}

// sisoRenderPool 一个池的全文。
//
// owner/group 是 nginx 的用户组：socket 得让 nginx 连得上，所以 listen.owner
// 必须给它，mode 0660 也只放给这个组。池自己跑的 user 是 sw_<站>，跟 nginx
// 不是一个身份——这正是隔离的意义。
func sisoRenderPool(siteName, root, nginxUser, nginxGroup string, children int) string {
	key := sisoKey(siteName)
	userName := sisoUserPrefix + key
	return "; 由三亿控云面板生成，删站时会一起带走。别手改，改站点设置会覆盖它。\n" +
		"[" + sisoPoolName(siteName) + "]\n" +
		"user = " + userName + "\n" +
		"group = " + userName + "\n" +
		"listen = " + sisoSockPath(siteName) + "\n" +
		"listen.owner = " + nginxUser + "\n" +
		"listen.group = " + nginxGroup + "\n" +
		"listen.mode = 0660\n" +
		// ondemand：来请求才起进程，闲下来就退。小机器上这一条比 dynamic 省得多，
		// 而且跟容量账里"常驻只算启动时分配的那些"的口径一致。
		"pm = ondemand\n" +
		"pm.max_children = " + strconv.Itoa(children) + "\n" +
		"pm.process_idle_timeout = 10s\n" +
		"pm.max_requests = 500\n" +
		// 只能碰自己的目录和 /tmp。别的站目录压根不在白名单里，
		// 就算代码里写死 /www/wwwroot/别人站/wp-config.php 也读不出来。
		"php_admin_value[open_basedir] = " + root + ":/tmp\n" +
		"php_admin_value[upload_tmp_dir] = /tmp\n" +
		"php_admin_value[sys_temp_dir] = /tmp\n" +
		"php_admin_value[session.save_path] = /tmp\n" +
		"catch_workers_output = yes\n"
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
	if err := sisoEnsureUser(siteName); err != nil {
		return err
	}
	acc := webUserInfo()
	nginxUser, nginxGroup := "nginx", "nginx"
	if acc != nil {
		nginxUser = acc.Name
		nginxGroup = acc.Name
		// 组名和用户名不一定一样（nginx:www 这种），拿 gid 反查一次才靠得住
		if g, gerr := user.LookupGroupId(strconv.Itoa(acc.GID)); gerr == nil && g.Name != "" {
			nginxGroup = g.Name
		}
	}
	if err := os.MkdirAll(sisoSockDirFn(), 0o755); err != nil {
		return fmt.Errorf("建 socket 目录失败：%v", err)
	}
	if err := os.MkdirAll(sisoPoolDirFn(), 0o755); err != nil {
		return fmt.Errorf("建池目录失败：%v", err)
	}
	body := sisoRenderPool(siteName, root, nginxUser, nginxGroup, sisoChildren())
	path := sisoPoolPath(siteName)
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
	return nil
}

// sisoUninstall 删站时把池和用户一起撤掉。
// 池文件先删、再 reload：reload 之后 php-fpm 才真的不管这个站了。
func sisoUninstall(siteName, phpVer string) error {
	var bad []string
	path := sisoPoolPath(siteName)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		bad = append(bad, "池文件没删掉")
	}
	if err := sisoReload(phpVer); err != nil {
		bad = append(bad, err.Error())
	}
	// socket 是 php-fpm 自己建的，池没了它会被收走；这里兜一下没走的
	_ = os.Remove(sisoSockPath(siteName))
	sisoRemoveUser(siteName)
	if len(bad) > 0 {
		return fmt.Errorf("%s", strings.Join(bad, "、"))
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
	u, err := sisoLookup(sisoUserName(siteName))
	if err != nil || u == nil {
		return fmt.Errorf("找不到站点用户 %s", sisoUserName(siteName))
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return fmt.Errorf("站点用户 %s 的 uid/gid 读不出来", sisoUserName(siteName))
	}
	ngid := gid
	if acc := webUserInfo(); acc != nil {
		ngid = acc.GID // 属组给 nginx：静态文件要靠它递出去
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
			if e := os.Chmod(p, 0o750); e != nil && firstErr == nil {
				firstErr = e
			}
			return nil
		}
		// #nosec G122 -- 同上
		if e := os.Lchown(p, uid, ngid); e != nil && firstErr == nil {
			firstErr = e
		}
		if e := os.Chmod(p, 0o640); e != nil && firstErr == nil {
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
	_, err := os.Stat(sisoPoolPath(siteName))
	return err == nil
}

// sitePHPSock 一个站该用哪个 PHP socket。
//
// 隔离过的站用自己的 socket，其余用全局那个。所有"重新生成站点配置"的地方
// 都必须走这个函数——漏一处，那个路径重发一次配置就把站点悄悄退回了共享池，
// 页面上还写着"独立"，等于撒谎。
func sitePHPSock(s Site) string {
	if s.Isolated == 1 && s.PHPEnabled == 1 {
		return sisoSockPath(s.Name)
	}
	return phpSocketFor(s.PHPVersion)
}
