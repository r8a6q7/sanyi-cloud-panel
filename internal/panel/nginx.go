package panel

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ===== 原 nginx_render.go =====
// publicHost 取用户访问面板时用的主机名（去掉端口）。
// 拿它拼站点地址，用户在哪个地址打开的面板，就能用同一个地址打开网站，
// 不会出现"面板里写 127.0.0.1，用户点开是空白"这种坑。
func publicHost(r *http.Request) string {
	h := r.Host
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return strings.Trim(h, "[]")
}

// accessURLFor 站点访问地址：有域名走域名，没域名用 IP + 端口。
func accessURLFor(r *http.Request, domain string, port int) string {
	if d := strings.TrimSpace(domain); d != "" {
		// 台账里存的是 xn-- 形态（nginx 和证书只认它），但给人看的地址得是中文，
		// 不然用户填了「王强.中国」，面板回一句 http://xn--41t256b.xn--fiqs8s/，会以为自己填错了。
		shown := domainDisplay(d)
		if shown == "" {
			shown = d
		}
		// 绑了域名但站点仍在 8083 这类端口上时，地址得带端口，否则点开是空白。
		if port > 0 && port != 80 && port != 443 {
			return "http://" + shown + ":" + itoa(port) + "/"
		}
		return "http://" + shown + "/"
	}
	h := publicHost(r)
	if port == 0 {
		port = 80
	}
	if port == 80 {
		return "http://" + h + "/"
	}
	return "http://" + h + ":" + itoa(port) + "/"
}

// pickFreeSitePort 给"没域名"的站挑端口：从 8081 往上找，台账占用和
// 别的程序监听着的都跳过，免得抢端口互相打架。
func pickFreeSitePort() int {
	for p := 8081; p < 9000; p++ {
		if p == Port { // 面板自己
			continue
		}
		used := false
		for _, s := range db.Sites {
			sp := s.Port
			if sp == 0 {
				sp = 80
			}
			if sp == p {
				used = true
				break
			}
		}
		if used || portListening(p) {
			continue
		}
		return p
	}
	return 8080
}

// checkSitePortUsable 建站/改端口之前先看一眼这个端口能不能用。
// 面板自己占着的、SSH 和数据库这些系统服务的、被别的程序占着的，一律当场拦。
// 不拦的后果很具体：用户看到"站点创建成功"，网站却打不开，
// 而且这份坏配置还会卡住之后每一次配置变更。
// 80 和 443 不拦——所有站共用这两个，由 nginx 自己分配。
func checkSitePortUsable(port int) string {
	if port <= 0 || port > 65535 {
		return "端口填得不对，应该是 1 到 65535 之间的数字"
	}
	if port == Port {
		return fmt.Sprintf("端口 %d 是面板自己在用的，网站不能用它。留空（用 80），或者填 8080 以上没被占的端口", port)
	}
	switch port {
	case 22:
		return "端口 22 是远程登录服务器（SSH）用的，网站占了它，你就登不进服务器了"
	case 3306:
		return "端口 3306 是数据库用的，网站占了它，数据库就连不上了"
	case 6379:
		return "端口 6379 是缓存服务（Redis）用的，网站占了它，缓存就不工作了"
	}
	if port == 80 || port == 443 {
		return ""
	}
	if portListeningFn(port) {
		return fmt.Sprintf("端口 %d 已经被别的程序占着了，网站用这个端口打不开。换一个没被占的（8080 以上一般都有空的）", port)
	}
	return ""
}

// unbound80Site 这个站是不是"没绑域名、占着 80、还开着"的那种——
// 只有这种站会影响 80 的默认位（兜底页要不要让位）。
func unbound80Site(s Site) bool {
	return strings.TrimSpace(s.Domain) == "" && sitePortOf(s) == 80 && s.Status == 1
}

