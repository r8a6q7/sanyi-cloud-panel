// 系统 nginx 接入：把面板生成的站点配置发布到系统 nginx，校验通过后再平滑重载。
// 安全口径：目标路径固定、文件名来自受校验的站点名，不接受任意路径；校验失败立即回滚，
// 绝不让一份坏配置留在系统里导致整个 nginx 起不来。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// 系统 nginx 默认会 include /etc/nginx/conf.d/*.conf（Ubuntu/Debian 均如此）。
	systemNginxConfDir = "/etc/nginx/conf.d"
	systemNginxPrefix  = "sanyi-"
	nginxOpTimeout     = 20 * time.Second
)

// systemNginxConf 站点在系统 nginx 里的配置文件绝对路径。
func systemNginxConf(name string) string {
	return filepath.Join(systemNginxConfDir, systemNginxPrefix+name+".conf")
}

// publishNginx 把已写到 DataDir/nginx 的站点配置发布到系统 nginx 并平滑重载。
// localConf 是面板目录里的配置文件，content 是配置正文（用于失败时给中文提示）。
func publishNginx(name, localConf string) error {
	target := systemNginxConf(name)

	// 1. 复制到系统目录（root 写）。
	if _, code, err := runRoot("cp", []string{localConf, target}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("配置没写进系统 nginx，确认有 root 权限")
	}

	// 2. 校验配置；失败就删掉刚放进去的文件并回滚，保留 nginx 原状。
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		_, _, _ = runRoot("rm", []string{"-f", target}, nginxOpTimeout)
		return fmt.Errorf("nginx 配置校验没通过，已撤回改动：%s", explainNginxErr(out))
	}

	// 3. 平滑重载，让新配置生效但不断开已有连接。
	if err := reloadNginx(); err != nil {
		return err
	}
	return nil
}

// unpublishNginx 从系统 nginx 移除站点配置并重载（删站/停用用）。
func unpublishNginx(name string) error {
	target := systemNginxConf(name)
	// 文件不在就当成功，避免重复删除报错。
	if _, code, err := runRoot("rm", []string{"-f", target}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("系统里的站点配置没删掉")
	}
	if _, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("移除后 nginx 校验没通过，先别继续")
	}
	return reloadNginx()
}

// reloadNginx 优先用 systemd 平滑重载；没有 systemd（容器）时回退到 nginx -s reload。
func reloadNginx() error {
	if _, code, err := runRoot("systemctl", []string{"reload", "nginx"}, nginxOpTimeout); err == nil && code == 0 {
		return nil
	}
	if _, code, err := runRoot("nginx", []string{"-s", "reload"}, nginxOpTimeout); err == nil && code == 0 {
		return nil
	}
	// 重载失败不代表配置坏了（可能 nginx 没在运行），给用户可执行的提示而不是假装成功。
	return fmt.Errorf("配置已就位，但 nginx 没在运行，启动它：先执行 nginx 或 systemctl start nginx")
}

// explainNginxErr 把 nginx 那句英文翻成"出了什么事、怎么办"。
// 直接甩 "a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-mywp.conf"
// 给用户，等于什么都没说——他既不知道这是什么，也不知道该删哪个文件。
func explainNginxErr(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "duplicate default server"):
		return "有两个站点在抢同一个 80 端口的默认位。多半是上一版面板留下的旧配置还占着（/etc/nginx/conf.d/ 里 sanyi-开头那个），把它的文件名加个 .off 后缀停掉再试"
	case strings.Contains(low, "cannot load certificate") || strings.Contains(low, "bio_new_file"):
		return "有个站点配置引用的证书文件已经不在了（重装面板后最常见）。把那个旧配置停掉，或者重新申请一次证书"
	case strings.Contains(low, "unknown directive"):
		return "这台机器的 nginx 版本太老，认不出配置里的某个写法。先把 nginx 升级到 1.18 以上再试"
	case strings.Contains(low, "no such file or directory"):
		return "配置里指向的目录或文件不存在，检查一下网站根目录还在不在"
	case strings.Contains(low, "address already in use"):
		return "端口被别的程序占着，换个端口或者先停掉占用的程序"
	}
	return firstLine(out)
}

// judgeNginxConf 判断 nginx -t 的结果到底是"配置真坏了"还是"这个环境测不了"。
// 非 root、容器里跑 nginx -t，常常因为写不了日志、绑不了 80 端口而退出非零，
// 但配置本身是好的。这种情况当成通过，不能拿它吓用户。
func judgeNginxConf(out string, runOK bool) (bool, string) {
	low := strings.ToLower(out)
	if runOK || strings.Contains(low, "test is successful") {
		return true, "配置校验通过"
	}
	if strings.Contains(low, "syntax is ok") &&
		(strings.Contains(low, "permission denied") || strings.Contains(low, "could not open error log")) {
		return true, "配置能读懂（当前身份测不了实际绑定，不影响使用）"
	}
	return false, explainNginxErr(out)
}

// firstLine 取一段输出的第一行，避免把整段英文日志甩给用户。
func firstLine(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			return s[:i]
		}
	}
	if len(s) > 160 {
		return s[:160]
	}
	return s
}

// refreshSiteConfsForDomain 证书换了、续了、删了之后，把这个域名的站点配置
// 重发一遍：证书是在配置里被引用的，光改台账，nginx 那边一点变化都没有。
func refreshSiteConfsForDomain(domain string) error {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return nil
	}
	var firstErr error
	for _, s := range db.Sites {
		// 用归一过的 d 比，别拿原始入参比：上游传进来的可能是
		// "WWW.Example.com "，多一个空格、大小写不同就整站匹配不上。
		if strings.ToLower(strings.TrimSpace(s.Domain)) != d {
			continue
		}
		if s.Name == "" || !safeToken(s.Name) {
			continue
		}
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, err := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW == 1})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("站点 %s 的配置写不进去：%v", s.Name, err)
			}
			continue
		}
		if s.Status == 1 {
			if err := publishNginx(s.Name, local); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// syncSiteConfsWithCerts 启动时对一遍账：配置里引用了证书、证书文件却没了
// （比如手工删了 ssl 目录），nginx -t 会直接失败，整机所有站一起起不来。
// 反过来，证书加了但配置没跟上，就是 https 打不开。两边都按现状重发。
func syncSiteConfsWithCerts() (fixed int) {
	if DemoMode {
		return 0
	}
	for _, s := range db.Sites {
		if s.Name == "" || !safeToken(s.Name) || strings.TrimSpace(s.Domain) == "" {
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		// #nosec G304 -- local 由 safeToken 校验过的站点名拼出（本文件 138 行就在做这件事），越不出配置目录
		raw, err := os.ReadFile(local)
		if err != nil {
			continue
		}
		hasTLS := strings.Contains(string(raw), "ssl_certificate")
		cp, _ := siteCertFor(s.Domain)
		if hasTLS == (cp != "") {
			continue
		}
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, rerr := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW == 1})
		if rerr != nil {
			continue
		}
		if werr := os.WriteFile(local, []byte(conf), 0o644); werr != nil {
			continue
		}
		if s.Status == 1 {
			if perr := publishNginx(s.Name, local); perr == nil {
				fixed++
			}
			continue
		}
		fixed++
	}
	return fixed
}
