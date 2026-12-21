package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// 站点文件到底该归谁：nginx 的 worker 和 php-fpm 用的是同一个系统用户。
// 以前这里是写死的 www-data，那是 Debian/Ubuntu 的习惯。旧面板用 www，OpenCloudOS 用 nginx，
// 两种主流环境上 chown 都会失败——一键装 WordPress 会卡在最后一步报"权限没改对"，
// 而站其实已经装好了，用户以为整个功能坏了。
type webAccount struct {
	Name string
	UID  int
	GID  int
}

var (
	webAccOnce sync.Once
	webAcc     *webAccount
)

func detectWebUser() *webAccount {
	var cands []string
	if v := strings.TrimSpace(os.Getenv("SANYI_WEB_USER")); v != "" {
		cands = append(cands, v)
	}
	// nginx 主配置的 user 指令最可信
	if b, err := os.ReadFile("/etc/nginx/nginx.conf"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ";"))
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "user" {
				cands = append(cands, f[1])
			}
		}
	}
	// php-fpm 池子里的 user = 才是真正落盘的那个人
	for _, glob := range []string{"/www/server/php/*/etc/php-fpm.d/*.conf", "/etc/php-fpm.d/*.conf", "/etc/php/*/fpm/pool.d/*.conf"} {
		paths, _ := filepath.Glob(glob)
		for _, p := range paths {
			b, err := os.ReadFile(p) // #nosec G304 -- p 来自上面写死的几组 Glob，不是用户给的
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(b), "\n") {
				f := strings.Fields(strings.TrimSpace(line))
				if len(f) == 3 && f[0] == "user" && f[1] == "=" {
					cands = append(cands, f[2])
				}
			}
		}
	}
	cands = append(cands, "www", "www-data", "nginx", "apache", "nobody")
	for _, name := range cands {
		u, err := user.Lookup(name)
		if err != nil {
			continue
		}
		uid, e1 := strconv.Atoi(u.Uid)
		gid, e2 := strconv.Atoi(u.Gid)
		if e1 != nil || e2 != nil {
			continue
		}
		return &webAccount{Name: name, UID: uid, GID: gid}
	}
	return nil
}

// webUserInfo 结果缓存：每次写文件都翻一遍配置太浪费。
func webUserInfo() *webAccount {
	webAccOnce.Do(func() { webAcc = detectWebUser() })
	return webAcc
}

// chownWeb 把单个路径交给 web 用户。失败不报：非 root、演示模式下本来就改不了，
// 不该因为改不了权限就把建站、上传这些操作一起搞失败。
func chownWeb(p string) {
	if a := webUserInfo(); a != nil {
		_ = os.Lchown(p, a.UID, a.GID)
	}
}

// inheritOwner 让新写的文件跟随它所在目录的属主。
// 面板以 root 落盘，写出来全是 root:root，PHP 就改不了自己的缓存和上传目录
// —— 典型症状是"WordPress 提示无法创建目录"。按父目录来，是为了不动那些
// 本来就该归 root 的路径（数据目录、系统配置）。
func inheritOwner(p string) {
	fi, err := os.Stat(filepath.Dir(p))
	if err != nil {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = os.Lchown(p, int(st.Uid), int(st.Gid))
}

// chownWebTree 递归把整棵树交给 web 用户（WordPress 装完用）。
// 找不到 web 用户时返回 nil：文件是 root 的，PHP 读得了、只是写不了，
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
