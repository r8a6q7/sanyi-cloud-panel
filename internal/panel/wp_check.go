package panel

// 站点体检：装完 WordPress 当场查一遍，别等用户自己撞上。
//
// 为什么要有这个：装 WordPress 是一条"一路绿灯也可能是坏的"流水线——
// 文件铺完了、数据库导完了、后台账号也给了，但站上缺个 gd，用户三天后
// 才发现上传的图片全是白图；或者 PHP 池子起不来，用户看到的是 502。
// 那时候他只会觉得"这面板装的站是坏的"。
//
// 所以装完就查，查完把"哪项不对、为什么不对、点哪儿修"摆在完成页上。
// 这里只查装完立刻能查、查完立刻能修的事；常年盯着的那套在 alerts.go。

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	mysql "github.com/go-sql-driver/mysql"
)

// 体检项的三档。ok 全绿、warn 能凑合用、bad 这站现在就是坏的。
const (
	healthOK   = "ok"
	healthWarn = "warn"
	healthBad  = "bad"
)

// WPHealthItem 一条体检结果。文案全是大白话，给不懂技术的人看。
type WPHealthItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`  // 查的是什么，例如"图片能不能处理"
	Status string `json:"status"` // ok / warn / bad
	Detail string `json:"detail"` // 现在是什么情况
	Fix    string `json:"fix"`    // 该怎么办；空表示不用管
	Page   string `json:"page"`   // 点哪儿去修
}

// WPHealth 一整份体检报告。
type WPHealth struct {
	SiteID  int            `json:"site_id"`
	Site    string         `json:"site"`
	Level   string         `json:"level"`
	Summary string         `json:"summary"`
	Items   []WPHealthItem `json:"items"`
	At      string         `json:"at"`
}

// 跑 WordPress 少一个都起不来的扩展（和部署时那套保持一致）。
var wpMustExts = []string{"mysqli", "curl", "mbstring", "zip"}

// 少了大体能用，但会出具体毛病：缺 gd 就是上传图片不生成缩略图、
// 主题封面空白——用户看到的是"图片坏了"，根本猜不到是扩展。
var wpNiceExts = []string{"gd"}

// checkSite 把一台站从头到脚查一遍。db 记录可能为 nil（这个站没配库）。
func checkSite(s Site, rec *Database) WPHealth {
	root := siteDocRoot(s)
	var items []WPHealthItem
	items = append(items, healthFiles(root))
	items = append(items, healthOwners(s, root))
	if s.Status == 0 {
		items = append(items, WPHealthItem{
			Key: "site_status", Label: "网站开关", Status: healthBad,
			Detail: "这个站现在是停用状态，外面打不开。",
			Fix:    "到「我的网站」点启用，再回来查一次。",
			Page:   "/sites",
		})
	}
	// 先弄清这站到底是不是 WordPress：不是的话，PHP 和数据库都不是必需的，
	// 拿"没开 PHP""没配库"去说一个纯网页站"用不了"，是瞎报警。
	isWP := wpInstalled(root)
	items = append(items, healthPHPOn(s, isWP))
	if s.PHPEnabled == 1 && isPHPVersion(s.PHPVersion) {
		items = append(items, judgeExts(extSetOf(s.PHPVersion)))
	} else {
		// PHP 都没开，站上的代码根本不会被解析，这时候去数扩展会造成假警报：
		// 用户被告知"缺 4 个扩展"，其实真正要做的只有一件事——把 PHP 打开。
		items = append(items, WPHealthItem{
			Key: "php_ext", Label: "PHP 扩展", Status: healthWarn,
			Detail: "PHP 还没开，扩展查不了（没启用 PHP 的站不加载任何扩展）。",
			Fix:    "先把上面那条「PHP 有没有开」处理好，再回来查这一项。",
			Page:   "/sites",
		})
	}
	items = append(items, healthPHPMem(s))
	if isWP {
		items = append(items, healthUploads(s.Name, root))
		items = append(items, healthDB(rec, root))
		items = append(items, healthWPAddr(s))
	} else {
		// 纯网页站不碰上传目录：这里查一次会顺手建出 wp-content/uploads，
		// 在一个静态站里凭空多出一层空目录，纯属污染。
		items = append(items, WPHealthItem{
			Key: "db", Label: "数据库", Status: healthOK,
			Detail: "这站是纯网页，不用数据库。",
		})
	}
	items = append(items, probeHome(s))
	items = append(items, probePublic(s))

	h := WPHealth{SiteID: s.ID, Site: s.Name, Items: items, At: now()}
	h.Level = worstOf(items)
	h.Summary = summarizeHealth(h.Level, items)
	return h
}

// wpInstalled 判断这个目录里是不是一个真正装好的 WordPress。
// 只认 wp-config.php：那是 WordPress 安装完才会生成的，光有一堆文件不算装过。
func wpInstalled(root string) bool {
	if root == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(root, "wp-config.php"))
	return err == nil
}

// ---------- 纯判断部分（单测全在这一层） ----------

// worstOf 取最差的那一项：有一条 bad 就整体 bad。
func worstOf(items []WPHealthItem) string {
	level := healthOK
	for _, it := range items {
		switch it.Status {
		case healthBad:
			return healthBad
		case healthWarn:
			level = healthWarn
		}
	}
	return level
}

func summarizeHealth(level string, items []WPHealthItem) string {
	bad, warn := 0, 0
	var names []string
	for _, it := range items {
		switch it.Status {
		case healthBad:
			bad++
			names = append(names, it.Label)
		case healthWarn:
			warn++
		}
	}
	switch level {
	case healthBad:
		return fmt.Sprintf("有 %d 项不对，站现在用不了：%s", bad, strings.Join(names, "、"))
	case healthWarn:
		// 原来这里写的是"能打开，但……"，可这一层根本不知道外面能不能打开：
		// 端口没在云安全组放行、域名没解析，本机自检全是绿的，用户打开一片白。
		// 现在只承诺"配置查过的这些"，打不打得开交给下面的「外面能不能打开」那一项。
		return fmt.Sprintf("配置没查出大问题，但有 %d 项要留意，下面写了怎么办", warn)
	}
	return "全部正常，这站可以用了"
}

// judgeExts 判扩展齐不齐。have 是小写归一后的名字集合。
func judgeExts(have map[string]bool) WPHealthItem {
	it := WPHealthItem{Key: "php_ext", Label: "PHP 扩展", Page: "/php"}
	var missingMust, missingNice []string
	for _, e := range wpMustExts {
		if !have[e] {
			missingMust = append(missingMust, e)
		}
	}
	for _, e := range wpNiceExts {
		if !have[e] {
			missingNice = append(missingNice, e)
		}
	}
	switch {
	case len(missingMust) > 0:
		it.Status = healthBad
		it.Detail = "缺 " + strings.Join(missingMust, "、") + "。缺这几个，WordPress 连数据库都连不上，或者解压失败。"
		it.Fix = "去「PHP 设置」的「功能模块」里点「装上」，装完回来再查。"
	case len(missingNice) > 0:
		it.Status = healthWarn
		it.Detail = "缺 " + strings.Join(missingNice, "、") + "。站能打开，但后台传图片不会生成缩略图，主题封面会是空白。"
		it.Fix = "去「PHP 设置」的「功能模块」里把 gd 装上，一条命令的事。"
	default:
		it.Status = healthOK
		it.Detail = "mysqli、curl、mbstring、zip、gd 都在。"
	}
	return it
}

// judgeMem PHP 单个页面最多能用多少内存。0 表示没读到配置。
func judgeMem(mb int64) WPHealthItem {
	it := WPHealthItem{Key: "php_mem", Label: "PHP 内存上限", Page: "/php"}
	switch {
	case mb < 0:
		it.Status = healthOK
		it.Detail = "没设上限，按机器内存来。"
	case mb == 0:
		it.Status = healthOK
		it.Detail = "没读到配置，按 PHP 自带的默认值走（一般 128M，够用）。"
	case mb < 128:
		it.Status = healthWarn
		it.Detail = fmt.Sprintf("只给了 %dM。装插件、一次传多张图的时候，后台容易报「内存不足」。", mb)
		it.Fix = "到「PHP 设置」把「一个网页最多能用多少内存」改成 256M，点保存就生效。"
	default:
		it.Status = healthOK
		it.Detail = fmt.Sprintf("%dM，够用。", mb)
	}
	return it
}

// judgeHome 判首页探测结果。code 为 0 表示连不上。
// probePublic 从"外面"的角度看一眼：用户拿手机能不能打开。
//
// 只查本机是不够的。云服务器默认只放行 80/443，新建的站分到 8085 这种端口，
// 本机访问一切正常，外面根本连不进来；域名没解析、备案没过也是同一个结果。
// 这些情况下如果体检还说"能打开"，用户就不会再去查网络，直接卡死——
// 这是最伤信任的一类假话。
//
// 判 warn 不判 bad：从服务器自己往外连自己，部分云厂商不支持绕回来，
// 连不上不一定是站坏了，所以只提醒、并告诉用户怎么一分钟确认。
func probePublic(s Site) WPHealthItem {
	it := WPHealthItem{Key: "public_reach", Label: "外面能不能打开", Page: "/sites"}
	port := sitePortOf(s)
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}

	var addr string
	domain := strings.TrimSpace(s.Domain)
	if domain != "" {
		addr = domain
		if (scheme == "http" && port != 80) || (scheme == "https" && port != 443) {
			addr = fmt.Sprintf("%s:%d", domain, port)
		}
	} else {
		ip := cachedPublicIP()
		if ip == "" {
			it.Status = healthWarn
			it.Detail = "读不到这台服务器的公网 IP，外面能不能打开这项测不了。"
			it.Fix = "用手机流量打开网站地址试一下，能开就没问题。"
			return it
		}
		addr = fmt.Sprintf("%s:%d", ip, port)
	}

	url := scheme + "://" + addr + "/"
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			DialContext:       (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- 体检是拿 IP 直连本机站点，证书签给域名必然对不上，不跳过就永远打不开
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		it.Status = healthWarn
		it.Detail = "地址拼不出来，这项没测。"
		return it
	}
	req.Header.Set("User-Agent", "SanyiPanel-Health/1.0")
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		it.Status = healthOK
		it.Detail = fmt.Sprintf("从这台机器往外访问 %s 通了（返回 %d）。", addr, resp.StatusCode)
		return it
	}

	it.Status = healthWarn
	if domain != "" {
		it.Detail = fmt.Sprintf("从这台机器访问 %s 没通。要么域名还没指到本机，要么云服务器的安全组没放行 %d 端口。", addr, port)
		it.Fix = "先用手机流量打开网址试：能开就忽略这条；打不开就去域名管理看 A 记录、去云控制台看安全组。"
	} else {
		it.Detail = fmt.Sprintf("这个站没绑域名，只能用 IP 加端口访问，而 %d 端口从外面连不上。云服务器的安全组默认只开 80 和 443，这个端口多半没放行。", port)
		it.Fix = fmt.Sprintf("去云控制台的安全组里把 %d 端口加进放行列表；不想折腾就给这个站绑个域名，用 80 访问。", port)
	}
	return it
}

func judgeHome(code int, body string, err error, addr string) WPHealthItem {
	it := WPHealthItem{Key: "http", Label: "首页能不能打开", Page: "/sites"}
	if err != nil || code == 0 {
		it.Status = healthBad
		it.Detail = fmt.Sprintf("从服务器内部访问 %s 连不上：%s", addr, plainErr(err))
		it.Fix = "先看下面「PHP 有没有开」和站点开关；都对的话到「我的网站」把站停用再启用，让它重新挂上。"
		return it
	}
	switch {
	case code >= 500:
		it.Status = healthBad
		it.Detail = fmt.Sprintf("返回 %d。多半是 PHP 进程挂了，或者这个站的文件缺东西。", code)
		it.Fix = "到「常用软件」看 PHP-FPM 是不是停着的，重启一次；还不行就生成诊断包看日志。"
	case code >= 400:
		it.Status = healthWarn
		it.Detail = fmt.Sprintf("返回 %d，页面打不开。", code)
		it.Fix = "到「我的网站」看这个站的根目录和伪静态对不对。"
	case code >= 300 && code < 400:
		it.Status = healthWarn
		it.Detail = fmt.Sprintf("返回 %d，被跳到别的地址去了。", code)
		it.Fix = "多半是这个站的地址跟实际访问的对不上（比如带不带端口）。到「我的网站」看站点地址那一栏。"
	case strings.TrimSpace(body) == "":
		it.Status = healthWarn
		it.Detail = fmt.Sprintf("返回 %d，但页面是空的。", code)
		it.Fix = "多半是 PHP 报错被吞了，到「网站日志」看最近的错误。"
	case !strings.Contains(body, "wp-content") && !strings.Contains(body, "wp-includes") && !strings.Contains(strings.ToLower(body), "wordpress"):
		it.Status = healthWarn
		it.Detail = "能打开，但内容不像 WordPress（可能是别的页，或者伪静态没配好）。"
		it.Fix = "到「我的网站」看这个站是不是指向了别的目录。"
	default:
		it.Status = healthOK
		it.Detail = "服务器内部访问返回 200，页面就是 WordPress。"
	}
	return it
}

// parseIniSize 把 "128M" / "1G" / "512K" / "-1" 换成 MB。认不出来返回 0。
func parseIniSize(v string) int64 {
	v = strings.TrimSpace(strings.Trim(v, `"'`))
	if v == "" {
		return 0
	}
	if v == "-1" {
		return -1
	}
	// 不带单位时 PHP 按字节算，和 ini 文件里写 "134217728" 是一回事
	if c := v[len(v)-1]; c >= '0' && c <= '9' {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return 0
		}
		return n / (1024 * 1024)
	}
	mult := int64(1) // 单位统一到 MB
	switch v[len(v)-1] {
	case 'k', 'K':
		mult, v = 0, v[:len(v)-1]
	case 'm', 'M':
		v = v[:len(v)-1]
	case 'g', 'G':
		mult, v = 1024, v[:len(v)-1]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	if mult == 0 { // 千字节，折成兆
		return n / 1024
	}
	return n * mult
}

