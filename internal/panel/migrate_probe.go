package panel

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// 旧面板的几个固定落点。写死而不做成可配置，是为了不给"读到别的目录"留口子。
	btPanelDir   = "/www/server/panel"
	btNginxBin   = "/www/server/nginx/sbin/nginx"
	btVhostDir   = "/www/server/panel/vhost/nginx"
	btRewriteDir = "/www/server/panel/vhost/rewrite"
	btBackupSite = "/www/backup/site"
	btBackupDB   = "/www/backup/database"

	// 一个站的伪静态规则超过这个长度就别内联了：nginx 的 location 块
	// 不会有这么长，多半是别的东西，硬塞进去只会让配置校验不过。
	maxRewriteBytes = 8192
)

// btEnv 这台机器上旧面板留下的痕迹。先看清楚现场再动手。
type btEnv struct {
	PanelAlive    bool   `json:"panel_alive"`    // 旧面板的进程还在跑（最危险）
	PanelLeftover bool   `json:"panel_leftover"` // 目录还在但进程没了，只是残留
	NginxAlive    bool   `json:"nginx_alive"`    // 旧面板自带的 nginx 还在（这个最要命）
	NginxOK       bool   `json:"nginx_ok"`       // 系统 nginx 可用，面板能发配置
	WebRoot       string `json:"web_root"`
	WebExists     bool   `json:"web_exists"`
	WebCount      int    `json:"web_count"`
	VhostCount    int    `json:"vhost_count"`
	Backups       int    `json:"backups"` // 旧面板备份目录里有多少个包
	Note          string `json:"note"`
	// Warn 是"某一项没读出来"的说明（比如数据库列表要 root 权限）。
	// 不写进 Note，是因为 Note 讲的是整体结论，混进去会让结论变糊。
	Warn string `json:"warn"`
}

var (
	// server_name a.com b.com www.a.com;
	btServerNameRe = regexp.MustCompile(`(?m)^\s*server_name\s+([^;]+);`)
	// 旧面板引 PHP 的两种写法：include enable-php-74.conf / fastcgi_pass unix:/tmp/php-cgi-74.sock
	btPHPEnableRe = regexp.MustCompile(`enable-php-(\d)(\d+)\.conf`)
	btPHPSockRe   = regexp.MustCompile(`php-cgi-(\d)(\d+)\.sock`)
	btPHPPathRe   = regexp.MustCompile(`/www/server/php/(\d)(\d+)/`)
	// wp-config.php 里的库配置。只认 define('DB_NAME', 'xxx') 这一种写法，
	// 变量当参数的情况（$table_prefix 那种）本来也不涉及库名。
	wpDBRe = regexp.MustCompile(`define\(\s*['"]DB_(NAME|USER|PASSWORD)['"]\s*,\s*['"]([^'"]*)['"]\s*\)`)
)

// probeBtEnv 先看清楚这台机器上有什么，再决定能不能接手。
func probeBtEnv() btEnv {
	e := btEnv{WebRoot: NginxWebRoot}
	// 只看目录在不在没用：旧面板卸了目录还留着，会让人以为永远接管不了。
	// 真正危险的是它还在跑——那才抢端口、抢 nginx 配置。
	if st, err := os.Stat(btPanelDir); err == nil && st.IsDir() {
		e.PanelLeftover = true
		e.PanelAlive = btProcessRunning()
	}
	if _, err := os.Stat(btNginxBin); err == nil {
		e.NginxAlive = true
	}
	e.NginxOK = nginxUsable()

	if ents, err := os.ReadDir(NginxWebRoot); err == nil {
		e.WebExists = true
		for _, it := range ents {
			if it.IsDir() && !strings.HasPrefix(it.Name(), ".") {
				e.WebCount++
			}
		}
	}
	if ents, err := os.ReadDir(btVhostDir); err == nil {
		for _, it := range ents {
			if strings.HasSuffix(it.Name(), ".conf") {
				e.VhostCount++
			}
		}
	}
	e.Backups = countBackupFiles(btBackupSite) + countBackupFiles(btBackupDB)

	switch {
	case e.PanelAlive:
		e.Note = "旧面板现在还在跑，它会跟三亿控云抢 80 端口和 nginx 配置。" +
			"先把它停掉：执行 /etc/init.d/bt stop，再刷新这页。这一步不做，接管了也是两边打架。"
	case e.NginxAlive:
		e.Note = "这台机器上还有旧面板自带的 nginx（/www/server/nginx）。两边同时跑会抢 80 端口，" +
			"接管前先停掉旧面板：执行 /etc/init.d/bt stop，再把旧面板的 nginx 停掉。"
	case !e.NginxOK && e.WebExists && e.WebCount > 0:
		e.Note = "网站文件在，但这台机器的 nginx 还没装好。先把 nginx 装起来，再回来接管。"
	case e.WebExists && e.WebCount > 0:
		e.Note = "看到 " + itoa(e.WebCount) + " 个网站目录，可以接管。接管只登记，不覆盖任何文件。"
	case e.Backups > 0:
		e.Note = "这台机器没有现成的网站目录，但旧面板备份目录里有 " + itoa(e.Backups) + " 个包，可以上传导入。"
	default:
		e.Note = "这台机器上没找到旧面板留下的网站或备份。如果你是从另一台机器搬，去下面的「传备份包」上传。"
	}
	return e
}

