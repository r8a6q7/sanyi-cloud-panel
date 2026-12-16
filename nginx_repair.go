package main

// 面板自己生成的站点配置，模板会长大。1.4.0 及更早的模板给纯静态站
// 没有写挡住 .php 的段，升级过来以后，老站上放个 config.php 就能被人
// 直接下载下来。这里在启动后补一次：只补面板自己生成的、缺这一段的配置，
// 手写的、别的工具的、已经完整的，一个都不动。

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// confMissingPHPGuard 判断一份站点配置是不是缺了 .php 处理段。
func confMissingPHPGuard(raw []byte) bool {
	return !strings.Contains(string(raw), `location ~ \.php$`)
}

// confMissingLog 判断一份站点配置是不是缺了"记日志"那两行。
// 1.10.4 才有站点日志，从老版本升上来的站，配置是旧的，日志页会一直说
// "日志还没生成"，用户以为是坏了。启动时顺手补上。
// 日志目录都不可用的时候不折腾——补了也是空指令，还每回启动都重发一遍。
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
		if !confMissingPHPGuard(raw) && !confMissingLog(raw) {
			continue
		}
		// 只认面板自己的文件头，别人放在同名位置的概不覆盖。
		if !strings.Contains(string(raw), "# 三亿控云生成") {
			continue
		}
		domain := s.Domain
		if domain == "" {
			domain = s.Name
		}
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, err := renderNginxConf(s.Name, domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW == 1})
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
	made, mfail := ensureSiteConfs()
	if made > 0 || mfail > 0 {
		log.Printf("启动自检：补建了 %d 份缺失的站点配置，%d 份没建成", made, mfail)
		db.logOp("系统", "补建站点配置", fmt.Sprintf("补上 %d 份，失败 %d 份（台账里有、配置不在）", made, mfail))
	}
	fixed, failed := repairSiteConfs()
	if fixed == 0 && failed == 0 {
		return
	}
	log.Printf("启动自检：补齐了 %d 份站点配置，%d 份没补成（老配置缺 .php 拦截段或站点日志）", fixed, failed)
	db.logOp("系统", "补齐站点配置", fmt.Sprintf("补上 %d 份，失败 %d 份（老配置缺 .php 拦截段或站点日志）", fixed, failed))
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
		if _, err := os.Stat(local); err == nil {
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
		if domain == "" {
			domain = s.Name
		}
		port := s.Port
		if port == 0 {
			port = 80
		}
		conf, err := renderNginxConf(s.Name, domain, siteDocRoot(s), port, s.PHPEnabled, s.PHPVersion, s.ForceHTTPS == 1, nginxOpts{PreferWWW: s.PreferWWW == 1})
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