// plainErr 把系统的技术报错翻成人话。
// 页面上直接甩 "dial tcp 127.0.0.1:3306: connect: connection refused"，
// 只有懂行的人看得懂，小白只会觉得"这面板又坏了"。
func plainErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "connection refused"):
		return "服务没在跑（端口连不上）"
	case strings.Contains(s, "Access denied"), strings.Contains(s, "access denied"):
		return "账号或密码不对"
	case strings.Contains(s, "Unknown database"):
		return "那个库不存在"
	case strings.Contains(s, "no such host"), strings.Contains(s, "server misbehaving"):
		return "地址解析不了"
	case strings.Contains(s, "timeout"), strings.Contains(s, "timed out"), strings.Contains(s, "deadline exceeded"):
		return "等了很久没回应"
	case strings.Contains(s, "permission denied"):
		return "没权限"
	}
	return "连接出了点问题（详细原因写进了面板日志）"
}

// ---------- 采集部分（要读磁盘、跑命令、连库） ----------

// extSetOf 站点用的那个 PHP 装了哪些扩展，名字统一小写去空格。
func extSetOf(ver string) map[string]bool {
	out := map[string]bool{}
	if !isPHPVersion(ver) {
		return out
	}
	for _, e := range phpExtensions(ver) {
		out[extNormalize(e.Name)] = true
	}
	return out
}

