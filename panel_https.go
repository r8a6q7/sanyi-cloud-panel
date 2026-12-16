// 面板自身 HTTPS（v1.0.8）
//
// 思路：用系统 nginx 做入口，443 反代到面板，面板退到只监听回环。
// 铁律：任何一步失败都必须回到"还能用 HTTP 进去"的状态。
// 这个功能一旦把人锁在门外，用户就只能重装系统，所以每一步都要留退路。
package main

import (
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// 面板专用 nginx 配置名，落在 /etc/nginx/conf.d/
	panelHTTPSConfFile = "sanyi-panel-https"
	// 启动自检标记：存在说明上次刚切过 HTTPS，还没确认站稳
	panelHTTPSPending = "panel-https-pending"
	// 自检用的本机回连地址（走 nginx，绕一圈验证反代真的通）
	panelHTTPSProbePath = "/healthz"
)

func panelHTTPSConfPath() string {
	return filepath.Join(systemNginxConfDir, panelHTTPSConfFile+".conf")
}

func panelSSLDir() string {
	return filepath.Join(DataDir, "ssl", "_panel")
}

func panelHTTPSOn() bool {
	return db.getSetting("panel_https_enabled") == "1"
}

// proxyBlock 反代正文，缩进按传进来的层级拼。
func proxyBlock(indent string) string {
	port := itoa(Port)
	return indent + "proxy_pass http://127.0.0.1:" + port + ";\n" +
		indent + "proxy_http_version 1.1;\n" +
		indent + "proxy_set_header Host $host;\n" +
		indent + "proxy_set_header X-Real-IP $remote_addr;\n" +
		indent + "proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n" +
		indent + "proxy_set_header X-Forwarded-Proto $scheme;\n" +
		indent + "proxy_set_header Upgrade $http_upgrade;\n" +
		indent + "proxy_set_header Connection \"upgrade\";\n" +
		indent + "proxy_read_timeout 300s;\n" +
		indent + "proxy_send_timeout 300s;\n" +
		indent + "proxy_buffering off;\n"
}

// panelNginxStageOne 第一阶段：只开 80。
// 用途是让 acme.sh 的 HTTP-01 验证能访问到文件，顺便这段时间里 HTTP 还能照常用。
func panelNginxStageOne(domain string) string {
	webroot := filepath.Join(DataDir, "acme-webroot")
	return "# 三亿控云 · 面板 HTTPS（验证阶段，自动生成，别手改）\n" +
		"server {\n" +
		"    listen 80;\n" +
		"    server_name " + domain + ";\n" +
		"    client_max_body_size 2048m;\n" +
		"    location /.well-known/acme-challenge/ {\n" +
		"        root " + webroot + ";\n" +
		"    }\n" +
		"    location / {\n" +
		proxyBlock("        ") +
		"    }\n" +
		"}\n"
}

// panelNginxFull 第二阶段：80 全跳 HTTPS，443 反代到面板。
func panelNginxFull(domain, certPath, keyPath string) string {
	webroot := filepath.Join(DataDir, "acme-webroot")
	return "# 三亿控云 · 面板 HTTPS（自动生成，别手改）\n" +
		"# 由面板自己维护，改这里会在下次开关时被覆盖\n" +
		"server {\n" +
		"    listen 80;\n" +
		"    server_name " + domain + ";\n" +
		"    location /.well-known/acme-challenge/ {\n" +
		"        root " + webroot + ";\n" +
		"    }\n" +
		"    location / {\n" +
		"        return 301 https://$host$request_uri;\n" +
		"    }\n" +
		"}\n\n" +
		"server {\n" +
		"    listen 443 ssl;\n" +
		"    server_name " + domain + ";\n" +
		"    ssl_certificate     " + certPath + ";\n" +
		"    ssl_certificate_key " + keyPath + ";\n" +
		"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
		"    ssl_session_cache shared:SanyiPanelSSL:5m;\n" +
		"    ssl_session_timeout 10m;\n" +
		"    client_max_body_size 2048m;\n" +
		"    location / {\n" +
		proxyBlock("        ") +
		"    }\n" +
		"}\n"
}