// renderNginxConf 生成站点配置。
//
// phpVer 是站点指定的 PHP 版本（"8.3" 这种）。开 PHP 就必须给版本，
// 而且这个版本的 FPM socket 必须真的在——以前找不到就回退到 9000 端口，
// 但 php-fpm 默认根本不听 TCP，结果就是配置语法正确、建站显示成功、打开 502。
// 现在找不到直接报错，不生成一个必定失败的配置。
// siteDocRoot nginx 该把哪个目录当根。
// 普通站就是站点目录；框架站的根在子目录里（如 public），台账单独记着。
func siteDocRoot(s Site) string {
	if s.DocRoot != "" {
		return s.DocRoot
	}
	return s.RootPath
}

// sitePortOf 站点实际监听端口，台账里 0 当 80。
func sitePortOf(s Site) int {
	if s.Port <= 0 {
		return 80
	}
	return s.Port
}

// shouldBeDefault80 这个无域名站能不能占 80 的默认位。
// 台账里已经有一个无域名 80 站在跑，就不许第二个也抢——两个默认站只会打架，
// 后来那个必须走独立端口（建站时会自动分配）。
func shouldBeDefault80(name string) bool {
	if db == nil {
		return true
	}
	for _, s := range db.Sites {
		if s.Name == name {
			continue // 更新自己时忽略自己
		}
		if s.Status != 1 || strings.TrimSpace(s.Domain) != "" {
			continue
		}
		p := s.Port
		if p == 0 {
			p = 80
		}
		if p == 80 {
			return false
		}
	}
	return true
}

// forceHTTPSForSite 按站点名查"是不是只让 https 访问"。拿不到就当没开。
// WordPress 装完要重发配置，那条路上只有站点名，没有台账里的整条记录。
func forceHTTPSForSite(name string) bool {
	if db == nil {
		return false
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return s.ForceHTTPS == 1
		}
	}
	return false
}

// checkPreferWWW 能不能做地址归一。want：0 不归一 / 1 www 当主 / 2 裸域当主。
// 空串表示能开，否则是一句人话的拦人理由。
func checkPreferWWW(s Site, want int) string {
	if want != 1 && want != 2 {
		return ""
	}
	d := strings.ToLower(strings.TrimSpace(s.Domain))
	if d == "" {
		return "这个站还没绑域名，靠端口访问，用不上自动跳转。先绑个域名再来开"
	}
	if sitePortOf(s) != 80 {
		return "这个站走的是 " + itoa(sitePortOf(s)) + " 端口，别人是带端口号访问它的，自动跳转用不上"
	}
	hasWWW := strings.HasPrefix(d, "www.") && len(d) > 4
	apex := d
	if hasWWW {
		apex = strings.TrimPrefix(d, "www.")
	}
	canon := "www." + apex
	mainName := "www"
	if want == 2 {
		mainName = "不带 www 的那个"
	}
	if !certCoversHost(apex) && !certCoversHost(canon) {
		return "这个站还没有 https 证书。先去「网站加密锁」申请一张，申请时选「要：一张证书管两个名字」，再回来开这个开关"
	}
	if !certCoversHost(apex) || !certCoversHost(canon) {
		return "现在这张证书只管一个名字。要让" + mainName + "当主地址，得有一张同时管 " + apex + " 和 " + canon +
			" 的证书，不然跳过去会提示不安全。去「网站加密锁」再申请一次，选「要：一张证书管两个名字」"
	}
	return ""
}

// preferWWWForSite 查这个站现在要哪种归一：0 不归一 / 1 www 为主 / 2 裸域为主。
// 拿不到就当没开。
func preferWWWForSite(name string) int {
	if db == nil {
		return 0
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return s.PreferWWW
		}
	}
	return 0
}

