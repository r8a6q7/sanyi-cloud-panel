package panel

// 面板自己生成的站点配置，模板会长大。1.4.0 及更早的模板给纯静态站
// 没有写挡住 .php 的段，升级过来以后，老站上放个 config.php 就能被人
// 直接下载下来。这里在启动后补一次：只补面板自己生成的、缺这一段的配置，
// 手写的、别的工具的、已经完整的，一个都不动。

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// confMissingPHPGuard 判断一份站点配置是不是缺了 PHP 处理段。
//
// 两种写法都算"有"，不能只认老的那一种：模板升级成"上传目录禁执行 + try_files"
// 之后，正则从 `location ~ \.php$` 变成了 `location ~ [^/]\.(php|phtml|phar|php[0-9])$`。
// 只认老写法的话，新配置每一份都会被判成"缺段"，于是每次启动都把所有站点配置
// 重写一遍再 reload 一次 nginx——白白抖一次生产环境，日志里还天天报"补齐了 N 份"。
func confMissingPHPGuard(raw []byte) bool {
	s := string(raw)
	hasPHPBlock := strings.Contains(s, `location ~ \.php$`) || strings.Contains(s, `location ~* [^/]\.(php`)
	if !hasPHPBlock {
		return true
	}
	// 有 php 段还不够：老模板是"直接 fastcgi_pass"，少了 try_files 与上传目录拦截，
	// 只认"有没有 php 段"的话，存量站点永远补不上这两条（图片马、/a.jpg/x.php 照旧能打）。
	if strings.Contains(s, "fastcgi_pass") {
		if !strings.Contains(s, "try_files $fastcgi_script_name =404") {
			return true
		}
		if !strings.Contains(s, "wp-content/uploads") {
			return true
		}
	}
	return false
}

// confMissingLog 判断一份站点配置是不是缺了"记日志"那两行。
// 1.10.4 才有站点日志，从老版本升上来的站，配置是旧的，日志页会一直说
// "日志还没生成"，用户以为是坏了。启动时顺手补上。
// 日志目录都不可用的时候不折腾——补了也是空指令，还每回启动都重发一遍。
// confStaleConf 模板版本比面板里的旧（或者根本没有版本行）。
//
// 加这一段是因为模板会长：这次给站点补了静态缓存头，存量站那份还是老样子，
// 它们不会自己跟着变。以前每加一截就得再加一条"缺不缺"的判据，判据越攒越多、
// 越容易互相打脸；用一个版本号统一认，模板再动只改这个常量。
func confStaleConf(raw []byte) bool {
	return !strings.Contains(string(raw), siteConfVerMark)
}

func confMissingLog(raw []byte) bool {
	if !siteLogReady() {
		return false
	}
	return !strings.Contains(string(raw), "access_log")
}

// repairSiteConfs 补齐老配置，返回补了几个、失败几个。
func repairSiteConfs() (fixed int, failed int) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	return repairSiteConfsHeld()
}