// writePanelConf 把配置发布到系统 nginx：校验通过才 reload，失败立即撤回。
func writePanelConf(content string) error {
	dir := filepath.Join(DataDir, "nginx")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("面板配置目录建不起来：%s", err)
	}
	local := filepath.Join(dir, panelHTTPSConfFile+".conf")
	if err := os.WriteFile(local, []byte(content), 0o644); err != nil {
		return fmt.Errorf("配置写不进面板目录：%s", err)
	}
	target := panelHTTPSConfPath()
	if _, code, err := runRoot("cp", []string{local, target}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("配置没能写进 nginx，确认面板是以 root 权限运行的")
	}
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if err != nil || code != 0 {
		// 校验不过就把刚放进去的配置撤掉，别让整个 nginx 起不来
		_, _, _ = runRoot("rm", []string{"-f", target}, nginxOpTimeout)
		return fmt.Errorf("nginx 配置校验没通过，已撤回改动：%s", firstLine(out))
	}
	if err := reloadNginx(); err != nil {
		return err
	}
	return nil
}

// removePanelConf 撤掉面板的 nginx 配置并重载。
func removePanelConf() error {
	_, _, _ = runRoot("rm", []string{"-f", panelHTTPSConfPath()}, nginxOpTimeout)
	if out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout); err != nil || code != 0 {
		return fmt.Errorf("撤掉配置后 nginx 校验反而不过了，先别重启 nginx：%s", firstLine(out))
	}
	return reloadNginx()
}

// nginxReady 只有 nginx 真的在跑，才有资格谈反代。
func nginxReady() bool {
	if _, code, err := runRoot("systemctl", []string{"is-active", "--quiet", "nginx"}, 5*time.Second); err == nil && code == 0 {
		return true
	}
	if _, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout); err == nil && code == 0 {
		return true
	}
	return false
}

// panelHTTPSProbe 从本机绕 nginx 回连一次，确认"443 → 反代 → 面板"整条链路通。
func panelHTTPSProbe(domain string, tries int) error {
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			// 自签证书必然不被信任，这里验的是链路通不通，不是证书信不信得过
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- 只用来判断自签证书的服务通不通，不用于传输敏感数据，不做证书链校验是有意为之
			DisableKeepAlives: true,
		},
	}
	var last error
	for i := 0; i < tries; i++ {
		req, err := http.NewRequest("GET", "https://127.0.0.1"+panelHTTPSProbePath, nil)
		if err != nil {
			return err
		}
		req.Host = domain
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
			last = fmt.Errorf("自检返回 %d", resp.StatusCode)
		} else {
			last = err
		}
		if i < tries-1 {
			time.Sleep(2 * time.Second)
		}
	}
	if last == nil {
		last = fmt.Errorf("连不上")
	}
	return last
}

// selfSignedCert 生成自签证书。用在"手里没有域名、先用 IP 进"的场景，
// 浏览器会警告不安全，但流量至少是加密的，比裸 HTTP 强得多。
func selfSignedCert(host string) (string, string, error) {
	dir := panelSSLDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("证书目录建不起来：%s", err)
	}
	certPath := filepath.Join(dir, "fullchain.pem")
	keyPath := filepath.Join(dir, "key.pem")
	cnfPath := filepath.Join(dir, "req.cnf")

	san := "DNS:" + host
	if net.ParseIP(host) != nil {
		san = "IP:" + host
	}
	cnf := "[req]\n" +
		"prompt = no\n" +
		"distinguished_name = dn\n" +
		"x509_extensions = v3\n" +
		"[dn]\n" +
		"CN = " + host + "\n" +
		"[v3]\n" +
		"subjectAltName = " + san + "\n" +
		"basicConstraints = critical,CA:FALSE\n" +
		"keyUsage = digitalSignature,keyEncipherment\n" +
		"extendedKeyUsage = serverAuth\n"
	if err := os.WriteFile(cnfPath, []byte(cnf), 0o600); err != nil {
		return "", "", fmt.Errorf("证书参数文件写不了：%s", err)
	}
	out, code, err := runRoot("openssl", []string{"req", "-x509", "-newkey", "rsa:2048",
		"-nodes", "-keyout", keyPath, "-out", certPath, "-days", "825",
		"-config", cnfPath}, 90*time.Second)
	if err != nil || code != 0 {
		return "", "", fmt.Errorf("自签证书没生成出来（机器上缺 openssl？）：%s", firstLine(out))
	}
	_ = os.Chmod(keyPath, 0o600)
	return certPath, keyPath, nil
}

