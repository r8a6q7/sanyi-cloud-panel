// 系统 nginx 接入：把面板生成的站点配置发布到系统 nginx，校验通过后再平滑重载。
// 安全口径：目标路径固定、文件名来自受校验的站点名，不接受任意路径；校验失败立即回滚，
// 绝不让一份坏配置留在系统里导致整个 nginx 起不来。
package panel

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// 系统 nginx 默认会 include /etc/nginx/conf.d/*.conf（Ubuntu/Debian 均如此）。
	systemNginxPrefix = "sanyi-"
	nginxOpTimeout    = 20 * time.Second
)

// systemNginxConfDir 是系统 nginx 的站点配置目录。
// 本来是 const，2026-12-20 改成 var：单测要把它指到临时目录去验
// "停用野站配置"那条路（真去改 /etc 既没权限也不该改）。生产启动后没人动它。
var systemNginxConfDir = "/etc/nginx/conf.d"

// systemNginxMainConf 是系统 nginx 的主配置文件，判"80 默认位归谁"要读它。
// 同样是 var：单测指到临时文件，真去读机器上那份既不该也没法控。
var systemNginxMainConf = "/etc/nginx/nginx.conf"

// systemNginxConf 站点在系统 nginx 里的配置文件绝对路径。
func systemNginxConf(name string) string {
	return filepath.Join(systemNginxConfDir, systemNginxPrefix+name+".conf")
}

// publishNginx 把已写到 DataDir/nginx 的站点配置发布到系统 nginx 并平滑重载。
// localConf 是面板目录里的配置文件，content 是配置正文（用于失败时给中文提示）。
func publishNginx(name, localConf string) error {
	target := systemNginxConf(name)
	// 备份文件名不能以 .conf 结尾：conf.d/*.conf 会被 include 进去，多一份就多一个坑。
	prev := target + ".sanyi-prev"

	// 0. 先把系统里现有的这份留个底。改站的时候这里就是老配置：
	//    新配置发不过去必须把老的放回原位，不能一删了之——内存里的 nginx 还跑着老配置，
	//    看着一切正常，但下一次任何重载一到，这个站就从系统配置里消失了，
	//    面板上还显示"运行中"，用户怎么刷都是 404。
	hadPrev := false
	if _, code, err := runRoot("cp", []string{"-p", target, prev}, nginxOpTimeout); err == nil && code == 0 {
		hadPrev = true
	} else {
		_, _, _ = runRoot("rm", []string{"-f", prev}, nginxOpTimeout) // 清掉可能残留的半份
	}
	undo := func() {
		if hadPrev {
			_, _, _ = runRoot("mv", []string{"-f", prev, target}, nginxOpTimeout)
			return
		}
		_, _, _ = runRoot("rm", []string{"-f", target}, nginxOpTimeout)
	}

	// 1. 复制到系统目录（root 写）。
	if _, code, err := runRoot("cp", []string{localConf, target}, nginxOpTimeout); err != nil || code != 0 {
		_, _, _ = runRoot("rm", []string{"-f", prev}, nginxOpTimeout)
		return fmt.Errorf("配置没写进系统 nginx，确认有 root 权限")
	}

	// 2. 校验配置；失败就把原先那份放回去，保留 nginx 原状。
	//    有一种失败能自己救：面板自己的兜底页正占着 80 默认位，而这份配置也要占
	//    （无域名站靠 IP 直接访问）。兜底是面板生成的文件，让它让位就过了。
	//    不能让用户去 conf.d 里给文件改名——他改完，面板下一次还会照样写回来，
	//    于是每建一个 80 站、每恢复一个站都得再改一遍。
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		if name != defaultConfName && isDuplicateDefaultServer(out) && panelDefaultHolds80() {
			if _, yerr := writeDefaultConf(false); yerr == nil {
				out, code, err = runRoot("nginx", []string{"-t"}, nginxOpTimeout)
			}
		}
		if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
			log.Printf("nginx -t 没通过（原始输出）：%s", firstLine(out))
			undo()
			return fmt.Errorf("nginx 配置校验没通过，已撤回改动：%s", explainNginxErr(out))
		}
	}

	// 3. 平滑重载，并且验真：reload 的退出码只说明"信号送到了"，
	//    端口被占、证书文件缺失这些真正的失败，只有 error.log 里才有。
	//    这一步不做，就会出现"面板说建好了、网站根本打不开"。
	// #nosec G304 -- localConf 由 safeToken 校验过的站点名拼出，越不出配置目录
	confBody, _ := os.ReadFile(localConf)
	if err := reloadNginxChecked(string(confBody)); err != nil {
		// 撤回刚发布的那份，老的放回去。留着坏配置，后面每一次配置变更都会跟着失败。
		undo()
		return err
	}
	if hadPrev {
		_, _, _ = runRoot("rm", []string{"-f", prev}, nginxOpTimeout)
	}
	return nil
}

