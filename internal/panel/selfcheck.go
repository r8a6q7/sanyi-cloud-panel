// 状态灯 + 七项自检：面板、网站、证书、数据库、磁盘、备份、托管应用，给结论不给术语。
package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	stOK         = "ok"
	stWarn       = "warn"
	stError      = "error"
	certWarnDays = 30
)

type checkItem struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Msg    string `json:"msg"`
	Action string `json:"action"`
}

// healthz 无登录健康检查：面板活着就回 200，供自己回连和外部探测
//
// 回 `ok 版本号`：升级脚本要靠这串版本号判断「新程序是不是真起来了」。
// 只往后加了版本，前缀仍是 ok，任何只判状态码或判前缀的调用方都不受影响。
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok " + PanelVersion))
}

func apiSelfCheck(w http.ResponseWriter, r *http.Request) {
	items := runSelfCheck()
	overall := stOK
	for _, it := range items {
		if it.Status == stError {
			overall = stError
			break
		}
		if it.Status == stWarn {
			overall = stWarn
		}
	}
	okJSON(w, map[string]any{"items": items, "overall": overall,
		"checked_at": time.Now().Format("2006-01-02 15:04:05")}, "")
}

func runSelfCheck() []checkItem {
	// 七项：面板自己、网站、证书、数据库、磁盘、备份、应用。
	// 以前只有前三项，用户问"我的面板现在到底好不好"，答案里没有数据库、没有磁盘、
	// 没有备份——偏偏这三样坏了最疼（网站存不了东西、盘满了全停、出事没得恢复）。
	// 每一项都是读面板已经算好的东西或探一次本机，不新增后台任务、不扫盘。
	return []checkItem{
		checkPanelAlive(), checkWebService(), checkCertStatus(),
		checkDatabase(), checkDiskSpace(), checkBackupFresh(), checkApps(),
	}
}

// ---------- 自检 1：面板自己 ----------
func checkPanelAlive() checkItem {
	probe := filepath.Join(DataDir, ".write-probe")
	if err := os.WriteFile(probe, []byte("1"), 0o600); err != nil {
		return checkItem{"panel", "面板", stError,
			"面板数据写不进去，改动存不住。",
			"看磁盘是不是满了，或数据目录权限被改了。"}
	}
	_ = os.Remove(probe)
	return checkItem{"panel", "面板", stOK, "面板运行正常，改动能存住。", ""}
}

// ---------- 自检 2：网站服务 ----------
func checkWebService() checkItem {
	if len(db.Sites) == 0 {
		return checkItem{"web", "网站", stOK, "还没建网站，这项先不用管。", ""}
	}
	if !portListening(80) {
		return checkItem{"web", "网站", stError,
			"80 端口没在监听，外面打不开网站。",
			"到「我的网站」点停用再启用；还不行就用诊断包。"}
	}
	// 同样并发、8 秒封顶：站多的时候一个个探，一个慢站就是 5 秒，
	// 二十个站能把自检拖到一分多钟，页面转圈到用户以为崩了。
	sites := append([]Site(nil), db.Sites...)
	type res struct {
		s    Site
		code int
		err  error
	}
	ch := make(chan res, len(sites))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 5 * time.Second}
	for _, s := range sites {
		wg.Add(1)
		safeGo("自检探站点", func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			host := s.Domain
			if host == "" {
				host = "127.0.0.1"
			}
			req, _ := http.NewRequest("GET", "http://127.0.0.1/", nil)
			req.Host = host
			resp, err := client.Do(req)
			if err != nil {
				ch <- res{s, 0, err}
				return
			}
			code := resp.StatusCode
			resp.Body.Close()
			ch <- res{s, code, nil}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
	}
	close(ch)

	bad := []string{}
	got := 0
	for r := range ch {
		got++
		if r.err != nil {
			bad = append(bad, r.s.Name+"（连不上）")
			continue
		}
		if r.code >= 500 {
			bad = append(bad, fmt.Sprintf("%s（报错 %d）", r.s.Name, r.code))
		}
	}
	if len(bad) > 0 {
		return checkItem{"web", "网站", stError,
			"这些网站打不开：" + joinNames(bad),
			"先停用再启用；还不行就生成诊断包。"}
	}
	if got < len(sites) {
		return checkItem{"web", "网站", stWarn,
			fmt.Sprintf("还有 %d 个网站这次没探完（回得太慢），结果不算准，过一会儿再点一次自检。", len(sites)-got),
			"到「我的网站」逐个打开看看；慢的那个多半是后端程序卡住了。"}
	}
	return checkItem{"web", "网站", stOK,
		fmt.Sprintf("%d 个网站都能在服务器上正常应答。", len(db.Sites)), ""}
}