// restartSelfAsync 延迟重启面板自己。先回复前端再重启，不然请求会被腰斩。
// 返回 false 表示不是 systemd 托管的，只能提示用户手动重启。
// applyHTTPSFallback 是后台协程用的：把面板退回 HTTP，并记下为什么退。
// 单独抽成函数就为了一件事——能测出它到底有没有拿全局锁。
// 后台协程没有请求上下文，也就没有 storeGuard 那把锁；不自己拿锁就改台账，
// 会跟正在读设置的请求撞上，Go 的 map 并发读写是直接崩进程。
func applyHTTPSFallback(cause error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	db.Settings["panel_https_enabled"] = "0"
	db.Settings["panel_listen_host"] = "0.0.0.0"
	db.Settings["panel_https_error"] = "开启后整链路自检没通过，已自动退回 HTTP：" + cause.Error()
	db.save()
}

func restartSelfAsync() bool {
	if DemoMode {
		return false
	}
	if _, code, err := runRoot("systemctl", []string{"is-active", "--quiet", "sanyi-panel"}, 5*time.Second); err != nil || code != 0 {
		return false
	}
	safeGo("面板自重启", func() {
		time.Sleep(1500 * time.Millisecond)
		if _, code, err := runRoot("systemctl", []string{"restart", "sanyi-panel"}, 30*time.Second); err != nil || code != 0 {
			log.Printf("面板自重启失败，新监听设置要手动重启才生效")
		}
	})
	return true
}

// ---------- 启动自检 ----------

// panelListenSetting 启动时读取"面板该监听在哪"。
// 只有显式传了 --host 或环境变量时才以命令行为准，否则听台账的。
func panelListenSetting(explicit bool) string {
	if explicit || os.Getenv("SANYI_HOST") != "" {
		return ""
	}
	return db.getSetting("panel_listen_host")
}

