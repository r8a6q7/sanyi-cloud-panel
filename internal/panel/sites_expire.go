package panel

// 到期停站与恢复。
//
// 口径：不删一个文件、不改站点目录，只把系统里的 nginx 配置换成"已到期"提示页。
// 面板本地的真配置（DataDir/nginx/<name>.conf）原样留着，续费时重新发回去就恢复。
// 手动停用（SuspendedBy=manual）走的是原来的开关，这里不碰。

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// expiredPageDir 到期提示页目录。
// expiredPageDir 到期提示页的目录。
// 故意放在网站总根下、用点开头的目录，不放 DataDir：DataDir 是 0700，
// nginx 工作进程（普通用户）进不去，页面会读不出来变成 500。
// 点开头的目录不会被搬迁扫描和孤儿扫描当成一个网站。
func expiredPageDir() string { return filepath.Join(NginxWebRoot, ".sanyi-expired") }

// ensureExpiredPage 准备好提示页，返回目录。联系信息从设置里读，没设置就写"网站管理员"。
func ensureExpiredPage() (string, error) {
	dir := expiredPageDir()
	page := filepath.Join(dir, "index.html")
	if _, err := os.Stat(page); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	contact := strings.TrimSpace(db.getSetting("contact_phone"))
	if contact == "" {
		contact = "网站管理员"
	}
	html := `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>网站已到期</title>
<style>
  body { margin:0; font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;
    background:#f5f7fa; color:#1f2329; display:flex; min-height:100vh;
    align-items:center; justify-content:center; }
  .box { background:#fff; border:1px solid #e5e6eb; border-radius:14px;
    padding:40px 34px; max-width:420px; width:86%; text-align:center;
    box-shadow:0 8px 30px rgba(0,0,0,.06); }
  h1 { font-size:22px; margin:0 0 14px; }
  p { font-size:14.5px; color:#4e5969; line-height:1.8; margin:8px 0; }
  .contact { margin-top:18px; font-size:15px; color:#0f8f7a; font-weight:600; }
</style>
</head>
<body>
<div class="box">
  <h1>这个网站已经到期了</h1>
  <p>网站的文件都还在，没有丢，只是暂时打不开。</p>
  <p>续费之后马上恢复，跟原来一模一样。</p>
  <div class="contact">请联系：` + contact + `</div>
</div>
</body>
`
	if err := os.WriteFile(page, []byte(html), 0o644); err != nil {
		return "", err
	}
	return dir, nil
}

// renderExpiredConf 到期站点的 nginx 配置：端口、server_name 照旧，
// 根目录换成提示页，任何请求都落到那张提示页上。
func renderExpiredConf(s Site, pageDir string) string {
	serverName := strings.TrimSpace(s.Domain)
	listen := "    listen " + itoa(s.Port) + ";\n"
	if serverName == "" {
		serverName = "_"
		// 无域名 80 站原来占着默认位，到期页也得接住默认位，
		// 不然 IP 访问会落到别的站，客户看不到"已到期"。
		if s.Port == 80 && shouldBeDefault80(s.Name) {
			listen = "    listen 80 default_server;\n"
		}
	}
	return `server {
` + listen + `    server_name ` + serverName + `;
    root ` + pageDir + `;
    index index.html;
    location / {
        try_files $uri $uri/ /index.html;
    }
}
`
}

// suspendExpiredSite 把到期站点换成提示页。本地真配置不动。
func suspendExpiredSite(s *Site) error {
	pageDir, err := ensureExpiredPage()
	if err != nil {
		return err
	}
	// 临时文件放在面板配置目录，不覆盖真配置 <name>.conf。
	staged := filepath.Join(nginxConfDir(), s.Name+".expired.conf")
	body := renderExpiredConf(*s, pageDir)
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(staged, []byte(body), 0o644); err != nil {
		return err
	}
	target := systemNginxConf(s.Name)

	// 直接发布到期配置；失败时尝试把真配置发回去，别让系统里留个半份。
	if _, code, err := runRoot("cp", []string{staged, target}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("到期配置没写进系统 nginx，确认有 root 权限")
	}
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		// 校验不过：能恢复真配置就恢复，恢复不了就如实说。
		if rerr := publishNginx(s.Name, filepath.Join(nginxConfDir(), s.Name+".conf")); rerr != nil {
			return fmt.Errorf("到期配置校验没通过，而且真配置没放回去：%s", explainNginxErr(out))
		}
		return fmt.Errorf("到期配置校验没通过，已撤回：%s", explainNginxErr(out))
	}
	if err := reloadNginxChecked(body); err != nil {
		if rerr := publishNginx(s.Name, filepath.Join(nginxConfDir(), s.Name+".conf")); rerr != nil {
			return fmt.Errorf("到期配置重载失败，而且真配置没放回去：%v", err)
		}
		return err
	}
	_ = os.Remove(staged)
	s.SuspendedBy = "expired"
	log.Printf("到期停站：站点 %s（id=%d）已换成到期提示页，文件没动", s.Name, s.ID)
	return nil
}

// resumeExpiredSite 到期站点恢复：把面板本地真配置重新发回去。
func resumeExpiredSite(s *Site) error {
	localConf := filepath.Join(nginxConfDir(), s.Name+".conf")
	if _, err := os.Stat(localConf); err != nil {
		return fmt.Errorf("原来的站点配置找不到了，没法自动恢复，得照站点设置重建")
	}
	if err := publishNginx(s.Name, localConf); err != nil {
		return err
	}
	s.SuspendedBy = ""
	log.Printf("到期恢复：站点 %s（id=%d）已恢复", s.Name, s.ID)
	return nil
}

// runExpiryRound 一轮到期巡检：
//  1. 每个站按续费记录重算到期日（续费记录是真源）；
//  2. 到期且没停的 → 停；
//  3. 没到期但挂着"到期"标记的 → 恢复（续费后状态没更新的兜底）。
//
// 手动停用的站一律不碰。
func runExpiryRound() (suspended, resumed int) {
	today := time.Now()
	for i := range db.Sites {
		s := &db.Sites[i]
		if want := recomputeExpiry(s.ID); want != s.ExpiresAt {
			s.ExpiresAt = want
		}
		expired := siteIsExpired(*s, today)
		if expired && s.SuspendedBy == "" && s.Status == 1 {
			if err := suspendExpiredSite(s); err != nil {
				log.Printf("到期停站失败（站点 %s）：%v", s.Name, err)
				continue
			}
			suspended++
			continue
		}
		if !expired && s.SuspendedBy == "expired" {
			if err := resumeExpiredSite(s); err != nil {
				log.Printf("到期恢复失败（站点 %s）：%v", s.Name, err)
				continue
			}
			resumed++
		}
	}
	return suspended, resumed
}

// startExpiryLoop 到期巡检常驻：启动后先跑一轮，之后每 6 小时一轮。
// 到期当天最迟 6 小时内停掉，续费后最迟 6 小时内恢复（续费当场也会恢复，这只是兜底）。
func startExpiryLoop() {
	safeGo("到期巡检", func() {
		time.Sleep(20 * time.Second)
		oneRound := func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("到期巡检 panic，已跳过本轮：%v", r)
				}
			}()
			storeMu.Lock()
			defer storeMu.Unlock()
			suspended, resumed := runExpiryRound()
			db.save()
			if suspended > 0 || resumed > 0 {
				log.Printf("到期巡检：停了 %d 个、恢复了 %d 个", suspended, resumed)
			}
		}
		oneRound()
		for {
			time.Sleep(6 * time.Hour)
			oneRound()
		}
	})
}
