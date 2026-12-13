package main

// 面板自己生成的站点配置，模板会长大。1.4.0 及更早的模板给纯静态站
// 没有写挡住 .php 的段，升级过来以后，老站上放个 config.php 就能被人
// 直接下载下来。这里在启动后补一次：只补面板自己生成的、缺这一段的配置，
// 手写的、别的工具的、已经完整的，一个都不动。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// confMissingPHPGuard 判断一份站点配置是不是缺了 .php 处理段。
func confMissingPHPGuard(raw []byte) bool {
	return !strings.Contains(string(raw), `location ~ \.php$`)
}

// repairSiteConfs 补齐老配置，返回补了几个、失败几个。
func repairSiteConfs() (fixed int, failed int) {
	if DemoMode {
		return 0, 0
	}
	storeMu.RLock()
	sites := append([]Site(nil), db.Sites...)
	storeMu.RUnlock()

	for _, s := range sites {
		if s.Name == "" {
			continue
		}
		local := filepath.Join(nginxConfDir(), s.Name+".conf")
		raw, err := os.ReadFile(local)
		if err != nil {
			continue // 本地没有这份配置，不是面板管的，跳过
		}
		if !confMissingPHPGuard(raw) {
			continue
		}
		// 只认面板自己的文件头，别人放在同名位置的概不覆盖。
		if !strings.Contains(string(raw), "# 三亿控云生成") {
			continue
		}
		conf, err := renderNginxConf(s.Name, s.Domain, siteDocRoot(s), s.Port, s.PHPEnabled, s.PHPVersion)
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
				failed++
				continue
			}
		}
		fixed++
	}
	return fixed, failed
}

// repairSiteConfsAsync 等服务和 nginx 都静下来再补，不跟启动抢时间。
func repairSiteConfsAsync() {
	go func() {
		time.Sleep(5 * time.Second)
		fixed, failed := repairSiteConfs()
		if fixed == 0 && failed == 0 {
			return
		}
		fmt.Printf("启动自检：补齐了 %d 份站点配置，%d 份没补成\n", fixed, failed)
		db.logOp("系统", "补齐站点配置", fmt.Sprintf("补上 %d 份，失败 %d 份（老配置缺 .php 拦截段）", fixed, failed))
	}()
}