// healthFiles WordPress 的文件齐不齐。缺 wp-config.php 就是压根没装成。
func healthFiles(root string) WPHealthItem {
	it := WPHealthItem{Key: "files", Label: "网站文件", Page: "/sites"}
	if root == "" {
		it.Status = healthBad
		it.Detail = "这个站没设根目录。"
		it.Fix = "到「我的网站」把根目录补上。"
		return it
	}
	// 目录根本不在，就别去数里面的文件了——那样只会走成"根目录是空的"，
	// 用户照着把网页传上去也对不上：要传的那个目录得先存在。
	if !dirExists(root) {
		it.Status = healthBad
		it.Detail = "这个网站的目录在服务器上已经不在了（" + root + "）。"
		it.Fix = "点「补一个空目录」把壳建回来再传文件；这个站本来就不要了就直接删站。"
		return it
	}
	need := []string{"wp-config.php", "wp-includes/version.php", "wp-admin/index.php"}
	var missing []string
	for _, f := range need {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			missing = append(missing, f)
		}
	}
	if len(missing) == 0 {
		it.Status = healthOK
		it.Detail = "WordPress 的核心文件都在。"
		return it
	}
	// 一个 WordPress 文件都没有：得分清是"这站本来就不是 WordPress"还是"根目录空着"
	if len(missing) == len(need) {
		if _, err := os.Stat(filepath.Join(root, "wp-includes")); err != nil {
			entries, _ := os.ReadDir(root)
			if len(entries) == 0 {
				it.Status = healthBad
				it.Detail = "根目录是空的，一个文件都没有，访问会是 403。"
				it.Fix = "到「网站文件」把网页传上去，或者点「装 WordPress」。"
				return it
			}
			it.Status = healthWarn
			it.Detail = "这个目录里没有 WordPress，是别的网页。"
			it.Fix = "如果它本来就是个纯网页站，这一项不用管；要装博客就点「装 WordPress」。"
			return it
		}
	}
	it.Status = healthBad
	it.Detail = "缺 " + strings.Join(missing, "、") + "，WordPress 装了一半。"
	it.Fix = "重新装一次 WordPress；还不行就生成诊断包，看是不是下载被掐断了。"
	return it
}