// renderNginxConf 生成一个站点的 nginx 配置。
// forceHTTPS 只在"这个域名真有证书"时才生效：没证书硬跳 https，用户点开就是
// 一串安全警告，比不跳还糟。
// nginxOpts 是配置生成的额外选项。用可变参数是为了不惊动一大票老调用点：
// 不传就是以前的行为，传了才多出对应能力。
type nginxOpts struct {
	// PreferWWW 地址归一方向：0 不归一（两个地址各开各的），
	// 1 让 www 当唯一主地址、裸域 301 过去，2 反过来让裸域当唯一主地址、www 301 过来。
	// 以前只有 0/1 两种，用户填的是裸域名时没法"裸域为主"——一条龙要做到
	// 填哪个就以哪个为准，所以这里扩成三态。
	PreferWWW int
	// Sock 这个站该用哪个 PHP socket。空 = 用全局那个（没隔离的站）。
	// 隔离的站必须传自己的：不传就静悄悄退回共享池，页面上还写着"独立"。
	Sock string
	// Adv 站点进阶三项（防盗链、限速、响应头）。不传 = 三项都不加，
	// 生成的配置与加这个能力之前一模一样。
	Adv SiteAdv
}

// siteConfVerMark 站点配置的版本标记，写在文件第一行。
//
// 模板每长一截（比如这次加静态缓存头），存量站那份还是老样子：它们不会自己
// 跟着变。启动自检拿这一行认版本，比"缺哪一段"的逐条判断可靠，也不用每次
// 模板一动就再加一个判据。
const siteConfVerMark = "# 三亿控云配置版本 20261231-c"

// staticCacheBlock 让浏览器把图片、样式、脚本存住，别再一遍遍回服务器拿。
//
// 这类文件是流量的大头：一个页面十几张图、几个 css/js，回头客还要再下一遍。
// 加了过期时间，第二次来直接从浏览器缓存读，一个字节都不走服务器。
//
// **但图片和样式脚本分两档**，这是真机想明白的：
//   - 图片、字体、视频（`.jpg/.png/.woff2/.mp4`…）：7 天。这些是流量的绝大头，
//     而且几乎不改，长缓存最划算。要换图就换文件名（换图不改名，访客看到旧的，
//     这是自己该知道的事）。
//   - 样式、脚本（`.css/.js`）：**1 小时**。站长最常干的事就是"改一下样式看看效果"，
//     给 7 天的话改完刷不出变化，第一反应是"面板坏了/没生效"，得让他清缓存才信。
//     1 小时既能把同一页面里反复请求的 css 挡住，又不会让改动看起来没生效。
//     WordPress 那种带 ?ver= 的本来改了就换地址，1 小时对它们没影响。
//
// 这里**不关 access_log**：按站流量就是从这行日志里累加出来的，图片又是流量
// 的大头，关掉等于让流量看板变瞎。省流量省的是出站带宽，不是那一行盘的字节。
const staticCacheBlock = `    # 图片、字体、视频让浏览器存 7 天：回头客不再下载，省流量也省带宽。
    location ~* \.(jpg|jpeg|png|gif|webp|avif|svg|ico|bmp|woff2?|ttf|otf|eot|mp4|webm|mp3|ogg)$ {
        expires 7d;
        try_files $uri =404;
    }
    # 样式和脚本只存 1 小时：改完样式立刻能看到变化，别让人以为没生效。
    location ~* \.(css|js)$ {
        expires 1h;
        try_files $uri =404;
    }
`