// repairSiteConfsHeld 调用方必须已持有 storeMu（读锁或写锁都行）。
// 全局锁不可重入：持写锁的请求里再 RLock 会当场把整个面板锁死。
func repairSiteConfsHeld() (fixed int, failed int) {
	if DemoMode {
		return 0, 0
	}
	sites := append([]Site(nil), db.Sites...)

	for _, s := range sites {
		if s.Name == "" {
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		// #nosec G304 -- local 是「数据目录/nginx/站点名.conf」，站点名由 safeToken 把关（只认字母数字点横线下划线，纯点号也拒），下面第 122 行发出去之前还再核一遍
		raw, err := os.ReadFile(local)
		if err != nil {
			continue // 本地没有这份配置，不是面板管的，跳过
		}
		if !confMissingPHPGuard(raw) && !confMissingLog(raw) && !confStaleConf(raw) {
			continue
		}
		// 只认面板自己的文件头，别人放在同名位置的概不覆盖。
		if !strings.Contains(string(raw), "# 三亿控云生成") {
			continue
		}
		// 空域名就交给 renderNginxConf：它会写 server_name _ 并占 80 默认位。
		// 早先拿站点名顶替，等于给站编了个域名，默认位丢了、IP 访问 404。
		domain := s.Domain
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, err := renderNginxConf(s.Name, domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
		if err != nil {
			failed++
			continue
		}
		if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
			failed++
			continue
		}
		// 停用的站只改本地文件，别把它重新发布上线。
		if s.Status == 1 {
			if err := publishNginx(s.Name, local); err != nil {
				// 系统里没接上，本地也退回原样。否则下次启动会以为"已经是新配置"
				// 而跳过这一站，系统那份就永远差一段。
				_ = os.WriteFile(local, raw, 0o644) // #nosec G703 -- 同上，路径来自校验过的站点名，且写的是面板自己的配置目录
				failed++
				continue
			}
		}
		fixed++
	}
	return fixed, failed
}

// repairSiteConfsOnBoot 在开始接请求之前跑，避免和"改站"撞车。
func repairSiteConfsOnBoot() {
	if ok, err := ensureDefaultServer(); ok {
		log.Printf("启动自检：装上了未绑定域名的兜底页面（避免停用的站串到别人的站上）")
	} else if err != nil {
		log.Printf("启动自检：兜底页面没装上：%v", err)
	}
	// 应用托管的反代配置：台账里有、系统里没了（搬机、恢复备份、误删），照样补回来。
	// 这条就是一期验收里"面板重生成配置后反代还在"的落地方式。
	if afixed, afail := repairAppsConfs(); afixed > 0 || afail > 0 {
		log.Printf("启动自检：重发了 %d 份应用反代配置，%d 份没发成", afixed, afail)
		db.logOp("系统", "重发应用配置", fmt.Sprintf("重发 %d 份，失败 %d 份", afixed, afail))
	}
	// 有应用在跑，日志就全进 journald；journald 默认不限总量，程序崩了狂刷日志
	// 能把整台机器的盘吃满。给它加个上限（drop-in，不动系统原配置）。
	if len(db.Apps) > 0 {
		if size, wrote := ensureJournalCap(); wrote {
			log.Printf("启动自检：给系统日志加了总大小上限 %s（原来不限）", size)
			db.logOp("系统", "限制日志总量", "系统日志（journald）加了总大小上限 "+size+"，防止日志把盘吃满")
		}
	}

	made, mfail := ensureSiteConfs()
	if made > 0 || mfail > 0 {
		log.Printf("启动自检：补建了 %d 份缺失的站点配置，%d 份没建成", made, mfail)
		db.logOp("系统", "补建站点配置", fmt.Sprintf("补上 %d 份，失败 %d 份（台账里有、配置不在）", made, mfail))
	}
	// 站点出站压缩：一次装好对全机站点生效（含不是面板建的站）。
	if ok, perr := ensurePerfConf(); ok {
		log.Printf("启动自检：装上了站点压缩配置（省流量，nginx 已重载）")
		db.logOp("系统", "开启站点压缩", "装上了全局 gzip 配置，这台机器上所有站点都生效")
	} else if perr != nil {
		log.Printf("启动自检：站点压缩配置没装上：%v", perr)
	}
	// 独立运行环境要比补齐配置更早修：配置里写的 socket 得先有人听。
	if iso := sisoRepairOnBoot(); iso > 0 {
		log.Printf("启动自检：重建了 %d 个站点的独立运行环境", iso)
		db.logOp("系统", "重建独立运行环境", fmt.Sprintf("重建 %d 个（台账勾了独立、机器上没有池：搬机或恢复备份常见）", iso))
	}
	fixed, failed := repairSiteConfs()
	if fixed > 0 || failed > 0 {
		log.Printf("启动自检：补齐了 %d 份站点配置，%d 份没补成（老配置缺 .php 拦截段或站点日志）", fixed, failed)
		db.logOp("系统", "补齐站点配置", fmt.Sprintf("补上 %d 份，失败 %d 份（老配置缺 .php 拦截段或站点日志）", fixed, failed))
	}
	// 系统目录那份跟面板目录那份对不上（升级时发布半途失败、被手工改过、换机只恢复了
	// 数据目录）：以面板目录为准重发。排在"补老配置"后面——先补正文，再对系统，
	// 顺序反了会把刚补好的正文跟系统里的老文件判成不一致，白 reload 一次。
	if sfix, sfail := syncSystemConfs(); sfix > 0 || sfail > 0 {
		log.Printf("启动自检：把 %d 份站点配置重新发到系统 nginx，%d 份没发成", sfix, sfail)
		db.logOp("系统", "重发站点配置", fmt.Sprintf("重发 %d 份，失败 %d 份（系统目录里的那份和面板里的对不上）", sfix, sfail))
	}
}

// ensureSiteConfs 台账里有站、配置却不在了的，补一份。
// 恢复备份会把台账整份换掉，配置没跟着回来的时候，站就"在面板里、打不开"。
func ensureSiteConfs() (fixed int, failed int) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	return ensureSiteConfsHeld()
}