// restoreConfFile 把面板目录里的站点配置退回改动前的内容，原来没有这份就删掉。
// 发布失败时必须退：留一份没生效的配置在那儿，下次启动会照着它补发到系统，
// 错配置就这样被搬回去，严重时（比如端口改成了面板自己的）会把面板锁死。
func restoreConfFile(path string, prev []byte, prevErr error) {
	if prevErr == nil {
		_ = os.WriteFile(path, prev, 0o644) // #nosec G703 -- path 由站点名拼出，站点名进门前已过 safeToken，不含 / 和 ..
		return
	}
	_ = os.Remove(path)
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

// reloadNginx 平滑重载并验真。不知道配置正文时只核对错误日志，不核对端口。
func reloadNginx() error {
	return reloadNginxChecked("")
}

// reloadNginxChecked 重载 + 验真。conf 是刚发布的配置正文，传空表示不核对端口。
func reloadNginxChecked(conf string) error {
	mark := nginxLogMarkFn()
	if err := reloadNginxRaw(); err != nil {
		return err
	}
	// 单测环境（runRootHook 已被替身占用）没有真 nginx，也没有真日志：
	// 硬等时间、硬读 /var/log 只会让测试变慢和误报。
	if runRootHook != nil {
		return nil
	}
	return verifyNginxReload(mark, conf)
}

// reloadNginxRaw 只负责把信号送到：systemd 优先，容器里回退到 nginx -s reload。
// 它返回 nil 只说明"信号送出去了"，不代表配置生效——验真在 reloadNginxChecked 里。
func reloadNginxRaw() error {
	if _, code, err := runRoot("systemctl", []string{"reload", "nginx"}, nginxOpTimeout); err == nil && code == 0 {
		return nil
	}
	if _, code, err := runRoot("nginx", []string{"-s", "reload"}, nginxOpTimeout); err == nil && code == 0 {
		return nil
	}
	// 重载失败不代表配置坏了（可能 nginx 没在运行），给用户可执行的提示而不是假装成功。
	return fmt.Errorf("配置已就位，但 nginx 没在运行，启动它：先执行 nginx 或 systemctl start nginx")
}

// isDuplicateDefaultServer nginx -t 的报错是不是"两份配置抢同一个默认位"。
func isDuplicateDefaultServer(out string) bool {
	return strings.Contains(strings.ToLower(out), "duplicate default server")
}

// panelDefaultHolds80 面板自己那份兜底配置现在正占着 80 的默认位。
// 这种情况面板能自己让位，不该让用户去改文件名。
func panelDefaultHolds80() bool {
	b, err := os.ReadFile(systemNginxConf(defaultConfName)) // #nosec G304 -- 固定目录下的固定文件名
	if err != nil {
		return false
	}
	return confHasDefaultServer(string(b))
}

// explainNginxErr 把 nginx 那句英文翻成"出了什么事、怎么办"。
// 直接甩 "a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-mywp.conf"
// 给用户，等于什么都没说——他既不知道这是什么，也不知道该删哪个文件。
func explainNginxErr(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "duplicate default server"):
		return "有两份配置都抢着占 80 的默认位（谁拿 IP 直接访问，就打开谁）。面板自己的兜底页会自动让位，再点一次多半就过了；要是还不过，就是机器上还有别处留下的旧配置占着——把 /etc/nginx/conf.d 里 sanyi- 开头的那份不认识的配置改名加个 .off 后缀停掉再试"
	case strings.Contains(low, "cannot load certificate") || strings.Contains(low, "bio_new_file"):
		return "有个站点配置引用的证书文件已经不在了（重装面板后最常见）。把那个旧配置停掉，或者重新申请一次证书"
	case strings.Contains(low, "unknown directive"):
		return "这台机器的 nginx 版本太老，认不出配置里的某个写法。先把 nginx 升级到 1.18 以上再试"
	case strings.Contains(low, "no such file or directory"):
		return "配置里指向的目录或文件不存在，检查一下网站根目录还在不在"
	case strings.Contains(low, "address already in use"):
		return "端口被别的程序占着，换个端口或者先停掉占用的程序"
	case strings.Contains(low, "host not found in"):
		// 最常见的是 listen 后面写了不是端口号的东西，比如 listen abc;
		if f := confFileInErr(out); f != "" {
			return "服务器上有一份 nginx 配置写错了（listen 后面必须写端口号，不能写别的字），出问题的文件是 " + f + "。这份文件不属于这个网站，先把它改好或改名停掉再试"
		}
		return "服务器上有一份 nginx 配置写错了（listen 后面必须写端口号，不能写别的字），先把它改好再试"
	case strings.Contains(low, "invalid port") || strings.Contains(low, "invalid number of arguments in"):
		return "端口填得不对，只能是 1 到 65535 之间的数字，改一下再试"
	}
	// 实在认不出来的，也别把整段英文甩出去：告诉用户是哪份文件坏了、这一步已经撤回，
	// 原始报错同时写进面板日志，真有需要再去看。
	if f := confFileInErr(out); f != "" {
		return "nginx 不接受这份配置，问题出在 " + f + "。这一步已经撤回，网站还是原来的样子"
	}
	return "nginx 不接受这份配置，这一步已经撤回，网站还是原来的样子"
}

// 报错里带的配置文件名（可能还有行号），用来告诉用户"是哪个文件坏了"。
var confFileInErrRe = regexp.MustCompile(`(/[^\s:]*\.conf)(?::(\d+))?`)

func confFileInErr(out string) string {
	m := confFileInErrRe.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	if m[2] != "" {
		return m[1] + " 第 " + m[2] + " 行"
	}
	return m[1]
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
		conf, err := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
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
		conf, rerr := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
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
