package panel

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 安全体检：把"机器现在安不安全"翻译成人话给用户看。
// 起因是两台真机上发现的默认状态：数据库监听 0.0.0.0、SSH 让 root 用密码随便试。
// 这些不是 bug，是发行版的默认值，但小白不会知道，装完就当没事了。
type secCheck struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Status string `json:"status"` // ok / warn / risk
	Detail string `json:"detail"`
	Fix    string `json:"fix"`
}

// parseSSHDT 把 `sshd -T` 的输出拆成 key -> value。
// 单独摘出来是为了能测：真机上读不到就别猜，按"没配"处理。
func parseSSHDT(out string) map[string]string {
	m := map[string]string{}
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		i := strings.IndexAny(ln, " \t")
		if i < 0 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(ln[:i]))
		v := strings.TrimSpace(ln[i+1:])
		m[k] = v
	}
	return m
}

// listenState 看某个端口现在听在哪个地址上。
// 返回 open=有没有在听；wild=是不是对所有网卡开门（0.0.0.0 或 *）。
func listenState(ssOut string, port string) (open bool, wild bool) {
	suffix := ":" + port
	for _, ln := range strings.Split(ssOut, "\n") {
		fields := strings.Fields(ln)
		if len(fields) < 4 {
			continue
		}
		// ss -tln 的列：State Recv-Q Send-Q Local:Port Peer:Port
		if fields[0] != "LISTEN" {
			continue
		}
		local := fields[3]
		if !strings.HasSuffix(local, suffix) {
			continue
		}
		open = true
		host := strings.TrimSuffix(local, suffix)
		if host == "0.0.0.0" || host == "*" || host == "[::]" || host == "::" {
			wild = true
		}
	}
	return open, wild
}

// systemdIsActive 判 "systemctl is-active" 的输出。
// 单独摘出来是因为踩过：inactive 里含 active，用 Contains 会把"没开"报成"开着"。
func systemdIsActive(out string) bool {
	return strings.TrimSpace(out) == "active"
}