// ---------- 自检 3：证书 ----------
func checkCertStatus() checkItem {
	if len(db.Certs) == 0 {
		return checkItem{"cert", "SSL 证书", stOK, "还没装证书，先用 IP 访问没问题。", ""}
	}
	expired, soon, unparsed := []string{}, []string{}, []string{}
	for _, c := range db.Certs {
		t := parseCertDate(c.ValidTo)
		if t.IsZero() {
			unparsed = append(unparsed, c.Domain)
			continue
		}
		days := int(time.Until(t).Hours() / 24)
		switch {
		case days < 0:
			expired = append(expired, c.Domain)
		case days <= certWarnDays:
			soon = append(soon, fmt.Sprintf("%s（还剩 %d 天）", c.Domain, days))
		}
	}
	if len(expired) > 0 {
		return checkItem{"cert", "证书", stError,
			"这些证书已经过期，浏览器会拦：" + joinNames(expired),
			"到「网站加密锁」重新申请。"}
	}
	if len(soon) > 0 {
		return checkItem{"cert", "证书", stWarn,
			"这些证书快到期：" + joinNames(soon),
			"面板会自动续期，没续上就手动申请一次。"}
	}
	if len(unparsed) > 0 {
		return checkItem{"cert", "证书", stWarn,
			"这些证书到期时间读不出来：" + joinNames(unparsed),
			"重新登记或申请一次证书。"}
	}
	return checkItem{"cert", "证书", stOK,
		countMsg(len(db.Certs), "证书在有效期内。", "%d 张证书都在有效期内。"), ""}
}

// ---------- 自检 4：数据库 ----------
// 判据跟告警那边一模一样（socket 在、或者 3306 在听），同一个毛病不许有两套答案。
func checkDatabase() checkItem {
	if db == nil || len(db.Dbs) == 0 {
		return checkItem{"db", "数据库", stOK, "还没建数据库，这项先不用管。", ""}
	}
	if dbFindSocket() != "" || portListening(3306) {
		return checkItem{"db", "数据库", stOK,
			countMsg(len(db.Dbs), "数据库登记着，服务能连上。", "%d 个数据库都登记着，服务能连上。"), ""}
	}
	return checkItem{"db", "数据库", stError,
		"数据库服务没起来，用着数据库的网站会报错，内容也存不住。",
		"到「数据库」点「检查连接」看具体原因；修不好就生成诊断包。"}
}

// ---------- 自检 5：磁盘 ----------
// 85% 提醒、95% 算坏：再往上数据库会自己停、备份会失败，那时候已经来不及收拾。
func checkDiskSpace() checkItem {
	total, used, _ := diskUsageOf(DataDir)
	if total <= 0 {
		return checkItem{"disk", "磁盘", stWarn,
			"磁盘容量读不出来，这项没测到。",
			"到「系统」页看一眼磁盘占用；一直读不出来就生成诊断包。"}
	}
	pct := float64(used) / float64(total) * 100
	freeGB := float64(total-used) / (1 << 30)
	switch {
	case pct >= 95:
		return checkItem{"disk", "磁盘", stError,
			fmt.Sprintf("磁盘用了 %.0f%%，只剩 %.1f GB，快满了。满了以后网站写不进日志、数据库会停、备份会失败。", pct, freeGB),
			"到「文件」里清掉不要的备份包和回收站；实在不够就扩盘。"}
	case pct >= 85:
		return checkItem{"disk", "磁盘", stWarn,
			fmt.Sprintf("磁盘用了 %.0f%%，只剩 %.1f GB。", pct, freeGB),
			"到「文件」里清掉不要的备份包和回收站，别等满了才动。"}
	}
	return checkItem{"disk", "磁盘", stOK,
		fmt.Sprintf("磁盘用了 %.0f%%，还剩 %.1f GB。", pct, freeGB), ""}
}