// healthPHPOn 站点有没有开 PHP。没开的话 WordPress 会被当纯文本吐出来。
func healthPHPOn(s Site, isWP bool) WPHealthItem {
	it := WPHealthItem{Key: "php_on", Label: "PHP 有没有开", Page: "/sites"}
	if s.PHPEnabled != 1 {
		if !isWP {
			it.Status = healthOK
			it.Detail = "没开 PHP。这站是纯网页，不用 PHP 也能正常打开。"
			it.Fix = "以后要装博客、装带后台的程序，再来开 PHP。"
			return it
		}
		it.Status = healthBad
		it.Detail = "这个站装的是 WordPress，但 PHP 没开，访问首页会把整段 PHP 代码直接显示出来。"
		it.Fix = "到「我的网站」编辑这个站，把 PHP 打开并选一个版本。"
		return it
	}
	if !isPHPVersion(s.PHPVersion) {
		it.Status = healthBad
		it.Detail = "PHP 是开着的，但版本号是空的，nginx 不知道把请求交给谁。"
		it.Fix = "到「我的网站」重新选一次 PHP 版本。"
		return it
	}
	it.Status = healthOK
	it.Detail = "开着，用的是 PHP " + s.PHPVersion + "。"
	return it
}

// healthPHPMem 读这个版本 php.ini 里的 memory_limit。
func healthPHPMem(s Site) WPHealthItem {
	ini := phpIniPathFor(s.PHPVersion)
	if ini == "" {
		return judgeMem(0)
	}
	raw, err := readTextFile(ini)
	if err != nil {
		return judgeMem(0)
	}
	return judgeMem(parseIniSize(iniValue(raw, "memory_limit")))
}

// healthUploads 上传目录在不在、PHP 那个用户能不能往里写。
// 用网站运行身份去写一个探针文件，root 自己写永远是成功的，测不出真问题。
// ownerScanCap 一次最多看多少个文件。几万个的站遍历一遍要好几秒，
// 体检是点一下就要出结果的东西，不能让人干等；到了上限就如实说"至少"。
const ownerScanCap = 20000