// panelNginxLayerOK 启动阶段只验 nginx 这一层站不站得住。
// 关键：这时候面板自己还没开始监听，所以不能要求"反代到面板"能通——
// 那等于"监听之前先验证监听"，必然 502（真机上就是这么踩到的）。
func panelNginxLayerOK() error {
	if _, err := os.Stat(panelHTTPSConfPath()); err != nil {
		return fmt.Errorf("nginx 里找不到面板的配置，可能被删了")
	}
	if _, code, err := runRoot("systemctl", []string{"is-active", "--quiet", "nginx"}, 5*time.Second); err != nil || code != 0 {
		return fmt.Errorf("nginx 没在运行")
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:443", 3*time.Second)
	if err != nil {
		return fmt.Errorf("443 端口连不上，nginx 没接住")
	}
	conn.Close()
	return nil
}

// panelHTTPSBootCheck 启动前先粗判一次：nginx 那一层还在不在。
// 不在就直接退回 HTTP，别让人对着一个打不开的 https 干瞪眼。
// 这里不删 pending 标记，留给 startPanelHTTPSVerify 做最终端到端确认。
func panelHTTPSBootCheck() {
	flagPath := filepath.Join(DataDir, panelHTTPSPending)
	if _, err := os.Stat(flagPath); err != nil {
		return
	}
	if !panelHTTPSOn() {
		_ = os.Remove(flagPath)
		return
	}
	if err := panelNginxLayerOK(); err != nil {
		log.Printf("面板 HTTPS 上次没配稳（%v），自动退回 HTTP", err)
		_ = removePanelConf()
		db.setSetting("panel_https_enabled", "0")
		db.setSetting("panel_listen_host", "0.0.0.0")
		db.setSetting("panel_https_error", "上次开启 HTTPS 没站住，已自动退回 HTTP："+err.Error())
		Host = "0.0.0.0"
		_ = os.Remove(flagPath)
	}
}

// startPanelHTTPSVerify 服务真正跑起来之后再验一次完整链路。
// 通过了才摘掉 pending 标记；不通过就回滚并重启，保证用户始终进得来。
func startPanelHTTPSVerify() {
	flagPath := filepath.Join(DataDir, panelHTTPSPending)
	if _, err := os.Stat(flagPath); err != nil {
		return
	}
	if !panelHTTPSOn() {
		_ = os.Remove(flagPath)
		return
	}
	domain := db.getSetting("panel_https_domain")
	if domain == "" {
		domain = "127.0.0.1"
	}
	safeGo("面板HTTPS自检", func() {
		time.Sleep(5 * time.Second)
		if err := panelHTTPSProbe(domain, 3); err != nil {
			log.Printf("面板 HTTPS 整链路自检没过（%v），自动退回 HTTP 并重启", err)
			_ = removePanelConf()
			applyHTTPSFallback(err)
			_ = os.Remove(flagPath)
			restartSelfAsync()
			return
		}
		_ = os.Remove(flagPath)
		log.Printf("面板 HTTPS 已确认可用：https://%s", domain)
	})
}

// ---------- 接口 ----------

func apiPanelHTTPSStatus(w http.ResponseWriter, r *http.Request) {
	domain := db.getSetting("panel_https_domain")
	mode := db.getSetting("panel_https_mode")
	if mode == "" {
		mode = "acme"
	}
	certInfo := map[string]any{}
	if domain != "" {
		if mode == "self" {
			// 自签证书不进 SSL 证书台账（那是给站点用的），直接读文件拿有效期
			if _, _, vt, err := readCertMeta(filepath.Join(panelSSLDir(), "fullchain.pem")); err == nil {
				certInfo = map[string]any{
					"issuer": "自签证书", "valid_to": vt,
					"status": certStatusByExpiry(vt),
				}
			}
		} else {
			for _, c := range db.Certs {
				if strings.EqualFold(c.Domain, domain) {
					certInfo = map[string]any{
						"issuer": c.Issuer, "valid_from": c.ValidFrom,
						"valid_to": c.ValidTo, "status": c.Status,
					}
					break
				}
			}
		}
	}
	_, statErr := os.Stat(panelHTTPSConfPath())
	okJSON(w, map[string]any{
		"enabled":      panelHTTPSOn(),
		"domain":       domain,
		"mode":         mode,
		"listen_host":  db.getSetting("panel_listen_host"),
		"nginx_ready":  nginxReady(),
		"conf_exists":  statErr == nil,
		"current_port": Port,
		"error":        db.getSetting("panel_https_error"),
		"cert":         certInfo,
	}, "ok")
}

func apiPanelHTTPSEnable(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	domain := strings.TrimSpace(strVal(m, "domain"))
	email := strings.TrimSpace(strVal(m, "email"))
	mode := strings.TrimSpace(strVal(m, "mode"))
	if mode == "" {
		mode = "acme"
	}
	// 面板域名也可以填中文：nginx 的 server_name、证书目录都得用 ASCII 形态
	if domain != "" {
		if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
			domain = ascii
		}
	}

	if DemoMode {
		failJSON(w, "演示模式下不动系统 nginx，这个开关只在真实服务器上能用", 1)
		return
	}
	if !nginxReady() {
		failJSON(w, "面板 HTTPS 要靠系统 nginx 当入口。先去「应用商店」把 Nginx 装上并启动，再回来开这个", 1)
		return
	}

	// 面板域名不能和已建站点撞。撞了 nginx 会出现 conflicting server name，
	// 表现是「80 跳转不生效、请求跑到别人站点上」，排查起来很费劲，不如直接拦。
	for _, site := range db.Sites {
		if sameDomain(site.Domain, domain) {
			failJSON(w, "这个域名已经建过站了（"+site.Name+"）。面板要单独占一个域名，换个前缀，比如 panel."+domain+"，别和网站抢同一个", 1)
			return
		}
	}

	switch mode {
	case "acme":
		if !validDomain(domain) {
			failJSON(w, "请填面板要用的域名，比如 panel.你的域名.com。Let's Encrypt 不给纯 IP 签证书，没有域名就选「自签证书」", 1)
			return
		}
	case "self":
		if !validDomain(domain) && net.ParseIP(domain) == nil {
			failJSON(w, "填一个域名或服务器公网 IP 都行", 1)
			return
		}
	default:
		failJSON(w, "证书方式只能是 acme（自动签）或 self（自签）", 1)
		return
	}

	// 1) 先只落 80 这一段：acme 验证要走它，同时这期间 HTTP 还是通的
	if err := writePanelConf(panelNginxStageOne(domain)); err != nil {
		failJSON(w, "第一步就没成："+err.Error(), 1)
		return
	}

	// 2) 取证书
	var certPath, keyPath string
	if mode == "acme" {
		cert, err := issueCertificate(domain, email)
		if err != nil {
			_ = removePanelConf()
			failJSON(w, "证书没签下来："+err.Error()+"。已经恢复原样，HTTP 还能进", 1)
			return
		}
		certPath, keyPath = cert.CertPath, cert.KeyPath
	} else {
		var err error
		certPath, keyPath, err = selfSignedCert(domain)
		if err != nil {
			_ = removePanelConf()
			failJSON(w, err.Error()+"。已经恢复原样", 1)
			return
		}
	}

	// 3) 落完整配置：80 跳 HTTPS + 443 反代
	if err := writePanelConf(panelNginxFull(domain, certPath, keyPath)); err != nil {
		_ = removePanelConf()
		failJSON(w, "切换没成："+err.Error()+"。已经退回 HTTP，随时能再来一次", 1)
		return
	}

	// 4) 切换监听之前，先从本机绕 nginx 验一遍链路
	if err := panelHTTPSProbe(domain, 3); err != nil {
		_ = removePanelConf()
		failJSON(w, "配置写好了但自检不通（"+err.Error()+"）。为了不让你进不来，已经退回 HTTP", 1)
		return
	}

	// 5) 链路确认没问题，才把面板收到回环上
	db.setSetting("panel_https_domain", domain)
	db.setSetting("panel_https_mode", mode)
	db.setSetting("panel_https_enabled", "1")
	db.setSetting("panel_listen_host", "127.0.0.1")
	db.setSetting("panel_https_error", "")
	_ = os.WriteFile(filepath.Join(DataDir, panelHTTPSPending), []byte(now()), 0o600)
	if s := sessionOf(r); s != nil {
		db.logOp(s.Username, "开启面板 HTTPS", domain+"（"+mode+"）")
	}

	restarting := restartSelfAsync()
	msg := "已切到 HTTPS，正在重启面板。稍等几秒后用 https://" + domain + " 访问"
	if mode == "self" {
		msg += "。自签证书浏览器会报不安全，点「继续访问」就行，流量是加密的"
	}
	if !restarting {
		msg += "。面板不是 systemd 托管的，请手动重启一次让监听生效"
	}
	okJSON(w, map[string]any{
		"domain": domain, "mode": mode, "restarting": restarting,
		"url": "https://" + domain, "message": msg,
	}, msg)
}