// phpLocationBlock 生成站点配置里处理 PHP 的那一段。
//
// sock 为空 = 这个站不开 PHP：所有 PHP 相关后缀一律 404。不挡的话 nginx 会把
// wp-config.php 当普通文件递出去，库密码和 .phtml 里的源码就都公开了。
// 只挡 .php 不够——换个后缀（.phtml/.phar）就能绕过去，所以这里一并收。
//
// 开 PHP 时有两条防线，缺一条就等于开门：
//  1. 上传目录里的脚本一律不跑。这些目录是"外面能写文件"的唯一入口，
//     传进来的东西哪怕叫 shell.php 也不许执行（图片马就栽在这）。
//  2. try_files $fastcgi_script_name =404：只处理盘上真实存在的那一个文件。
//     少了这一行，/uploads/a.jpg/x.php 会被当成 a.jpg 去执行——
//     cgi.fix_pathinfo 默认开启时会往上找一个存在的文件，图片马直接变 shell。
func phpLocationBlock(sock string) string {
	if sock == "" {
		return staticCacheBlock + `    location ~* \.(php|phtml|phar|php[0-9])$ {
        return 404;
    }
`
	}
	return staticCacheBlock + `    # 上传目录里的脚本一律不执行。这些目录是"外面能写文件"的唯一入口，
    # 传进来的东西哪怕叫 shell.php 也不许跑——WordPress 的图片马就栽在这。
    location ~* ^/(wp-content/uploads|uploads|upload|files|attachments|images|img)/.*\.(php|phtml|phar|php[0-9])$ {
        return 404;
    }
    # .php 只交给 FPM 处理"真实存在的那一个文件"。以前少了 try_files 这一行，
    # /uploads/a.jpg/x.php 这种路径信息请求会被当成 a.jpg 去执行（cgi.fix_pathinfo
    # 默认开启时会往上找一个存在的文件），传一张带 PHP 代码的图片就等于拿到 shell。
    # .phtml/.phar 也交给 FPM，由池里的 security.limit_extensions 决定放不放——
    # 不给它们这条 location，nginx 会当静态文件下载，源码直接摊出去。
    # 用 ~*：.PHP 这种大写后缀落到 location / 会被当静态文件递出去，源码直接摊开。
    location ~* [^/]\.(php|phtml|phar|php[0-9])$ {
        try_files $fastcgi_script_name =404;
        fastcgi_pass unix:` + sock + `;
        fastcgi_index index.php;
        fastcgi_param SCRIPT_FILENAME $document_root$fastcgi_script_name;
        include fastcgi_params;
    }
`
}