// healthOwners 整棵树的属主对不对。
//
// 为什么要单列这一项：从外面传进来、用别的工具 rsync 过来的文件，属主往往
// 不是网站自己的身份。表现是"文件明明在、网页就是打不开"——一张图 403、
// 整个后台白屏，报错里只说权限不够，看不出是哪一批文件进来的。
// 装完 WordPress 那一刻树是对的，坏是后来坏的，所以这一项要能反复查。
func healthOwners(s Site, root string) WPHealthItem {
	it := WPHealthItem{Key: "owners", Label: "文件属主", Page: "/sites"}
	if strings.TrimSpace(root) == "" {
		it.Status = healthWarn
		it.Detail = "根目录没设，没法查。"
		return it
	}
	runUser := siteRunUser(s.Name)
	if runUser == "" {
		it.Status = healthWarn
		it.Detail = "认不出这个站该用哪个身份跑，没法判属主。"
		return it
	}
	u, err := user.Lookup(runUser)
	if err != nil || u == nil {
		it.Status = healthWarn
		it.Detail = "系统里找不到 " + runUser + " 这个身份，没法判属主。"
		return it
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		it.Status = healthWarn
		it.Detail = "这个身份的编号读不出来，没法判属主。"
		return it
	}
	missing, scanned, capped := countNotOwnedBy(root, uid)
	if missing == 0 {
		it.Status = healthOK
		it.Detail = "看了 " + strconv.Itoa(scanned) + " 个文件，属主都对（" + runUser + "）。"
		if capped {
			it.Detail = "看了前 " + strconv.Itoa(scanned) + " 个文件，属主都对（" + runUser + "）。"
		}
		return it
	}
	it.Status = healthBad
	head := "整站看了 " + strconv.Itoa(scanned) + " 个文件，有 " + strconv.Itoa(missing) + " 个属主不是 " + runUser + "。"
	if capped {
		head = "整站看了前 " + strconv.Itoa(scanned) + " 个文件，已经有 " + strconv.Itoa(missing) + " 个属主不是 " + runUser + "。"
	}
	it.Detail = head + "用别的工具传上来、从别处同步过来的文件会是这样——看着文件在，网页就是打不开、图片破图。"
	it.Fix = "点下面「整站归一」，把这棵树交回给网站自己的身份（文件内容一个字都不动）。"
	return it
}

// countNotOwnedBy 数这棵树里属主不是 uid 的有多少个。
// 只认属主，不看权限位：权限位那一半由「传图片的目录」和建站时的归一管。
// 符号链接不跟进去（Lstat 口径），免得被一个指向 / 的链接带到天涯海角。
func countNotOwnedBy(root string, uid int) (missing, scanned int, capped bool) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if scanned >= ownerScanCap {
			capped = true
			return fs.SkipAll
		}
		scanned++
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			if int(st.Uid) != uid {
				missing++
			}
		}
		return nil
	})
	return missing, scanned, capped
}

func healthUploads(siteName, root string) WPHealthItem {
	it := WPHealthItem{Key: "uploads", Label: "传图片的目录", Page: "/files"}
	if root == "" {
		it.Status = healthWarn
		it.Detail = "根目录没设，没法查。"
		return it
	}
	dir := filepath.Join(root, "wp-content", "uploads")
	if _, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			it.Status = healthWarn
			it.Detail = "传图片的目录建不出来：" + err.Error()
			it.Fix = "到「文件」里手动建一个 wp-content/uploads，权限 755。"
			return it
		}
		chownSiteTree(siteName, dir)
	}
	probe := filepath.Join(dir, ".sanyi-write-test")
	// 用这个站真正的运行身份试写：隔离站是 sw_<站名>，拿 nginx 去试会得出假结论
	user := siteRunUser(siteName)
	if user != "" {
		// 试写的文件这里先不删：写完还要拿前台身份读一次，见下面。
		defer func() { _, _, _ = runAs(user, "rm", []string{"-f", probe}, 5*time.Second) }()
		// 用网站那个身份试写：root 能写不代表 PHP 能写
		_, code, _ := runAs(user, "sh", []string{"-c", "printf 1 > " + shellQuote(probe)}, 10*time.Second)
		if code != 0 {
			it.Status = healthBad
			it.Detail = "PHP 那个用户（" + user + "）写不进上传目录，后台上传图片会报「无法创建目录」。"
			it.Fix = "点下面「修一下权限」，面板会把上传目录交给 PHP 那个用户。"
			it.Page = "/sites"
			return it
		}
		// 写得进不等于访客读得到。php-fpm 的 umask 是 027，它写出来的文件是 0640、
		// 属组是它自己的组，而 nginx 不在那个组里——后台显示上传成功、前台图片全是
		// 破的，请求回来只有 403，从报错里一点看不出是权限。光验"PHP 能写"这一项
		// 是过不了的，必须拿前台那个身份真读一次。
		if wu := webUserInfo(); wu != nil && wu.Name != "" && wu.Name != user {
			if _, rc, _ := runAs(wu.Name, "test", []string{"-r", probe}, 10*time.Second); rc != 0 {
				it.Status = healthBad
				it.Detail = "PHP（" + user + "）写得进去，但网站前台那个身份（" + wu.Name + "）读不到这里面的文件——后台上传会显示成功，前台图片一张都打不开。"
				it.Fix = "点下面「修一下权限」，面板会给站点目录带上 setgid 位，已有的文件也一并交给前台那个身份。"
				it.Page = "/sites"
				return it
			}
		}
	} else if err := os.WriteFile(probe, []byte("1"), 0o644); err != nil {
		it.Status = healthBad
		it.Detail = "上传目录写不进去。"
		it.Fix = "到「文件」里把这个目录的权限改成 755、属主改成网站运行用户。"
		return it
	} else {
		_ = os.Remove(probe)
	}
	it.Status = healthOK
	it.Detail = "目录在，PHP 能往里写，前台也读得到。"
	return it
}

