package main

// 没绑到任何站点的域名（别人随手指过来的、停用站的域名、直接拿 IP 访问），
// nginx 会交给"第一个 server 块"——那可能是某个客户的站。
// 结果就是串站：A 的域名打开看到 B 的网站。这里放一个兜底 server 挡住。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const defaultConfName = "default"

func renderDefaultConf() string {
	return "# 三亿控云 · 未绑定域名的兜底（自动生成，别手改）\n" +
		"server {\n" +
		"    listen 80 default_server;\n" +
		"    server_name sanyi-unbound.invalid;\n" +
		"    charset utf-8;\n" +
		"    location /.well-known/acme-challenge/ {\n" +
		"        root " + filepath.Join(DataDir, "acme-webroot") + ";\n" +
		"    }\n" +
		"    location / {\n" +
		`        return 404 "三亿控云：这台机器上的网站要用自己的域名访问。` +
		`如果你是这个站的主人，先看看域名解析有没有指到这台机器。\n";` + "\n" +
		"    }\n" +
		"}\n"
}

// otherDefaultServerExists 别人已经声明过 default_server 就不插手，
// 两份 default_server 会让 nginx -t 直接失败，整台机器的站一起挂。
func otherDefaultServerExists() bool {
	if b, err := os.ReadFile("/etc/nginx/nginx.conf"); err == nil &&
		strings.Contains(string(b), "default_server") {
		return true
	}
	files, _ := filepath.Glob(filepath.Join(systemNginxConfDir, "*.conf"))
	for _, f := range files {
		if filepath.Base(f) == systemNginxPrefix+defaultConfName+".conf" {
			continue
		}
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "default_server") {
			return true
		}
	}
	return false
}

// ensureDefaultServer 兜底配置不在就装上。已经有了就什么都不做。
func ensureDefaultServer() (bool, error) {
	if DemoMode {
		return false, nil
	}
	// 早先的写法会生成 sanyi-sanyi-default.conf。先清掉：留着它，
	// 既会让"别人已经有 default_server"的检查误判，又会和新文件撞成
	// 两个 default_server，nginx -t 直接失败，全机的站一起挂。
	_ = os.Remove(systemNginxConf("sanyi-default"))
	if otherDefaultServerExists() {
		return false, nil
	}
	want := renderDefaultConf()
	local := filepath.Join(nginxConfDir(), defaultConfName+".conf")
	if cur, err := os.ReadFile(local); err == nil && string(cur) == want {
		// 本地已经是这一份了，确认系统里也在，不在就补发。
		if _, err := os.Stat(systemNginxConf(defaultConfName)); err == nil {
			return false, nil
		}
	}
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(local, []byte(want), 0o644); err != nil {
		return false, err
	}
	if err := publishNginx(defaultConfName, local); err != nil {
		return false, fmt.Errorf("%v", err)
	}
	return true, nil
}

// removeDefaultServer 关掉兜底（目前只在测试/切换时用得到）。
func removeDefaultServer() {
	_ = os.Remove(filepath.Join(nginxConfDir(), defaultConfName+".conf"))
	_ = unpublishNginx(defaultConfName)
}
