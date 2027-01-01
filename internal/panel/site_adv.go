package panel

// 站点「进阶」三项：防盗链、下载限速、自定义响应头。
//
// 为什么单独一个文件：这三样都要落到生成的 nginx 配置里，校验、片段拼装、
// 「怎么跟用户解释」是一整套话，散在 handlers_api.go 里会和建站主流程缠在一起。
//
// 三条口径：
//   1. 全空就是什么都不加——老站升级上来生成的配置必须跟以前一个字节都不差。
//   2. 校验放在生成配置这一层，不只在接口层：配置是要 reload 进系统的，
//      少校验一处，坏的那一行就变成整台机器 nginx -t 失败、所有站一起起不来。
//   3. 不给没绑域名的站开防盗链：它靠 IP 打开，referer 是 IP，认不出来会把自己也挡掉。

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	// 一个响应头的名字：只认字母、数字、连字符，长度 1~64。
	reHeaderName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// 防盗链管的文件：站上的图片、音视频。别人网站直接引用这些地址会被挡。
const leechExt = `jpe?g|png|gif|webp|bmp|svg|ico|mp4|webm|mp3|m4a|wav|flac`

// 限速管的文件：压缩包、安装包、镜像这类"一个大文件能跑很久"的东西。
// 图片不在里面——给图片限速等于让页面加载变慢，不是用户想要的效果。
const downloadExt = `zip|rar|7z|tar|gz|bz2|xz|apk|exe|msi|iso|dmg|pkg`