// healthDB 用站点自己的账号连一次库。
// 为什么不用 root：root 连得上不代表站点账号密码对，而站点连不上的表现
// 就是首页一片"数据库连接错误"，用户完全看不懂。
func healthDB(rec *Database, root string) WPHealthItem {
	it := WPHealthItem{Key: "db", Label: "数据库连不连得上", Page: "/databases"}
	if rec == nil {
		// 台账里没这条，不代表这站没库：用户可能把外部库的记录「忘掉」了，
		// wp-config 里照样指着人家那台机器，站跑得好好的。这时候喊"没有配数据库、
		// 去重装 WordPress"是错的动作，会把人往重装这种大坑里带。
		if h := wpConfigDBHost(root); h != "" && !isLocalDBHost(h) {
			it.Status = healthWarn
			it.Detail = "这站用的是外部数据库 " + h + "，面板现在不记着它了，所以查不了通不通。"
			it.Fix = "想让它重新受管，到「数据库」点「连一个外部库」把它登记回来；不想管也行，站照样能跑。"
			return it
		}
		it.Status = healthBad
		it.Detail = "这个站没有配数据库，WordPress 存不了东西。"
		it.Fix = "到「数据库」里给这个站建一个库，然后重装 WordPress。"
		return it
	}
	// 外部库走它自己那台机器；本机库走 socket（比 TCP 快，也不受 bind-address 影响）。
	// 不分开的话，用云数据库的站体检查永远是红的，用户天天看着一个红点没法关掉。
	if rec.External {
		if err := pingExternalDB(*rec); err != nil {
			it.Status = healthBad
			it.Detail = "外部数据库连不上：" + err.Error()
			it.Fix = "去「数据库」点这条的「测一下」看具体原因。密码或白名单变了，要到那台机器上改"
			return it
		}
		it.Status = healthOK
		it.Detail = "连的是外部数据库 " + dbAddrOf(*rec) + "，通的"
		return it
	}
	cfg := mysql.NewConfig()
	cfg.User = rec.Account
	cfg.Passwd = rec.Password
	cfg.DBName = rec.Name
	cfg.Timeout = 3 * time.Second
	cfg.ReadTimeout = 5 * time.Second
	if sock := dbFindSocket(); sock != "" {
		cfg.Net = "unix"
		cfg.Addr = sock
	} else {
		cfg.Net = "tcp"
		cfg.Addr = net.JoinHostPort("127.0.0.1", "3306")
	}
	pool, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		it.Status = healthBad
		it.Detail = "连接参数有问题：" + err.Error()
		return it
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		it.Status = healthBad
		it.Detail = "用这个站的账号连库失败：" + plainErr(err)
		it.Fix = "到「数据库」看这个库的账号密码，和网站里 wp-config.php 写的是不是一样；数据库服务没起来也会这样。"
		return it
	}
	// 再确认 WordPress 的表真的在（空库也能连上，但那是没装成）
	var n int
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name LIKE 'wp_%'", rec.Name).Scan(&n); err == nil {
		if n == 0 {
			it.Status = healthWarn
			it.Detail = "库能连上，但里面没有 WordPress 的表。"
			it.Fix = "重新装一次 WordPress，让它把表建起来。"
			return it
		}
	}
	it.Status = healthOK
	it.Detail = fmt.Sprintf("用站点自己的账号连上了「%s」，WordPress 的表在。", rec.Name)
	return it
}

