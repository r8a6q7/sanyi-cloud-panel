package panel

import (
	"net"
	"net/http"
	"strings"
	"time"
)

type onboardHostCheck struct {
	Key    string   `json:"key"`     // apex / www
	Host   string   `json:"host"`    // 实际查的那个名字
	HostCN string   `json:"host_cn"` // 页面上显示用：中文域名翻回中文，别甩 xn--
	State  string   `json:"state"`   // point / other / none / error
	IPs    []string `json:"ips,omitempty"`
	Line   string   `json:"line"` // 一句人话，页面上直接显示
}

type onboardCheck struct {
	Domain    string           `json:"domain"`    // 台账里存的那个（ASCII）
	DomainCN  string           `json:"domain_cn"` // 页面显示用，中文域名翻回来
	Input     string           `json:"input"`     // 用户原样填的
	MainHost  string           `json:"main_host"` // 用户填的那个（决定谁是主地址）
	OtherHost string           `json:"other_host"`
	MainIsWWW bool             `json:"main_is_www"`
	Apex      onboardHostCheck `json:"apex"`
	WWW       onboardHostCheck `json:"www"`
	ApexOK    bool             `json:"apex_ok"`
	WWWOK     bool             `json:"www_ok"`
	BothOK    bool             `json:"both_ok"`
	// 域名已经被别的站用了：向导到这儿就得停，别让用户白跑一趟。
	TakenSite   string `json:"taken_site,omitempty"`
	TakenSiteID int    `json:"taken_site_id,omitempty"`
	// 这个域名本来就属于某个站：那就不该"再建一个"，应该走"给它补证书/补跳转"
	OwnSite   string `json:"own_site,omitempty"`
	OwnSiteID int    `json:"own_site_id,omitempty"`
	// 本机 80 有没有人在听。只听本机，外面能不能连进来要看安全组和备案，
	// 面板在这儿不替用户下结论。
	Port80     bool   `json:"port80"`
	Port80Line string `json:"port80_line"`
	SiteName   string `json:"site_name"` // 建议的站名
	Advice     string `json:"advice"`    // 一句话总结，页面顶部显示
	// 能不能往下走：两条都不通就别往下走，先把解析弄对
	CanGo bool `json:"can_go"`
}

// cleanDomainInput 把用户可能粘进来的整条网址收拾成纯域名。
// 小白经常连 http:// 和结尾的斜杠一起粘进来，不收拾就会当成"域名不合法"。
func cleanDomainInput(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return ""
	}
	d = strings.TrimPrefix(d, "https://")
	d = strings.TrimPrefix(d, "http://")
	if i := strings.IndexAny(d, "/?#"); i >= 0 {
		d = d[:i]
	}
	if i := strings.Index(d, ":"); i >= 0 {
		d = d[:i]
	}
	d = strings.TrimSuffix(d, ".")
	if ascii, err := domainToASCII(d); err == nil && ascii != "" {
		d = ascii
	}
	if !validDomain(d) {
		return ""
	}
	return d
}

// splitMainHost 拆出"裸域"和"带 www 的那个"，并记住用户填的是哪一个。
// 用户填 www.example.com，就说明他希望 www 是主地址，反过来也一样。
func splitMainHost(d string) (apex, wwwHost string, mainIsWWW bool) {
	hasWWW := strings.HasPrefix(d, "www.") && len(d) > 4
	if hasWWW {
		return strings.TrimPrefix(d, "www."), d, true
	}
	return d, "www." + d, false
}

// cnOr 把 xn-- 形式翻回中文，用于页面显示；翻不出来就原样给回去，绝不给空串。
func cnOr(host, fallback string) string {
	if s := domainDisplay(host); s != "" {
		return s
	}
	return fallback
}

func onboardCheckHost(key, host string) onboardHostCheck {
	it := onboardHostCheck{Key: key, Host: host, HostCN: cnOr(host, host), State: "none"}
	ips, err := resolveOnce(host, 5*time.Second)
	points := domainPointsToMe(ips, cachedPublicIP())
	it.IPs = ips
	it.State = dnsState(ips, err, points)
	switch it.State {
	case "point":
		it.Line = "已经指到这台机器，没问题"
	case "none":
		it.Line = "还查不到解析记录，这条还没加"
	case "error":
		it.Line = "查不动（DNS 没响应或超时），过一会儿再查一次"
	default:
		it.Line = "指到了 " + strings.Join(ips, "、") + "，不是这台机器"
	}
	return it
}

// port80Listening 只问"本机上 80 有没有人在听"。外面能否连进来，
// 取决于云厂商安全组、备案、CDN，面板从里面测不出来，也不该乱猜。
func port80Listening() bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:80", 800*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func siteNameExists(name string) bool {
	for _, s := range db.Sites {
		if strings.EqualFold(s.Name, name) {
			return true
		}
	}
	return false
}