// ensureSiteConfsHeld 调用方必须已持有 storeMu。
// 恢复备份是从一个"已经握着全局写锁"的请求里调进来的（POST，中间件串行化写入），
// 这里再 RLock 就是自己等自己，面板当场全站卡死、只有重启能救。
func ensureSiteConfsHeld() (fixed int, failed int) {
	if DemoMode {
		return 0, 0
	}
	sites := append([]Site(nil), db.Sites...)

	for _, s := range sites {
		if s.Name == "" || !safeToken(s.Name) {
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		if raw, err := os.ReadFile(local); err == nil { // #nosec G304 -- 文件名来自配置目录列举，已过 safeToken
			// 本地这份要是面板自己生成的，就先拿台账重写一遍再谈发布。
			// 上一次发布失败会在本地留下一份"根本没生效"的配置（端口改了、系统里还是老样子），
			// 照它补发等于把错的又搬上去一次——真出过这种事：配置占住了面板自己的端口，
			// 面板启动时 listen 失败退出，用户在界面上什么都做不了，只能上 SSH 手删文件。
			if strings.Contains(string(raw), "# 三亿控云生成") {
				domain := s.Domain
				conf, rerr := renderNginxConf(s.Name, domain, siteDocRoot(s), sitePortOf(s), s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
				if rerr == nil && string(raw) != conf {
					if werr := os.WriteFile(local, []byte(conf), 0o644); werr == nil {
						raw = []byte(conf)
						if s.Status == 1 {
							if perr := publishNginx(s.Name, local); perr != nil {
								failed++
								continue
							}
						}
					}
				}
			}
			// 本地有配置，系统里没有，就照本地的补发一份。
			if _, err := os.Stat(systemNginxConf(s.Name)); err == nil {
				continue
			}
			if s.Status == 1 {
				if err := publishNginx(s.Name, local); err != nil {
					failed++
					continue
				}
			}
			fixed++
			continue
		}
		domain := s.Domain
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, err := renderNginxConf(s.Name, domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(s), Adv: s.Adv})
		if err != nil {
			failed++
			continue
		}
		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			failed++
			continue
		}
		if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
			failed++
			continue
		}
		if s.Status == 1 {
			if err := publishNginx(s.Name, local); err != nil {
				_ = os.Remove(local)
				failed++
				continue
			}
		}
		fixed++
	}
	return fixed, failed
}

// 系统 nginx 配置目录。单测里换成临时目录，别去动真机的 /etc。
var systemNginxConfDirFn = func() string { return systemNginxConfDir }

