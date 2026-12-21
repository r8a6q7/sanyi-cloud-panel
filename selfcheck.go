// 状态灯 + 三项自检：面板、网站、证书，给结论不给术语。
package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	return []checkItem{checkPanelAlive(), checkWebService(), checkCertStatus()}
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
	bad := []string{}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, s := range db.Sites {
		host := s.Domain
		if host == "" {
			host = "127.0.0.1"
		}
		req, _ := http.NewRequest("GET", "http://127.0.0.1/", nil)
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			bad = append(bad, s.Name+"（连不上）")
			continue
		}
		code := resp.StatusCode
		resp.Body.Close()
		if code >= 500 {
			bad = append(bad, fmt.Sprintf("%s（报错 %d）", s.Name, code))
		}
	}
	if len(bad) > 0 {
		return checkItem{"web", "网站", stError,
			"这些网站打不开：" + joinNames(bad),
			"先停用再启用；还不行就生成诊断包。"}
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
		fmt.Sprintf("%d 张证书都在有效期内。", len(db.Certs)), ""}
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