// siteAdvConf 把站点进阶设置变成 nginx 片段。
//
// head 放在 server 块里（自定义响应头），loc 是一到两段 location（防盗链、限速）。
// 三项都没设时两者都是空字符串，调用方按原样拼装，生成的配置与以前完全一致。
func siteAdvConf(adv SiteAdv, domain string) (head, loc string, err error) {
	antiLeech := adv.AntiLeech != 0
	rateKB := adv.RateKB
	headers := strings.TrimSpace(adv.Headers)
	if !antiLeech && rateKB == 0 && headers == "" && strings.TrimSpace(adv.Rewrite) == "" {
		return "", "", nil
	}
	if adv.AntiLeech != 0 && adv.AntiLeech != 1 {
		return "", "", fmt.Errorf("防盗链只有开和关两个值")
	}

	// ---- 自定义响应头 ----
	var hb strings.Builder
	if headers != "" {
		n := 0
		for _, line := range strings.Split(headers, "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if line == "" {
				continue
			}
			n++
			if n > 20 {
				return "", "", fmt.Errorf("响应头最多 20 条")
			}
			name, val, ok := strings.Cut(line, ":")
			if !ok {
				return "", "", fmt.Errorf("响应头「%s」少了冒号，写法是「名字: 值」", line)
			}
			name = strings.TrimSpace(name)
			val = strings.TrimSpace(val)
			if !reHeaderName.MatchString(name) {
				return "", "", fmt.Errorf("响应头名字「%s」不对，只能用字母、数字和连字符", name)
			}
			if val == "" {
				return "", "", fmt.Errorf("响应头「%s」只有名字没有值", name)
			}
			if len([]rune(val)) > 256 {
				return "", "", fmt.Errorf("响应头「%s」的值太长了，最多 256 个字", name)
			}
			// 引号、分号、花括号会把这一行提前截断或把配置结构弄坏，
			// 剩下的半行就成了谁也看不懂的 nginx 报错。
			if strings.ContainsAny(val, "\";{}") || strings.ContainsAny(val, "\n\r") {
				return "", "", fmt.Errorf("响应头「%s」的值里不能有引号、分号、花括号", name)
			}
			hb.WriteString("    add_header " + name + " \"" + val + "\" always;\n")
		}
	}
	head = hb.String()

	// ---- 自定义伪静态规则 ----
	//
	// 为什么是"自己写"而不是"选模板"：PHP 站的配置本来就是
	// try_files $uri $uri/ /index.php?$args，WordPress、Laravel、现行 ThinkPHP
	// 靠这一条内页就能打开；摆一排"伪静态模板"挑着点，点完页面不会有任何变化，
	// 是典型的空转按钮。真需要动的是老链接改版（把 /a/123.html 指到 /a.php?id=123）、
	// 整站换域名 301 这类，一两条 rewrite 就说清了。
	//
	// 只认 rewrite 和 return：if、location、proxy_pass 这些会把配置结构改坏，
	// 写错不是"这个站打不开"，而是整台机器 nginx -t 失败、所有站一起起不来。
	if strings.TrimSpace(adv.Rewrite) != "" {
		rw, rerr := siteAdvRewrite(adv.Rewrite)
		if rerr != nil {
			return "", "", rerr
		}
		head += rw
	}

	// ---- 防盗链 ----
	var lb strings.Builder
	if antiLeech {
		if strings.TrimSpace(domain) == "" {
			return "", "", fmt.Errorf("这个站还没绑域名，防盗链会把你自己也挡住（用 IP 打开时 referer 是 IP，认不出来）。先绑上域名再开")
		}
		allow := ""
		seen := map[string]bool{}
		cnt := 0
		for _, raw := range strings.FieldsFunc(adv.LeechAllow, func(r rune) bool {
			return r == ',' || r == '，' || r == ' ' || r == '\n' || r == '\t'
		}) {
			d := strings.ToLower(strings.TrimSpace(raw))
			if d == "" || seen[d] {
				continue
			}
			if !validDomain(d) {
				return "", "", fmt.Errorf("额外允许的域名「%s」看着不对，只填域名本身", raw)
			}
			seen[d] = true
			cnt++
			if cnt > 10 {
				return "", "", fmt.Errorf("额外允许的域名最多 10 个")
			}
			if d == strings.ToLower(strings.TrimSpace(domain)) {
				continue // 本站域名已经在 server_names 里，不必再写一遍
			}
			allow += " " + d
			// 主域名允许，它的 www 也一起允许，不然访客从 www 打开时图片全裂。
			if !strings.HasPrefix(d, "www.") {
				allow += " www." + d
			}
		}
		lb.WriteString("    # 防盗链：只许本站页面引用图片和音视频\n")
		lb.WriteString("    location ~* \\.(" + leechExt + ")$ {\n")
		lb.WriteString("        valid_referers none blocked server_names" + allow + ";\n")
		lb.WriteString("        if ($invalid_referer) {\n")
		lb.WriteString("            return 403;\n")
		lb.WriteString("        }\n")
		lb.WriteString("    }\n")
	}

	// ---- 下载限速 ----
	if rateKB != 0 {
		if rateKB < 16 || rateKB > 102400 {
			return "", "", fmt.Errorf("限速只能在 16 KB/s 到 100 MB/s 之间，或者选不限")
		}
		lb.WriteString("    # 下载限速：压缩包、安装包这类大文件\n")
		lb.WriteString("    location ~* \\.(" + downloadExt + ")$ {\n")
		lb.WriteString("        limit_rate " + itoa(rateKB) + "k;\n")
		lb.WriteString("    }\n")
	}
	loc = lb.String()
	return head, loc, nil
}

// 自定义伪静态规则的边界。行数和长度卡死，是为了让"配置有多大"这件事始终有上限：
// 这个框的内容会被塞进每个 server 块，写一篇小作文进来，reload 一次就够呛。
const (
	maxAdvRuleLines = 20
	maxAdvRuleBytes = 512
)

var rewriteFlags = map[string]bool{
	"last": true, "break": true, "redirect": true, "permanent": true,
}

// return 的状态码只认三位数。
var reRewriteStatus = regexp.MustCompile(`^[2-5][0-9][0-9]$`)