// btProcessRunning 旧面板的两个常驻进程在不在。
// 用 pgrep 而不是读端口：旧面板可以改端口，但进程名改不了。
func btProcessRunning() bool {
	out, code, err := runArgs("pgrep", []string{"-f", "BT-Panel|BT-Task"}, 3*time.Second)
	return err == nil && code == 0 && strings.TrimSpace(out) != ""
}

func countBackupFiles(dir string) int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, it := range ents {
		if it.IsDir() {
			continue
		}
		n++
	}
	return n
}

// nginxUsable 系统 nginx 能不能用。不能发配置的话，"接管"就是句空话。
func nginxUsable() bool {
	if !hasBin("nginx") {
		return false
	}
	_, code, err := runRoot("nginx", []string{"-v"}, nginxOpTimeout)
	return err == nil && code == 0
}

// btRootRe 抓 nginx 配置里的 root 指令。取第一个（server 级那个）就够。
var btRootRe = regexp.MustCompile(`(?m)^\s*root\s+([^;]+);`)

// btNameUnusable 这个 server_name 值能不能当域名用。
func btNameUnusable(f string) bool {
	f = strings.TrimSpace(f)
	if f == "" || f == "_" || f == "localhost" {
		return true
	}
	// 通配符、正则形式的 server_name 都不能直接搬
	return strings.ContainsAny(f, "*~^$\\/")
}

// btPHPVersionOf 从 nginx 配置里认 PHP 版本。三种写法都要认，
// 因为旧面板不同年份生成的配置不一样。
func btPHPVersionOf(raw []byte) string {
	for _, re := range []*regexp.Regexp{btPHPEnableRe, btPHPSockRe, btPHPPathRe} {
		if m := re.FindSubmatch(raw); m != nil {
			return string(m[1]) + "." + string(m[2])
		}
	}
	return ""
}

// resolvePHP 决定这个站接管后用哪个 PHP 版本。
//
// 扫描和接管都只走这一个函数——之前两边各写了一遍，结果页面上说"会用 8.3"、
// 真接管时又按原来的 8.2 去要 socket，直接失败。同一件事只能有一处实现。
func resolvePHP(name, root string) (usePHP bool, ver, note string) {
	_, rawVer, _, hasConf, _ := readBtVhost(name)
	usePHP = rawVer != ""
	// 有配置就听配置的：原来故意不跑 PHP 的站（纯静态、或者出于安全隔离），
	// 不能因为我们看见一个 index.php 就给它接上 PHP，那等于把攻击面凭空放大。
	// 只有找不到任何配置（旧配置已经删了）时，才退回去看目录。
	if !usePHP && !hasConf {
		usePHP = fileHasPHP(root)
	}
	if !usePHP {
		return false, "", ""
	}
	if rawVer == "" {
		v := firstRunningPHPVersion()
		if v == "" {
			return true, "", "这个站要用 PHP，但这台机器一个 PHP-FPM 都没跑"
		}
		return true, v, "原配置里没写 PHP 版本，接管后用本机默认的 " + v
	}
	if phpSocketFor(rawVer) == "" {
		v := firstRunningPHPVersion()
		if v == "" {
			return true, "", "原来跑 PHP " + rawVer + "，这台机器一个 PHP-FPM 都没跑，接管了会白屏"
		}
		return true, v, "原来跑 PHP " + rawVer + "，这台机器没有这个版本，接管后先用 " + v
	}
	return true, rawVer, ""
}

// hasBtRewrite 旧面板给这个站配过伪静态没有。配过的话接管时要把规则带过来，
// 否则 WordPress 首页能开、内页全 404——用户会以为搬迁把站搞坏了。
func hasBtRewrite(name string) bool {
	_, err := os.Stat(filepath.Join(btRewriteDir, name+".conf"))
	return err == nil
}

// btRewriteBlock 把旧面板的伪静态规则读出来。读不到返回空。
//
// 旧面板这个文件里就是一个完整的 location 块（WordPress 是 location / {...}），
// 所以拿回来是替换掉我们默认那个 location /，不是并排加——并排加就是
// "duplicate location"，nginx 直接不认。
func btRewriteBlock(name string) string {
	// 站名是从旧面板那边读来的，不是我们自己的台账：拼路径前先按面板的
	// 站名规则过一遍，带 ../ 的名字直接当"没有伪静态"处理。
	if !safeToken(name) {
		return ""
	}
	p := filepath.Join(btRewriteDir, name+".conf")
	if st, err := os.Stat(p); err != nil || st.Size() > maxRewriteBytes { // #nosec G703 -- 路径是旧面板伪静态目录 + 已过 safeToken 的站名
		return ""
	}
	raw, err := os.ReadFile(p) // #nosec G304,G703 -- 路径是旧面板伪静态目录 + 已过 safeToken 的站名
	if err != nil {
		return ""
	}
	if !rewriteUsable(string(raw)) {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// rewriteUsable 判断一段规则能不能原样内联进我们的 server 块。
//
// 只看两件事：有没有带 server 的整段配置（塞进去就嵌套了两个 server），
// 是不是长得离谱（nginx 的 location 块不会这么长）。
func rewriteUsable(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxRewriteBytes {
		return false
	}
	return !strings.Contains(s, "server {")
}

func looksLikeDomain(s string) bool {
	if !strings.Contains(s, ".") || len(s) < 4 || len(s) > 100 {
		return false
	}
	return safeToken(s)
}