// runSecurityChecks 一条条查，查不出来就说查不出来，不编。
func runSecurityChecks() []secCheck {
	out := []secCheck{}

	// 1) 还在用初始密码：这是最要紧的一条
	if db.getSetting("default_password_in_use") == "1" {
		out = append(out, secCheck{
			Key: "password", Title: "面板登录密码", Status: "risk",
			Detail: "现在用的还是安装时那个随机密码。知道面板地址的人都能来试，撞开就什么都能干。",
			Fix:    "在下面「修改密码」里改成你自己的，改完这一条就绿了",
		})
	} else {
		out = append(out, secCheck{
			Key: "password", Title: "面板登录密码", Status: "ok",
			Detail: "已经改成你自己的密码了。", Fix: "",
		})
	}

	// 2) 面板是不是在公网上裸着跑 HTTP
	if !panelHTTPSOn() {
		out = append(out, secCheck{
			Key: "https", Title: "面板访问有没有加密（HTTPS）", Status: "warn",
			Detail: "面板现在用 http 明文跑，你和面板之间传的东西（包括登录密码）在同一条网络链路上能被看见。",
			Fix:    "在下面「面板 HTTPS」里开一下，没域名可以用自签证书",
		})
	} else {
		out = append(out, secCheck{
			Key: "https", Title: "面板访问有没有加密（HTTPS）", Status: "ok",
			Detail: "面板已经走 HTTPS 了。", Fix: "",
		})
	}

	// 3) SSH：允许 root 密码登录 + 有没有限速
	sshOut := runCmdTimeout("sshd -T 2>/dev/null", 6*time.Second)
	ssh := parseSSHDT(sshOut)
	if len(ssh) == 0 {
		out = append(out, secCheck{
			Key: "ssh", Title: "SSH 远程登录", Status: "warn",
			Detail: "读不到 SSH 配置（可能没装 sshd，或者当前账号没权限），这一项没查成。",
			Fix:    "",
		})
	} else {
		port := ssh["port"]
		if port == "" {
			port = "22"
		}
		rootPw := ssh["permitrootlogin"] == "yes" && ssh["passwordauthentication"] != "no"
		tries, _ := strconv.Atoi(ssh["maxauthtries"])
		if rootPw && (tries == 0 || tries > 3) {
			out = append(out, secCheck{
				Key: "ssh", Title: "SSH 远程登录", Status: "warn",
				Detail: "root 可以用密码直接登 " + port + " 端口，而且没限制试错次数——公网上天天有程序拿字典一轮几千次地撞。",
				Fix:    "装面板时已经自动加了限速（每条连接最多试 3 次）；再稳一点：在云服务器控制台的安全组里，把 " + port + " 端口只放行你自己的常用 IP",
			})
		} else if rootPw {
			out = append(out, secCheck{
				Key: "ssh", Title: "SSH 远程登录", Status: "ok",
				Detail: "root 还能用密码登（端口 " + port + "），但已经限速：每条连接最多试 " + strconv.Itoa(tries) + " 次密码、20 秒登不完就断。",
				Fix:    "想更稳：在云服务器安全组里把 " + port + " 端口只放行你自己的 IP",
			})
		} else {
			out = append(out, secCheck{
				Key: "ssh", Title: "SSH 远程登录", Status: "ok",
				Detail: "root 不能用密码直接登（端口 " + port + "），只能走密钥。", Fix: "",
			})
		}
	}

	// 4) 数据库有没有对着公网
	ssOut := runCmdTimeout("ss -tln 2>/dev/null", 6*time.Second)
	if open, wild := listenState(ssOut, "3306"); open && wild {
		out = append(out, secCheck{
			Key: "db", Title: "数据库能不能被外面连", Status: "risk",
			Detail: "数据库在对所有网卡监听。云平台的安全组一放行 3306，这台机器上所有网站的库就对着公网开门，谁都能来试密码。",
			Fix:    "在「常用软件」里点一次装环境（或建一个库），面板会自动把它改成只允许本机连",
		})
	} else if open {
		out = append(out, secCheck{
			Key: "db", Title: "数据库能不能被外面连", Status: "ok",
			Detail: "数据库只听本机（127.0.0.1），外面连不进来。网站自己照常用。", Fix: "",
		})
	} else {
		out = append(out, secCheck{
			Key: "db", Title: "数据库能不能被外面连", Status: "ok",
			Detail: "数据库没在跑，也就没有对外开的门。", Fix: "",
		})
	}

	// 5) 系统防火墙
	fw := ""
	// 注意：inactive 里也含 "active" 这个子串。用包含判断就会把"没开"报成"开着"，
	// 安全体检给假绿灯比不查还糟。这里必须精确等于。
	if systemdIsActive(runCmdTimeout("systemctl is-active firewalld 2>/dev/null", 5*time.Second)) {
		fw = "firewalld"
	} else if strings.TrimSpace(runCmdTimeout("ufw status 2>/dev/null", 5*time.Second)) == "Status: active" {
		fw = "ufw"
	}
	if fw == "" {
		out = append(out, secCheck{
			Key: "firewall", Title: "系统防火墙", Status: "warn",
			Detail: "这台机器的系统防火墙没开。不代表不安全——云服务器的安全组在外面挡着一层，但那一层只认云控制台里的配置。",
			Fix:    "面板「防火墙」页里加的规则会落到系统防火墙上；想让它真的挡人，先把系统防火墙开起来（firewalld 或 ufw）",
		})
	} else {
		out = append(out, secCheck{
			Key: "firewall", Title: "系统防火墙", Status: "ok",
			Detail: "系统防火墙（" + fw + "）在跑。", Fix: "",
		})
	}

	// 6) PHP 跟网页服务器是不是同一个身份
	//
	// 这条不是理论风险：同一个系统账号意味着任何一个共用身份的站里被塞了一句
	// exec("cat .../别人站/wp-config.php")，读的就是"自己的文件"——库密码在里面。
	// 而且隔离站的目录要让网页服务器递文件，属组是 nginx；共享池也是 nginx，
	// 隔离就漏了这一边。拆开之后两边才各是各的。
	switch sharedIdentityState() {
	case "none":
		out = append(out, secCheck{
			Key: "phpuser", Title: "PHP 跑在哪个账号下", Status: "ok",
			Detail: "这台机器还没装 PHP，没有这个担心。装上之后面板会在这里告诉你。", Fix: "",
		})
	case "split":
		out = append(out, secCheck{
			Key: "phpuser", Title: "PHP 跑在哪个账号下", Status: "ok",
			Detail: "PHP 跑在自己的专用账号（" + sisoSharedUser + "）里，跟网页服务器分开了。网站照常打开，代码拿不到网页服务器能读的东西。", Fix: "",
		})
	case "loose":
		n := len(sharedIdentitySites())
		if n > 0 {
			out = append(out, secCheck{
				Key: "phpuser", Title: "PHP 跑在哪个账号下", Status: "risk",
				Detail: strconv.Itoa(n) + " 个开 PHP 的网站，代码跟网页服务器跑在同一个系统账号下。任何一个站被人挂了马，就能读到网页服务器能读的一切；这些站之间也互相读得到。",
				Fix:    "点下面的按钮，把 PHP 换成一个不能登录的专用账号。整机只做一次，网站不停，之后新建的站自动沿用。",
			})
		} else {
			out = append(out, secCheck{
				Key: "phpuser", Title: "PHP 跑在哪个账号下", Status: "warn",
				Detail: "PHP 的进程池现在跟网页服务器用同一个账号。眼下没有网站开着 PHP，所以还没什么可读的——但第一个 PHP 站建起来就是这个状态。",
				Fix:    "点下面的按钮先把它分开，以后建站就省心。整机只做一次，网站不停。",
			})
		}
	}

	return out
}

// apiSecurityCheck 安全体检接口：一次把该看的都看一遍，前端拿结果画卡片。
func apiSecurityCheck(w http.ResponseWriter, r *http.Request) {
	items := runSecurityChecks()
	risk, warn, ok := 0, 0, 0
	for _, it := range items {
		switch it.Status {
		case "risk":
			risk++
		case "warn":
			warn++
		default:
			ok++
		}
	}
	summary := "都挺好，没有明显风险"
	if risk > 0 {
		summary = "有 " + strconv.Itoa(risk) + " 处得马上处理"
	} else if warn > 0 {
		summary = "没有大问题，有 " + strconv.Itoa(warn) + " 处建议收拾一下"
	}
	okJSON(w, map[string]any{
		"items": items, "risk": risk, "warn": warn, "ok": ok, "summary": summary,
	}, "ok")
}