// siteAdvRewrite 把用户自己写的伪静态规则变成 server 块里的几行。
//
// 一行一条，必须以分号结尾。花括号、引号、井号一律不收：它们能把 server 块
// 的结构改坏，坏掉之后不是"这个站打不开"，而是整台机器 nginx -t 失败、
// 所有站一起起不来——这跟"只在生成配置这一层校验"是同一条理由。
func siteAdvRewrite(s string) (string, error) {
	var b strings.Builder
	b.WriteString("    # 自定义伪静态规则（自己填的）\n")
	n := 0
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		n++
		if n > maxAdvRuleLines {
			return "", fmt.Errorf("伪静态规则最多 %d 行", maxAdvRuleLines)
		}
		if len(line) > maxAdvRuleBytes {
			return "", fmt.Errorf("第 %d 行太长了，一行最多 %d 个字符", n, maxAdvRuleBytes)
		}
		if strings.ContainsAny(line, "{}") {
			return "", fmt.Errorf("第 %d 行带花括号。花括号等于自己另开一块，会把整台机器的配置弄坏，这里不收；规则本来带 if 或 location 块的，这个框放不下", n)
		}
		if strings.ContainsAny(line, "\"'#`") {
			return "", fmt.Errorf("第 %d 行带引号、井号或反引号，这里不收", n)
		}
		if !strings.HasSuffix(line, ";") {
			return "", fmt.Errorf("第 %d 行结尾少了分号", n)
		}
		body := strings.TrimSpace(strings.TrimSuffix(line, ";"))
		f := strings.Fields(body)
		if len(f) == 0 {
			return "", fmt.Errorf("第 %d 行是空的", n)
		}
		switch f[0] {
		case "rewrite":
			if len(f) < 3 {
				return "", fmt.Errorf("第 %d 行的 rewrite 不完整，写法是「rewrite 旧地址 新地址 permanent;」", n)
			}
			// 四段以上，最后一段必须是允许的标志。
			if len(f) >= 4 && !rewriteFlags[f[len(f)-1]] {
				return "", fmt.Errorf("第 %d 行的 rewrite 结尾「%s」不对，只能是 last、break、redirect、permanent", n, f[len(f)-1])
			}
			// 只写了「rewrite 旧 新」，没带标志：nginx 会一路重写到报
			// 「rewrite or internal redirection cycle」，页面直接 500。
			// 这里替用户补一个 last——补的是默认该有的行为，不是改他写的规则。
			if len(f) == 3 {
				body += " last"
			}
		case "return":
			if len(f) < 2 || !reRewriteStatus.MatchString(f[1]) {
				return "", fmt.Errorf("第 %d 行的 return 要写三位状态码，比如「return 301 https://新域名$request_uri;」", n)
			}
		default:
			return "", fmt.Errorf("第 %d 行以「%s」开头，这个框只认 rewrite 和 return 两种写法", n, f[0])
		}
		b.WriteString("    " + body + ";\n")
	}
	return b.String(), nil
}

// siteAdvSummary 把人能看懂的一句"这个站设了什么"给页面用。
// 全默认返回空串，页面上就不显示那一行。
func siteAdvSummary(adv SiteAdv) string {
	var parts []string
	if adv.AntiLeech == 1 {
		s := "防盗链开着"
		if strings.TrimSpace(adv.LeechAllow) != "" {
			s += "（另外允许 " + adv.LeechAllow + "）"
		}
		parts = append(parts, s)
	}
	if adv.RateKB > 0 {
		if adv.RateKB >= 1024 {
			parts = append(parts, fmt.Sprintf("大文件限速 %g MB/s", float64(adv.RateKB)/1024))
		} else {
			parts = append(parts, "大文件限速 "+itoa(adv.RateKB)+" KB/s")
		}
	}
	if n := countHeaderLines(adv.Headers); n > 0 {
		parts = append(parts, "自定义响应头 "+itoa(n)+" 条")
	}
	if n := countHeaderLines(adv.Rewrite); n > 0 {
		parts = append(parts, "伪静态规则 "+itoa(n)+" 条")
	}
	// 自动备份：列表上一眼能看出哪些站有兜底、哪些上次没成。
	// 具体原因（磁盘满、打包失败）放在编辑弹窗里，列表这行只给结论。
	if adv.AutoBackup == 1 {
		switch {
		case adv.AutoBackupLastErr != "":
			parts = append(parts, "自动备份上次没成")
		case adv.AutoBackupLastOK != "":
			parts = append(parts, "自动备份开着")
		default:
			parts = append(parts, "自动备份开着（还没跑过）")
		}
	}
	return strings.Join(parts, "，")
}

// countHeaderLines 数一下自定义响应头有几条（空行不算）。
func countHeaderLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