// ---------- 自检 6：备份 ----------
// 只有整站包才算数（跟首页那张待办一个口径）：自选包、单文件包救不了整机。
func checkBackupFresh() checkItem {
	if db == nil || len(db.Sites) == 0 {
		return checkItem{"backup", "备份", stOK, "还没建网站，备份这项先不用管。", ""}
	}
	days, ok := daysSinceFullBackup()
	if !ok {
		return checkItem{"backup", "备份", stWarn,
			"一次整站备份都还没做过。",
			"到「备份」点一下，不用停站，跑的时候面板照常用。"}
	}
	if days >= 7 {
		return checkItem{"backup", "备份", stWarn,
			fmt.Sprintf("上次整站备份是 %d 天前。", days),
			"到「备份」再留一份；隔一周一份比较稳。"}
	}
	return checkItem{"backup", "备份", stOK,
		fmt.Sprintf("最近一次整站备份是 %d 天前。", days), ""}
}

// ---------- 自检 7：托管的应用程序 ----------
// 只探"程序回不回话"，不查库（库那条由每一份应用体检去查，这里不为它拖慢整页自检）。
// 应用数很少，逐个探够用；5xx 才算坏，4xx 是正常的（文件不存在、要登录都是 4xx）。
func checkApps() checkItem {
	if db == nil || len(db.Apps) == 0 {
		return checkItem{"app", "托管应用", stOK, "还没托管应用，这项先不用管。", ""}
	}
	// 并发探、总共最多等 8 秒：应用多的时候一个个排队，一个挂住就是 5 秒，
	// 十个应用能把自检页拖成几十秒——用户会以为面板卡死了。
	// 口径跟告警页的 alertApps 一致（6 个并发、8 秒封顶）。
	apps := append([]App(nil), db.Apps...)
	type res struct {
		a    App
		code int
		err  error
	}
	ch := make(chan res, len(apps))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for _, a := range apps {
		wg.Add(1)
		safeGo("自检探应用", func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			code, err := appHealthAnswer(a)
			ch <- res{a, code, err}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
	}
	close(ch) // 超时也关：已经探完的照样算，没探完的下一次再说

	bad := []string{}
	got := 0
	for r := range ch {
		got++
		switch {
		case r.err != nil:
			bad = append(bad, r.a.Name+"（连不上）")
		case r.code >= 500:
			bad = append(bad, fmt.Sprintf("%s（报错 %d）", r.a.Name, r.code))
		}
	}
	if got < len(apps) {
		// 没探完的不能算成"坏"：那只是这次没等到回话，冤枉一个正常应用比漏报更糟
		return checkItem{"app", "托管应用", stWarn,
			fmt.Sprintf("还有 %d 个应用这次没探完（回得太慢），过一会儿再点一次自检。", len(apps)-got),
			"到「应用托管」逐个点「体检」，能看到具体是哪个。"}
	}
	if len(bad) > 0 {
		return checkItem{"app", "托管应用", stError,
			"这些应用现在回不了话：" + joinNames(bad),
			"到「应用托管」点这个应用的「体检」和「看日志」；程序没启动、崩了、端口被占都会这样。"}
	}
	return checkItem{"app", "托管应用", stOK,
		countMsg(len(db.Apps), "应用在正常回话。", "%d 个应用都在正常回话。"), ""}
}

// countMsg 数量只有 1 时说人话（"证书在有效期内"），多了才报数字。
// 原来固定写"N 张证书都在……"，只有一张时读成"1 张证书都在"，别扭。
func countMsg(n int, one, manyFmt string) string {
	if n <= 1 {
		return one
	}
	return fmt.Sprintf(manyFmt, n)
}

// 兼容常见日期写法；解析不了返回零值
func parseCertDate(s string) time.Time {
	s = trimSpace(s)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		"2006-01-02 15:04:05", "2006-01-02", time.RFC3339,
		"Jan 2 15:04:05 2006 MST", "2006/01/02",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func joinNames(items []string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += "、"
		}
		out += s
	}
	return out
}

func trimSpace(s string) string {
	b := []byte(s)
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\n') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t' || b[len(b)-1] == '\n') {
		b = b[:len(b)-1]
	}
	return string(b)
}