func renderNginxConf(name, domain, root string, port int, php int, phpVer string, forceHTTPS bool, opts ...nginxOpts) (string, error) {
	preferWWW := 0
	if len(opts) > 0 {
		preferWWW = opts[0].PreferWWW
	}
	// 域名写成中文 nginx 认不出来（server_name 里放中文，等于谁都不匹配）。
	// 台账里存的本来就是 ASCII，这里再兜一次：从备份导入的旧数据可能带中文。
	domain = strings.TrimSpace(domain)
	if domain != "" {
		if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
			domain = ascii
		}
	}
	// 进阶三项（防盗链、限速、响应头）在这里一次算好：哪项没设就是空串，
	// 下面拼装时加进去等于没加。校验也在这里——配置要 reload 进系统，
	// 少校验一处，坏的那一行就是整台机器 nginx -t 失败、所有站一起起不来。
	advHead, advLoc := "", ""
	if len(opts) > 0 {
		h, l, aerr := siteAdvConf(opts[0].Adv, domain)
		if aerr != nil {
			return "", aerr
		}
		advHead, advLoc = h, l
	}
	phpBlock := ""
	// 开了 PHP 时，找不到文件回退给 index.php，WordPress 伪静态才能用。
	fallback := "=404"
	if php == 1 {
		sock := ""
		if len(opts) > 0 {
			sock = opts[0].Sock
		}
		// 传了自己的 socket 就不用再问本机有没有那个版本的 FPM：
		// 那个 socket 是面板刚为这个站建的，机器上"现在"有没有它不该挡住建站。
		// 反过来，池真没起来的时候，建站那一步 reload 就会失败并当场撤回，
		// 不会留下一个"配置写着 socket、实际没人听"的站。
		if sock == "" {
			if why := checkPHPVersionUsable(phpVer); why != "" {
				return "", fmt.Errorf("%s", why)
			}
			sock = phpSocketFor(phpVer)
		}
		fallback = "/index.php?$args"
		phpBlock = phpLocationBlock(sock)
	} else {
		// 没开 PHP 的站，PHP 相关后缀必须挡住（phpLocationBlock 传空 sock 就是这段）。
		phpBlock = phpLocationBlock("")
	}
	// 域名带不带 www 都写上，两个都能访问；本来就带 www 就别再加一层 www.www
	serverName := domain + " www." + domain
	if strings.HasPrefix(domain, "www.") {
		serverName = domain + " " + strings.TrimPrefix(domain, "www.")
	}
	plainServerName := serverName

	// 「只留一个地址」：主 server 只认主地址，另一个另开一个 server 专门挪过去。
	// 方向跟着 preferWWW 走：1 = www 当主（裸域跳过去），2 = 裸域当主（www 跳过来）。
	// 只对绑了域名、走 80 的站有意义——靠端口访问的站没人用域名找它。
	canonHost, otherHost := "", ""
	if preferWWW != 0 && domain != "" && port == 80 {
		hasWWW := strings.HasPrefix(domain, "www.") && len(domain) > 4
		apex := domain
		if hasWWW {
			apex = strings.TrimPrefix(domain, "www.")
		}
		if preferWWW == 1 {
			canonHost = "www." + apex
			if hasWWW {
				canonHost = domain
			}
			otherHost = apex
		} else {
			canonHost = apex
			otherHost = "www." + apex
		}
		if otherHost == "" || canonHost == otherHost {
			canonHost, otherHost = "", ""
		}
	}
	if canonHost != "" {
		serverName = canonHost
	}
	listen := "    listen " + itoa(port) + ";\n"
	// 没有域名的小白站：靠 server_name _ 吃掉所有 Host，再用 80 的默认位
	// 让"直接输 IP"也能打开。台账里第一个无域名 80 站占默认位，后来的站走独立端口。
	if strings.TrimSpace(domain) == "" {
		serverName = "_"
		if port == 80 && shouldBeDefault80(name) {
			listen = "    listen 80 default_server;\n"
		}
	}
	// 开 PHP 的站让 index.php 先走：建站时生成的占位 index.html
	// 要是排在前面，用户传了自己的程序首页还是那个"站点已就绪"。
	idx := "index index.html index.php;"
	if php == 1 {
		idx = "index index.php index.html;"
	}
	cp, kp := siteCertFor(domain)
	useHTTPS := cp != "" && kp != ""

	// 兜底：要做地址归一，但手上这张证书并不覆盖主地址（改了域名、证书被换掉、
	// 台账被外部改过都可能这样）。这时候还跳过去，浏览器只会甩一串证书警告，
	// 比不跳更糟。宁可按老样子两个名字都认，等证书补上来自动恢复。
	if canonHost != "" && useHTTPS && !certCoversHost(canonHost) {
		canonHost, otherHost = "", ""
		serverName = plainServerName
	}

	// 站点根下自己放了 404.html 的，就用它当找不到页面时给的那个页。
	// 只对不跑 PHP 的站生效：WordPress 的 404 是它自己算出来渲染的，
	// 这里再塞一个 html 会把人家那只顶掉。
	notFound := ""
	if php == 0 && strings.TrimSpace(root) != "" {
		if fi, statErr := os.Stat(filepath.Join(root, "404.html")); statErr == nil && !fi.IsDir() {
			notFound = "    error_page 404 /404.html;\n"
		}
	}

	// 另一个地址那一个 server（归一到 www 时是裸域，归一到裸域时是 www）：
	// 只干两件事——放行证书续期验证、把访问挪到主地址。
	// 验证路径一定要留：acme 是往站点根写文件再从 80 取回来，这边
	// 全跳走，续期就抓不到文件，三个月后证书到期全站打不开。
	jump80, jump443 := "", ""
	if canonHost != "" {
		scheme := "http"
		if forceHTTPS && useHTTPS {
			scheme = "https"
		}
		jump80 = "# 三亿控云生成 - 站点 " + name + "（" + otherHost + " 挪到 " + canonHost + "）\n" +
			"server {\n" +
			"    listen 80;\n" +
			"    server_name " + otherHost + ";\n" +
			"    location ^~ /.well-known/acme-challenge/ {\n" +
			"        root " + root + ";\n" +
			"        default_type text/plain;\n" +
			"        try_files $uri =404;\n" +
			"    }\n" +
			"    location / {\n" +
			"        return 301 " + scheme + "://" + canonHost + "$request_uri;\n" +
			"    }\n" +
			"}\n"
		if useHTTPS {
			jump443 = "# 三亿控云生成 - 站点 " + name + "（" + otherHost + " 的 https 也挪到 " + canonHost + "）\n" +
				"server {\n" +
				"    listen 443 ssl;\n" +
				"    server_name " + otherHost + ";\n" +
				"    ssl_certificate     " + cp + ";\n" +
				"    ssl_certificate_key " + kp + ";\n" +
				"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
				"    ssl_session_cache shared:SSL:10m;\n" +
				"    return 301 https://" + canonHost + "$request_uri;\n" +
				"}\n"
		}
	}

	var out string
	if forceHTTPS && useHTTPS {
		// 只让 https 访问：80 上只干两件事——把续期验证放过去，其余全推到 https。
		// 验证那一节必须留着：acme 续期是往站点根写文件、再从 80 取回来，
		// 80 全改成 301 以后，续期要么跟丢、要么撞上一张快过期的证书。
		out = "# 三亿控云生成 - 站点 " + name + "（80 只负责推去 https）\n" +
			"server {\n" +
			"    listen " + itoa(port) + ";\n" +
			"    server_name " + serverName + ";\n" +
			"    location ^~ /.well-known/acme-challenge/ {\n" +
			"        root " + root + ";\n" +
			"        default_type text/plain;\n" +
			"        try_files $uri =404;\n" +
			"    }\n" +
			"    location / {\n" +
			"        return 301 https://$host$request_uri;\n" +
			"    }\n" +
			"}\n"
	} else {
		out = "# 三亿控云生成 - 站点 " + name + "\n" +
			"server {\n" +
			listen +
			"    server_name " + serverName + ";\n" +
			"    root " + root + ";\n" +
			logDirective(name) +
			"    " + idx + "\n" +
			"    client_max_body_size 100m;\n" +
			notFound +
			advHead +
			"    location / {\n" +
			"        try_files $uri $uri/ " + fallback + ";\n" +
			"    }\n" +
			phpBlock +
			advLoc +
			"}\n"
	}

	// 这个域名有证书、证书文件也都在，就再起一个 443 的 server。
	// 只把证书登记进台账而不改站点配置的话，用户点完「申请证书」再打开
	// https:// 是连不上的——证书躺在那儿，谁也没用它。
	if useHTTPS {
		out += "# 三亿控云生成 - 站点 " + name + "（HTTPS）\n" +
			"server {\n" +
			"    listen 443 ssl;\n" +
			"    server_name " + serverName + ";\n" +
			"    root " + root + ";\n" +
			logDirective(name) +
			"    ssl_certificate     " + cp + ";\n" +
			"    ssl_certificate_key " + kp + ";\n" +
			"    ssl_protocols TLSv1.2 TLSv1.3;\n" +
			"    ssl_session_cache shared:SSL:10m;\n" +
			"    " + idx + "\n" +
			"    client_max_body_size 100m;\n" +
			notFound +
			advHead +
			"    location / {\n" +
			"        try_files $uri $uri/ " + fallback + ";\n" +
			"    }\n" +
			phpBlock +
			advLoc +
			"}\n"
	}
	return siteConfVerMark + "\n" + jump80 + jump443 + out, nil
}

// ===== 原 nginx_repair.go =====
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