// rescuePanelPort 启动前最后一道保险：面板自己要监听的端口，如果被"面板自己发出去的
// 站点配置"占着，先把那个站点挪开，别让面板自己起不来。
//
// 这个死结真发生过：有人把站点端口改成面板端口 → 发布失败、本地配置却留着 8888 →
// 下次启动照本地补发到系统 nginx → nginx 抢走 8888 → 面板 listen 失败退出 →
// 用户打开面板一片空白，界面上没有任何地方能救他，只能上 SSH 手删文件。
func rescuePanelPort() {
	if DemoMode || Port <= 0 {
		return
	}
	// 这里不能只处理"端口此刻已经被占着"的情况。启动时面板还没开始监听，
	// nginx 也可能还没重载，端口就是空的——恰恰这时候最危险：紧接着补建配置
	// 会把本地那份发给 nginx，nginx 先绑上面板端口，面板再 listen 就失败退出，
	// 用户连界面都进不去。所以判断标准是"配置里要不要这个端口"。
	storeMu.Lock()
	defer storeMu.Unlock()

	handled := 0
	entries, err := os.ReadDir(nginxConfDir())
	if err != nil {
		entries = nil
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".conf")
		if !safeToken(name) {
			continue
		}
		local := filepath.Join(nginxConfDir(), e.Name())
		raw, rerr := os.ReadFile(local) // #nosec G304 -- 文件名来自配置目录列举，已过 safeToken
		if rerr != nil || !strings.Contains(string(raw), "# 三亿控云生成") {
			continue
		}
		if !portsContain(listenPortsOf(string(raw)), Port) {
			continue
		}
		idx := -1
		for i := range db.Sites {
			if db.Sites[i].Name == name {
				idx = i
				break
			}
		}
		if idx < 0 {
			// 台账里没有这个站：是以前删剩的残留，直接摘掉。
			_ = unpublishNginx(name)
			_ = os.Remove(local)
			log.Printf("启动自救：配置 %s 占着面板端口 %d，台账里也没有这个站，已摘掉", e.Name(), Port)
			handled++
			continue
		}
		s := &db.Sites[idx]
		// 台账端口正常（比如 8083），说明脏的只是本地文件，改回台账的端口就行；
		// 台账本身就是面板端口，才重新分配一个空的。
		want := sitePortOf(*s)
		if want == Port {
			want = pickFreeSitePort()
		}
		if want <= 0 || want == Port {
			log.Printf("启动自救：站点 %s 占着面板端口 %d，但没找到能用的端口，先跳过", name, Port)
			continue
		}
		domain := s.Domain
		conf, cerr := renderNginxConf(name, domain, siteDocRoot(*s), want, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW, Sock: sitePHPSock(*s), Adv: s.Adv})
		if cerr != nil {
			log.Printf("启动自救：站点 %s 的配置没能重新生成：%v", name, cerr)
			continue
		}
		if werr := os.WriteFile(local, []byte(conf), 0o644); werr != nil {
			log.Printf("启动自救：站点 %s 的本地配置写不进去：%v", name, werr)
			continue
		}
		s.Port = want
		if s.Status == 1 {
			if perr := publishNginx(name, local); perr != nil {
				log.Printf("启动自救：站点 %s 挪到 %d 没成：%v", name, want, perr)
				continue
			}
		} else {
			_ = unpublishNginx(name)
		}
		handled++
		log.Printf("启动自救：站点 %s 原来占着面板端口 %d，已改到 %d，面板端口腾出来了", name, Port, want)
	}
	// 系统目录里还可能有面板本地已经没有的配置（删剩的、手工放过又忘了删的）。
	// 这类文件同样会抢面板端口，而且启动补建时压根看不到它们。
	if sysEntries, serr := os.ReadDir(systemNginxConfDirFn()); serr == nil {
		dirty := 0
		for _, e := range sysEntries {
			fn := e.Name()
			if e.IsDir() || !strings.HasPrefix(fn, systemNginxPrefix) || !strings.HasSuffix(fn, ".conf") {
				continue
			}
			stem := strings.TrimSuffix(strings.TrimPrefix(fn, systemNginxPrefix), ".conf")
			// 本地还有这份，说明是台账里的站，上面已经处理过了。
			if _, lerr := os.Stat(filepath.Join(nginxConfDir(), stem+".conf")); lerr == nil {
				continue
			}
			full := filepath.Join(systemNginxConfDirFn(), fn)
			data, rerr := os.ReadFile(full) // #nosec G304 -- 目录固定，文件名取自目录列举
			if rerr != nil || !portsContain(listenPortsOf(string(data)), Port) {
				continue
			}
			if _, code, rerr := runRoot("rm", []string{"-f", full}, nginxOpTimeout); rerr != nil || code != 0 {
				log.Printf("启动自救：系统里的残留配置 %s 占着面板端口 %d，但删不掉，得手工处理", fn, Port)
				continue
			}
			log.Printf("启动自救：系统里的残留配置 %s 占着面板端口 %d，已摘掉", fn, Port)
			dirty++
		}
		if dirty > 0 {
			if rerr := reloadNginx(); rerr != nil {
				log.Printf("启动自救：摘掉残留配置后重载 nginx 没成功：%v", rerr)
			}
			handled += dirty
		}
	}

	if handled > 0 {
		db.save()
		db.logOp("系统", "腾出面板端口", fmt.Sprintf("处理 %d 个站点配置，面板端口 %d", handled, Port))
	}
}

// portsContain 端口列表里有没有这个端口。
func portsContain(ports []int, want int) bool {
	for _, p := range ports {
		if p == want {
			return true
		}
	}
	return false
}

// syncSystemConfs 让系统 nginx 目录里的站点配置跟面板目录里那份对齐。
//
// 补的是"面板这边已经是最新的、系统那边还是老的/没了"这一种：升级时发布半途失败、
// 有人手工改过 /etc/nginx/conf.d 里的面板文件、换机后从备份只恢复了数据目录。
// 不补的话，面板的加固只写在数据目录里，机器上跑的还是老配置——看着改了，实际没生效。
//
// 只处理"台账里正常运行"的站；内容一样就跳过，不在启动时无谓地 reload nginx。
func syncSystemConfs() (fixed int, failed int) {
	if DemoMode {
		return 0, 0
	}
	storeMu.RLock()
	sites := append([]Site(nil), db.Sites...)
	storeMu.RUnlock()
	for _, s := range sites {
		if s.Name == "" || s.Status != 1 {
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		// #nosec G304 -- local 是「数据目录/nginx/站点名.conf」，站点名已由 safeToken 把关
		want, err := os.ReadFile(local)
		if err != nil {
			continue // ensureSiteConfs 负责"压根没有"的那种
		}
		// #nosec G304 -- 目标路径由固定目录 + 校验过的站点名拼出
		got, gerr := os.ReadFile(systemNginxConf(s.Name))
		if gerr == nil && bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
			continue
		}
		if perr := publishNginx(s.Name, local); perr != nil {
			failed++
			continue
		}
		fixed++
	}
	return fixed, failed
}