// healthWPAddr 查 WordPress 库里记的站点地址跟"这个站现在该用的地址"一致不一致。
//
// 为什么要单拎成一项：地址对不上时站"能打开"，但访客每开一页都被 WordPress
// 301 甩回旧地址——域名白绑、证书白签。以前体检只在首页那一项里报一句
// "被跳到别的地址去了"，用户照着那句话既看不出是哪两个地址不一样，也没地方点一下改。
func healthWPAddr(s Site) WPHealthItem {
	it := WPHealthItem{Key: "wp_addr", Label: "WordPress 记的地址", Status: healthOK}
	conf, ok := readWPSiteConf(s)
	if !ok {
		it.Detail = "这站不是 WordPress，不用管这一项。"
		return it
	}
	want := wpTargetURL(s, siteHasCert(s))
	if !isLocalDBHost(conf.DBHost) {
		it.Status = healthWarn
		it.Detail = "这站的 WordPress 库在别的机器上（" + conf.DBHost + "），面板看不到它记的地址，也就没法替你改。"
		it.Fix = "到那台机器的 WordPress 后台「设置 → 常规」，把两个地址都填成 " + want
		return it
	}
	if !sqlIdentRe.MatchString(conf.DBName) || !sqlIdentRe.MatchString(conf.Prefix) {
		it.Status = healthWarn
		it.Detail = "WordPress 配置里的库名或表前缀读着不对，面板没敢照着查。"
		it.Fix = "到 WordPress 后台「设置 → 常规」核对一下站点地址。"
		return it
	}
	cur, err := wpOptionValue(conf.DBName, conf.Prefix, "siteurl")
	if err != nil {
		it.Status = healthWarn
		it.Detail = "没读到 WordPress 里记的地址（" + plainErr(err) + "）。"
		it.Fix = "到 WordPress 后台「设置 → 常规」核对一下站点地址。"
		return it
	}
	it.Status, it.Detail, it.Fix = wpAddrVerdict(cur, want)
	return it
}

// wpAddrVerdict 把"库里记的地址"跟"这个站该用的地址"摆一起判。拆成纯函数方便单测。
func wpAddrVerdict(cur, want string) (status, detail, fix string) {
	cur = strings.TrimRight(strings.TrimSpace(cur), "/")
	want = strings.TrimRight(strings.TrimSpace(want), "/")
	if cur == "" {
		return healthWarn, "WordPress 里没记着站点地址（是空的），打开网站会乱跳。",
			"点下面的「把地址改过来」，面板会把它填成 " + want
	}
	if cur == want {
		return healthOK, "WordPress 里记的是 " + cur + "，跟现在该用的一致。", ""
	}
	return healthWarn,
		"WordPress 里记的是 " + cur + "，这个站现在该用 " + want +
			"。访客一打开就会被甩回旧地址，绑好的域名、签好的证书都白弄了。",
		"点下面的「把地址改过来」，面板直接改库里那两行，不用你登 WordPress 后台。"
}

// probeHome 从服务器内部访问一次首页。外面打不开的原因有千百种，
// 但"本机都打不开"一定是面板这边的问题，先把这个排掉。
func probeHome(s Site) WPHealthItem {
	port := sitePortOf(s)
	host := strings.TrimSpace(s.Domain)
	if host == "" {
		host = "127.0.0.1"
	}
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	// 端口不是 80/443 的站，Host 头必须带上端口。少了端口，WordPress 就认为
	// 来的不是自己的地址，回一个 301 跳回带端口的地址——体检看到 301 加空页面，
	// 会误报"返回 200，但页面是空的"，把人往查 PHP 日志上带。
	if (scheme == "http" && port != 80) || (scheme == "https" && port != 443) {
		host = fmt.Sprintf("%s:%d", host, port)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	url := scheme + "://" + addr + "/"

	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- 同上：本机回环 IP 连站点，域名与证书必然不匹配
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 4 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return judgeHome(0, "", err, addr)
	}
	req.Host = host
	req.Header.Set("User-Agent", "SanyiPanel-Health/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return judgeHome(0, "", err, addr)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	return judgeHome(resp.StatusCode, string(body), nil, addr)
}

// ---------- 接口 ----------

// apiSiteHealth 随时能查一台站的体检。装完 WordPress 的完成页会立刻调一次，
// 以后的巡检也走这里，修好之后回来再点一下就能看到变绿。
func apiSiteHealth(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var site *Site
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s := db.Sites[i]
			site = &s
			break
		}
	}
	if site == nil {
		failJSON(w, "站点不存在", 1)
		return
	}
	var rec *Database
	for i := range db.Dbs {
		if db.Dbs[i].SiteName == site.Name {
			d := db.Dbs[i]
			rec = &d
			break
		}
	}
	h := checkSite(*site, rec)
	okJSON(w, h, h.Summary)
}

