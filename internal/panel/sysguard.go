package panel

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 「系统操作」的三档保护。
//
// 面板碰的东西分两类：它自己建的（站点、库、证书、备份），和机器上原本就有的
// （软件包、防火墙、nginx 主配置、别人早就在跑的站和库）。
//
// 只锁后一类。全锁的话，装到客户机器上就成了摆设——客户最怕的恰恰是"别乱动
// 我原有的东西"，而不是"别让我用面板"。
const (
	sysGuardKey      = "sys_guard"
	sysGuardFull     = "full"
	sysGuardConfirm  = "confirm"
	sysGuardReadonly = "readonly"
	sysGuardHdr      = "X-Sanyi-Confirm"
)

// 数据库自带的库，不算"外来的"。
var systemDBNames = map[string]bool{
	"information_schema": true,
	"mysql":              true,
	"performance_schema": true,
	"sys":                true,
}

// sysGuardMode 读设置。没设、或写了个不认识的值，都按"完全放开"，
// 这样老用户升级完行为一点不变，不会突然被锁住手脚。
func sysGuardMode() string {
	switch strings.ToLower(strings.TrimSpace(db.getSetting(sysGuardKey))) {
	case sysGuardConfirm:
		return sysGuardConfirm
	case sysGuardReadonly:
		return sysGuardReadonly
	default:
		return sysGuardFull
	}
}

// sysGuardGate 系统级操作的闸门，返回 true 才继续往下走。
//
//	full     直接放行
//	confirm  第一次回 code=2 让前端弹确认；带确认头再来才执行，并记一条日志
//	readonly 一律拒绝，并说清楚要去哪儿改
//
// 注意：闸门只挡"系统层"。建站、传文件、备份、开证书这些动的是面板自己的东西，
// 不从这里过。
// sysGuardModeFor 读模式设置。请求如果是"自己管锁"的那类（比如装软件的后台任务入口），
// 这里要自己拿一下读锁；否则外边全局写锁已经拿着了，再加锁就是自锁。
func sysGuardModeFor(r *http.Request) string {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	return sysGuardMode()
}

func sysGuardGate(w http.ResponseWriter, r *http.Request, action string) bool {
	switch sysGuardModeFor(r) {
	case sysGuardReadonly:
		failJSON(w, "这台机器设成了「只看不动」："+action+" 被挡住了。要用这个功能，先去「设置 → 系统操作保护」把模式改成「改前确认」或「完全放开」", 1)
		return false
	case sysGuardConfirm:
		if r.Header.Get(sysGuardHdr) != "1" {
			failJSON(w, "这台机器设成了「改前确认」。马上要"+action+"，确认要动吗？", 2)
			return false
		}
		// 用户点了头才走到这里，日志留痕：谁、什么时候、放行了哪一项
		// （sessionOf 在理论上的无会话路径会返回 nil，先取名字再记，别直接解引用）
		who := ""
		if s := sessionOf(r); s != nil {
			who = s.Username
		}
		if storeLockSelfManaged(r) {
			storeMu.Lock()
			db.logOp(who, "确认系统改动", action)
			storeMu.Unlock()
		} else {
			db.logOp(who, "确认系统改动", action)
		}
		return true
	}
	return true
}

// 真·站点配置才有这个：一个顶格（或带缩进）的 server { 块。
// 光看文件名会误判——/etc/nginx/conf.d 里还常躺着 php-fpm.conf 这类公共片段，
// 它们不是"别人的网站"，列出来只会让用户莫名其妙。
var nginxServerBlock = regexp.MustCompile(`(?m)^\s*server\s*\{`)

// scanExternalNginx 扫一个目录，挑出不是面板生成、且真的是站点配置的文件。
// 判据有两条：文件名不带 sanyi- 前缀；正文里有 server { 块。
func scanExternalNginx(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
			continue
		}
		if strings.HasPrefix(e.Name(), systemNginxPrefix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 -- 遍历的目录由程序内部配置给出，文件名来自 ReadDir
		if err != nil || !nginxServerBlock.Match(data) {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// externalNginxConfs 系统 nginx 里不归面板管的站点 = 别人的站。
func externalNginxConfs() []string {
	return scanExternalNginx(systemNginxConfDir)
}

// externalDatabases 真实存在、台账里没有的库 = 别人的库。
func externalDatabases() []string {
	real, err := realDatabaseNames()
	if err != nil {
		return []string{}
	}
	known := map[string]bool{}
	for _, d := range db.Dbs {
		if d.External {
			continue
		}
		known[d.Name] = true
	}
	out := []string{}
	for n := range real {
		if known[n] || systemDBNames[n] {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// apiGuardStatus 告诉前端"这台机器里有没有别人的东西"。
// 界面据此出提示条，设置页据此显示当前档位。
func apiGuardStatus(w http.ResponseWriter, r *http.Request) {
	sites := externalNginxConfs()
	dbs := externalDatabases()
	_, err := os.Stat(systemNginxConfDir)
	okJSON(w, map[string]any{
		"mode":           sysGuardMode(),
		"readonly":       readonlyOn(),
		"nginx_dir":      systemNginxConfDir,
		"nginx_ready":    err == nil,
		"external_sites": sites,
		"external_dbs":   dbs,
		"site_count":     len(sites),
		"db_count":       len(dbs),
	}, "ok")
}
