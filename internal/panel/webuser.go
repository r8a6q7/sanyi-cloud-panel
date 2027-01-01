package panel

// 站点文件到底该归谁：这台机器上有两个身份，别混成一个。
//
//   - 网页服务器（nginx）的身份：它只负责把文件递出去，所以只要"能读"。
//   - PHP 的身份：站点代码在这个身份下跑，要能读能写（上传、缓存、插件更新）。
//
// 这两个身份以前是一回事——PHP 池的 user 就是 nginx，于是站里被塞一句
// exec(...) 就继承了网页服务器的一切。2026-12-31 把共享池换成了独立身份
// sw_shared 之后，两者正式分开，代码里也就必须分开问：
//   要给"网页服务器能读"的，属组用 webServerInfo()；
//   要交"给站自己读写"的，属主用 webUserInfo()（= PHP 身份）。
// 混着用的后果很难看出来：隔离站的属组被给成 PHP 自己的组，等于这一站
// 和"所有共用身份的站"又能互相读了，隔离白做。
//
// 为什么不能写死 www-data：那是 Debian/Ubuntu 的习惯。旧面板用 www，
// OpenCloudOS 用 nginx，两种主流环境上 chown 都会失败——一键装 WordPress
// 会卡在最后一步报"权限没改对"，而站其实已经装好了，用户以为整个功能坏了。

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

type webAccount struct {
	Name string
	UID  int
	GID  int
}

var (
	webSrvOnce sync.Once
	webSrv     *webAccount
	phpAccOnce sync.Once
	phpAcc     *webAccount

	// 测试里换成假的，免得去读真机的 nginx.conf / 池目录。
	webSrvDetect = detectWebServerReal
	phpAccDetect = detectPHPUserReal
)

// 共享池文件名：不叫 www.conf 的装法很多（宝塔是 www.conf，Debian 也是），
// 所以不按文件名认，按"不是面板生成的那些"认，见 sharedPoolFiles。
func nginxUserFromConf(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ";"))
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "user" {
			return f[1]
		}
	}
	return ""
}

// lookupWeb 按名字查系统用户，查不到返回 nil。
func lookupWeb(name string) *webAccount {
	if name == "" {
		return nil
	}
	u, err := user.Lookup(name)
	if err != nil {
		return nil
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return nil
	}
	return &webAccount{Name: name, UID: uid, GID: gid}
}

// detectWebServerReal 网页服务器跑在哪个用户下。nginx 主配置的 user 指令最可信。
func detectWebServerReal() *webAccount {
	var cands []string
	if v := strings.TrimSpace(os.Getenv("SANYI_WEB_USER")); v != "" {
		cands = append(cands, v)
	}
	if b, err := os.ReadFile("/etc/nginx/nginx.conf"); err == nil {
		if n := nginxUserFromConf(string(b)); n != "" {
			cands = append(cands, n)
		}
	}
	cands = append(cands, "nginx", "www", "www-data", "apache", "nobody")
	for _, name := range cands {
		if a := lookupWeb(name); a != nil {
			return a
		}
	}
	return nil
}

// sharedPoolGlobs 共享池可能落在哪。测试里换成临时目录，别去翻真机的 /etc。
var sharedPoolGlobs = []string{
	"/etc/php-fpm.d/*.conf",
	"/etc/php/*/fpm/pool.d/*.conf",
	"/etc/opt/remi/php*/php-fpm.d/*.conf",
	"/www/server/php/*/etc/php-fpm.d/*.conf",
}

// sharedPoolFiles 这台机器上"共享池"的配置文件。
//
// 关键在排除：面板给隔离站生成的池一律叫 sanyi-<站名>.conf，那是"某个站自己的
// 身份"，不是共享身份。把它们算进来，读到的就是随机的某一个站——拿它的身份
// 去 chown 别的站，等于把两个站合并成一个身份。
func sharedPoolFiles() []string {
	var out []string
	seen := map[string]bool{}
	for _, g := range sharedPoolGlobs {
		paths, _ := filepath.Glob(g)
		for _, p := range paths {
			base := filepath.Base(p)
			if seen[p] || strings.HasPrefix(base, sisoPoolPrefix) || strings.HasSuffix(base, ".sanyi-bak") {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// poolUserOf 一个池文件里 user = 写的是谁，读不到回空。
func poolUserOf(path string) string {
	raw, err := readTextFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == "user" && f[1] == "=" {
			return f[2]
		}
	}
	return ""
}

// detectPHPUserReal PHP 代码跑在哪个用户下：以共享池文件为准。
//
// 为什么不看台账、不看站点池：共享池是"所有没隔离的站"共同的身份，
// 这件事的真相只在池文件里。读不到池（还没装 PHP）时退回网页服务器身份
// ——那时候也没有 PHP 要跑，退回去不会错。
func detectPHPUserReal() *webAccount {
	for _, p := range sharedPoolFiles() {
		if a := lookupWeb(poolUserOf(p)); a != nil {
			return a
		}
	}
	return webServerInfo()
}

// 结果缓存：每次写文件都翻一遍配置太浪费。
func webServerInfo() *webAccount {
	webSrvOnce.Do(func() { webSrv = webSrvDetect() })
	return webSrv
}

// webUserInfo 站点文件该交给谁——PHP 的身份。历史上它就是 nginx，
// 所以老代码全用这个函数，语义没变：交出去之后站里能读写。
func webUserInfo() *webAccount {
	phpAccOnce.Do(func() { phpAcc = phpAccDetect() })
	return phpAcc
}

// resetWebAccounts 改了池身份之后调一次。缓存不失效的话，页面后续几十秒
// 还在按老身份算属主，交出来的文件新身份写不了。
func resetWebAccounts() {
	webSrvOnce = sync.Once{}
	webSrv = nil
	phpAccOnce = sync.Once{}
	phpAcc = nil
}

// chownWeb 把单个路径交给 PHP 身份。失败不报：非 root、演示模式下本来就改不了，
// 不该因为改不了权限就把建站、上传这些操作一起搞失败。
func chownWeb(p string) {
	if a := webUserInfo(); a != nil {
		_ = os.Lchown(p, a.UID, a.GID)
	}
}

// inheritOwner 让新写的文件跟随它所在目录的属主。
// 面板以 root 落盘，写出来全是 root:root，PHP 就改不了自己的缓存和上传目录
// ——典型症状是"WordPress 提示无法创建目录"。按父目录来，是为了不动那些
// 本来就该归 root 的路径（数据目录、系统配置）。
func inheritOwner(p string) {
	fi, err := os.Stat(filepath.Dir(p)) // #nosec G703 -- p 是要落盘的站点路径，这里只取它的父目录
	if err != nil {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = os.Lchown(p, int(st.Uid), int(st.Gid))
}

// chownWebTree 递归把整棵树交给 PHP 身份（WordPress 装完用）。
// 找不到身份时返回 nil：文件是 root 的，PHP 读得了、只是写不了，
// 比整条安装流程报失败要好。
func chownWebTree(root string) error {
	a := webUserInfo()
	if a == nil {
		return nil
	}
	var firstErr error
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		// #nosec G122 -- 用的是 Lchown：改的是链接自己的属主，不跟进去改链接指向的东西；WalkDir 本身也不进符号链接目录
		if e := os.Lchown(p, a.UID, a.GID); e != nil && firstErr == nil {
			firstErr = e
		}
		return nil
	})
	if firstErr != nil {
		return fmt.Errorf("%s（web 用户 %s）", firstErr, a.Name)
	}
	return nil
}