// apiSiteHealthFix 修体检里发现的小毛病。现在只开放"权限"这一种，
// 不是通用修理工——每个动作都要写清改了什么，不能让一个接口变成万能后门。
func apiSiteHealthFix(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		failJSON(w, "请求内容看不懂", 1)
		return
	}
	var site *Site
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s := db.Sites[i]
			site = &s
			break
		}
	}
	if site == nil {
		failJSON(w, "站点不存在", 1)
		return
	}
	if !canTouchSite(r, site) {
		failJSON(w, "这个站点不属于你，不能操作", 1)
		return
	}
	switch body.Action {
	case "addr":
		// 不是 WordPress、或者站停着的时候，同步函数会安静地返回"没改、也不说话"。
		// 那份沉默在页面上会被读成"地址本来就是对的"——对非 WP 站是纯瞎话，
		// 所以这两种情况在这里先说清楚，别让沉默替我们撒谎。
		// 这两种情况只回一句话，不回体检：checkSite 会真去打开首页（最多等 5 秒），
		// 而现在整条请求是拿着全局写锁的，锁里等 5 秒等于全站卡 5 秒。
		// 前端拿到空结果会重新拉一次体检，那次走读锁，不堵人。
		if !wpInstalled(siteDocRoot(*site)) {
			okJSON(w, nil, "这个站不是 WordPress，没有要改的地址。")
			return
		}
		if site.Status != 1 {
			okJSON(w, nil, "这个站现在是停用状态，先把站启用，再改地址。")
			return
		}
		// 只改 WordPress 库里 siteurl / home 两行；库在别的机器上时函数自己会拒绝并给话。
		// 这里必须用 Locked 那份——外层 storeGuard 已经拿着写锁，再取一次就是自锁。
		changed, note := syncWordPressForSiteLocked(*site)
		if !changed {
			msg := "没改：WordPress 里记的地址本来就是对的"
			if note != "" {
				msg = note
			}
			okJSON(w, nil, msg)
			return
		}
		db.logOp(sessionOf(r).Username, "修 WordPress 地址", site.Name)
		// 不回体检：checkSite 会真打开首页（最多 5 秒），现在手里拿着全局写锁；
		// 前端拿到空结果会重新拉一次，那次走读锁。
		okJSON(w, nil, "改好了。"+note)
	case "perms":
		root := siteDocRoot(*site)
		dir := filepath.Join(root, "wp-content", "uploads")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			failJSON(w, "建目录都失败了："+err.Error(), 1)
			return
		}
		if err := chownSiteTree(site.Name, dir); err != nil {
			failJSON(w, "改权限失败："+err.Error(), 1)
			return
		}
		db.logOp(sessionOf(r).Username, "修上传目录权限", site.Name)
		// 改完立刻复查一遍再回话：chown 报成功不代表 PHP 真能写了（可能还有 selinux、ACL）。
		// 与其让用户看到"改好了"却还是红的，不如直接给一份新的体检结果。
		rec := dbBySiteName(site.Name)
		h := checkSite(*site, rec)
		msg := "改好了"
		for _, it := range h.Items {
			if it.Key == "uploads" && it.Status != healthOK {
				msg = "命令跑完了，但传图片的目录还是写不进——这台机器可能有更严的权限设置，看下面的说明"
			}
		}
		okJSON(w, h, msg)
	case "own":
		// 整站属主归一。装完 WordPress 那一刻树是对的，坏是后来坏的：用别的工具
		// 传上来、从别处 rsync 过来、恢复半截被打断，都会留下一批属主不对的文件。
		// 表现是"文件明明在、网页就是打不开"，报错只说权限不够，看不出是哪批文件。
		root := siteDocRoot(*site)
		if strings.TrimSpace(root) == "" {
			failJSON(w, "这个站没设根目录，不知道该归哪棵树", 1)
			return
		}
		if _, err := os.Stat(root); err != nil {
			failJSON(w, "这个网站的目录在服务器上已经不在了（"+root+"）。回「我的网站」在那一行点「补一个空目录」再来归属主", 1)
			return
		}
		if err := chownSiteTree(site.Name, root); err != nil {
			failJSON(w, "改属主失败："+err.Error(), 1)
			return
		}
		db.logOp(sessionOf(r).Username, "整站属主归一", site.Name)
		h := checkSite(*site, dbBySiteName(site.Name))
		msg := "整站归好了，文件内容一个字没动"
		for _, it := range h.Items {
			if it.Key == "owners" && it.Status != healthOK {
				msg = "命令跑完了，但还有文件的属主不对——可能有目录不让读、或者被别的东西锁着，看下面的说明"
				break
			}
		}
		okJSON(w, h, msg)
	default:
		failJSON(w, "不认识的修法："+body.Action, 1)
	}
}

// wpConfigDBHost 从 wp-config.php 里读 DB_HOST。读不出来回空串，不猜。
var wpHostRe = regexp.MustCompile(`define\(\s*['"]DB_HOST['"]\s*,\s*['"]([^'"]*)['"]\s*\)`)

func wpConfigDBHost(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "wp-config.php")) // #nosec G304,G703 -- root 是站点根目录，文件名固定 wp-config.php
	if err != nil {
		return ""
	}
	m := wpHostRe.FindSubmatch(raw)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(string(m[1]))
}

// isLocalDBHost 判断 wp-config 里的库地址是不是"就在这台机器上"。
// 带端口的 127.0.0.1:3306、socket 写法（localhost:/tmp/x.sock）都算本机。
func isLocalDBHost(h string) bool {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return false
	}
	if i := strings.Index(h, ":"); i > 0 {
		h = h[:i]
	}
	switch h {
	case "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	}
	return false
}