// suggestSiteName 从域名推一个站名：example.com → example-com。
// 用户不用再想"站名叫啥"，想改也能改。
func suggestSiteName(apex string) string {
	// 中文域名在这里是一串 xn--，截断会截出半截乱码，不如直接给个干净短名
	if strings.Contains(strings.ToLower(apex), "xn--") {
		for i := 101; i < 999; i++ {
			cand := "web" + itoa(i)
			if !siteNameExists(cand) {
				return cand
			}
		}
		return "web"
	}
	n := strings.ToLower(strings.TrimSpace(apex))
	var b strings.Builder
	for _, c := range n {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	n = b.String()
	for strings.Contains(n, "..") {
		n = strings.ReplaceAll(n, "..", ".")
	}
	n = strings.Trim(n, ".-_")
	if len(n) > 32 {
		n = n[:32]
	}
	n = strings.Trim(n, ".-_")
	allDigit := true
	for _, c := range n {
		if c < '0' || c > '9' {
			allDigit = false
			break
		}
	}
	if n == "" {
		n = "site"
	} else if allDigit {
		n = "web" + n
	}
	if !siteNameExists(n) {
		return n
	}
	for i := 2; i < 200; i++ {
		cand := n + "-" + itoa(i)
		if len(cand) > 32 {
			cand = n[:32-len(itoa(i))-1] + "-" + itoa(i)
		}
		if !siteNameExists(cand) {
			return cand
		}
	}
	return n
}

// apiOnboardCheck 向导第一步：查两条解析、看域名有没有被占、本机 80 通不通。
func apiOnboardCheck(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("domain"))
	if raw == "" {
		errJSON(w, http.StatusBadRequest, codeBizGeneral, "先填一下域名")
		return
	}
	d := cleanDomainInput(raw)
	if d == "" {
		errJSON(w, http.StatusBadRequest, codeBizGeneral, "域名看着不对："+raw+"。只填域名本身，比如 example.com，别带 http:// 和斜杠")
		return
	}
	okJSON(w, buildOnboardCheck(d, raw), "")
}

// buildOnboardCheck 是向导第一步的判断本体，抽出来是为了能单独测：
// 两条记录分开查、分开说明，域名被占 / 已经属于某个站要分得清。
func buildOnboardCheck(d, raw string) onboardCheck {
	out := onboardCheck{Input: raw, Domain: d, DomainCN: domainDisplay(d)}
	apex, wwwHost, mainIsWWW := splitMainHost(d)
	out.MainHost, out.OtherHost, out.MainIsWWW = d, "www."+apex, mainIsWWW
	if mainIsWWW {
		out.OtherHost = apex
	}

	out.Apex = onboardCheckHost("apex", apex)
	out.WWW = onboardCheckHost("www", wwwHost)
	out.ApexOK = out.Apex.State == "point"
	out.WWWOK = out.WWW.State == "point"
	out.BothOK = out.ApexOK && out.WWWOK

	// 这两个名字有没有已经被别的站占着
	for i := range db.Sites {
		s := &db.Sites[i]
		sd := strings.ToLower(strings.TrimSpace(s.Domain))
		if sd == "" {
			continue
		}
		if strings.EqualFold(sd, d) {
			out.OwnSite, out.OwnSiteID = s.Name, s.ID
			continue
		}
		if strings.EqualFold(sd, apex) || strings.EqualFold(sd, wwwHost) {
			if s.ID != out.OwnSiteID && out.TakenSite == "" {
				out.TakenSite, out.TakenSiteID = s.Name, s.ID
			}
		}
	}

	out.Port80 = port80Listening()
	if out.Port80 {
		out.Port80Line = "本机 80 端口有服务在听（一般是 nginx），这边没问题"
	} else {
		out.Port80Line = "本机 80 端口没人听，签证书和网站访问都会打不开。先确认 nginx 起来了"
	}
	out.SiteName = suggestSiteName(apex)

	// 页面上给中文域名的人看中文，别甩一串 xn--
	apexShow, wwwShow := domainDisplay(apex), domainDisplay(wwwHost)
	if apexShow == "" {
		apexShow = apex
	}
	if wwwShow == "" {
		wwwShow = wwwHost
	}
	switch {
	case out.TakenSite != "":
		out.Advice = "这个域名已经绑在「" + out.TakenSite + "」上了。同一个域名不能给两个站用，先去那边处理，或者换个域名"
	case out.OwnSite != "":
		out.Advice = "这个域名已经属于「" + out.OwnSite + "」了，不用再建一次。直接给它补证书和地址归一就行"
	case out.BothOK:
		out.Advice = "两个名字都指过来了，可以往下走：建站、签一张管两个名字的证书、再把 www 和裸域统一成一个"
		out.CanGo = true
	case out.ApexOK || out.WWWOK:
		missing := apexShow
		if out.ApexOK {
			missing = wwwShow
		}
		out.Advice = "只指过来一个。" + missing + " 还没加解析，等会儿这条打不开、也跳不过去。可以先去加上，也可以这次先不做归一"
		out.CanGo = true
	default:
		out.Advice = "两个名字都还没指到这台机器。先去买域名的地方加两条 A 记录：" +
			apexShow + " 和 " + wwwShow + "，都填这台机器的公网 IP，等几分钟生效再来"
	}
	return out
}
