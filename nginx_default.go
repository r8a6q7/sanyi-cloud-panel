package main

// 没绑到任何站点的域名（别人随手指过来的、停用站的域名、直接拿 IP 访问），
// nginx 会交给"第一个 server 块"——那可能是某个客户的站。
// 结果就是串站：A 的域名打开看到 B 的网站。这里放一个兜底 server 挡住。
//
// 但小白用户常常没有域名，只拿得到服务器 IP。这种站必须能直接用 IP 打开，
// 所以当台账里存在"无域名 + 80 端口"的站时，那个站自己占用 80 的 default_server，
// 兜底页主动让位（不带 default_server），否则两个 default_server 会让 nginx -t 直接失败。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const defaultConfName = "default"

// unboundSite80Name 台账里第一个「无域名、用 80 端口、启用中」的站名。
// 它负责接管 80 的默认请求，让拿 IP 访问的小白能看到自己的站。
func unboundSite80Name() string {
	if db == nil {
		return ""
	}
	for _, s := range db.Sites {
		if s.Status != 1 || strings.TrimSpace(s.Domain) != "" {
			continue
		}
		p := s.Port
		if p == 0 {
			p = 80
		}
		if p == 80 {
			return s.Name
		}
	}
	return ""
}

// renderDefaultConf withDefault 为 true 时占 80 默认位；为 false 时让位给无域名站。
func renderDefaultConf(withDefault bool) string {
	listen := "    listen 80 default_server;\n"
	if !withDefault {
		listen = "    listen 80;\n"
	}
	return "# " + brandName() + " · 未绑定域名的兜底（自动生成，别手改）\n" +
		"server {\n" +
		listen +
		"    server_name sanyi-unbound.invalid;\n" +
		"    charset utf-8;\n" +
		"    location /.well-known/acme-challenge/ {\n" +
		"        root " + filepath.Join(DataDir, "acme-webroot") + ";\n" +
		"    }\n" +
		"    location / {\n" +
		`        return 404 "` + brandName() + `：这台机器上的网站要用自己的域名访问。` +
		`如果你是这个站的主人，先看看域名解析有没有指到这台机器。` +
		`没有域名？去面板「网站」里把那个站的端口设成 80，就能直接用 IP 打开。\n";` + "\n" +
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
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "default_server") { // #nosec G304 -- f 来自 /etc/nginx/conf.d 下 Glob 出来的既有文件
			return true
		}
	}
	return false
}

// writeDefaultConf 把兜底配置写本地并发布，返回是否真有变化。
func writeDefaultConf(withDefault bool) (bool, error) {
	want := renderDefaultConf(withDefault)
	local := filepath.Join(nginxConfDir(), defaultConfName+".conf")
	if cur, err := os.ReadFile(local); err == nil && string(cur) == want { // #nosec G304 -- local 由常量 defaultConfName 拼出，不含任何外部输入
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

// ensureDefaultServer 兜底配置不在就装上；有没有域名站要占 80 时自动让位。
func ensureDefaultServer() (bool, error) {
	if DemoMode {
		return false, nil
	}
	// 早先的写法会生成 sanyi-sanyi-default.conf。先清掉：留着它，
	// 既会让"别人已经有 default_server"的检查误判，又会和新文件撞成
	// 两个 default_server，nginx -t 直接失败，全机的站一起挂。
	_ = os.Remove(systemNginxConf("sanyi-default"))
	// 有无域名站要接 80 的默认位：兜底必须让位，不能抢。
	if unboundSite80Name() != "" {
		return writeDefaultConf(false)
	}
	if otherDefaultServerExists() {
		return false, nil
	}
	return writeDefaultConf(true)
}

// yieldDefaultServer 建站前先把兜底改成让位版：新站还没进台账，
// ensureDefaultServer 判断不出来，必须显式调用，避免两个 default_server 撞车。
func yieldDefaultServer() error {
	if DemoMode {
		return nil
	}
	_, err := writeDefaultConf(false)
	return err
}

// removeDefaultServer 关掉兜底（目前只在测试/切换时用得到）。
func removeDefaultServer() {
	_ = os.Remove(filepath.Join(nginxConfDir(), defaultConfName+".conf"))
	_ = unpublishNginx(defaultConfName)
}
