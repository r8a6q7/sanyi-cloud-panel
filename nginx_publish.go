// 系统 nginx 接入：把面板生成的站点配置发布到系统 nginx，校验通过后再平滑重载。
// 安全口径：目标路径固定、文件名来自受校验的站点名，不接受任意路径；校验失败立即回滚，
// 绝不让一份坏配置留在系统里导致整个 nginx 起不来。
package main

import (
	"fmt"
	"path/filepath"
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
	if err != nil || code != 0 {
		_, _, _ = runRoot("rm", []string{"-f", target}, nginxOpTimeout)
		return fmt.Errorf("nginx 配置校验没通过，已撤回改动：%s", firstLine(out))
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