func apiPanelHTTPSDisable(w http.ResponseWriter, r *http.Request) {
	if DemoMode {
		failJSON(w, "演示模式下不动系统 nginx", 1)
		return
	}
	if err := removePanelConf(); err != nil {
		failJSON(w, "关不掉："+err.Error()+"。先别硬关，不然可能连不上面板", 1)
		return
	}
	db.setSetting("panel_https_enabled", "0")
	db.setSetting("panel_listen_host", "0.0.0.0")
	db.setSetting("panel_https_error", "")
	_ = os.Remove(filepath.Join(DataDir, panelHTTPSPending))
	if s := sessionOf(r); s != nil {
		db.logOp(s.Username, "关闭面板 HTTPS", "")
	}
	// 关闭后要告诉用户从哪进去。这里用当前请求的 Host 拼真实地址——
	// 之前写的是字面量「服务器IP」，前端照着跳必然解析失败。
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		host = "127.0.0.1"
	}
	target := "http://" + host + ":" + itoa(Port)

	restarting := restartSelfAsync()
	msg := "已关闭 HTTPS，正在重启面板。之后用 " + target + " 访问"
	if !restarting {
		msg += "。面板不是 systemd 托管的，请手动重启一次"
	}
	okJSON(w, map[string]any{
		"restarting": restarting,
		"url":        target,
		"message":    msg,
	}, msg)
}

// sameDomain 比较域名是否指同一个（忽略大小写和 www 前缀）。
func sameDomain(a, b string) bool {
	norm := func(x string) string {
		x = strings.ToLower(strings.TrimSpace(x))
		// 中文域名和它的 xn-- 写法得算同一个，否则面板会认为自己和自己撞了
		if ascii, err := domainToASCII(x); err == nil && ascii != "" {
			x = ascii
		}
		return strings.TrimPrefix(x, "www.")
	}
	return norm(a) != "" && norm(a) == norm(b)
}
