package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type alertRecord struct {
	Level        string `json:"level"`
	Title        string `json:"title"`
	Page         string `json:"page"`
	FirstSeen    int64  `json:"first_seen"`
	LastNotified int64  `json:"last_notified"`
}

type alertState struct {
	Records map[string]*alertRecord `json:"records"`
}

func loadAlertState() *alertState {
	st := &alertState{Records: map[string]*alertRecord{}}
	b, err := os.ReadFile(filepath.Join(DataDir, alertStateFile)) // #nosec G304 -- 路径由程序内置的数据目录拼出
	if err != nil {
		return st
	}
	if err := json.Unmarshal(b, st); err != nil || st.Records == nil {
		// 文件坏了就当没有：宁可多发一次，也不能因为一个坏文件从此不再提醒
		return &alertState{Records: map[string]*alertRecord{}}
	}
	return st
}

func saveAlertState(st *alertState) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(DataDir, alertStateFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(DataDir, alertStateFile))
}

// 事件种类：new 新出现 / worse 变严重 / better 变轻 / repeat 冷却后再提醒 / recover 好了
type alertEvent struct {
	Kind  string
	Alert Alert
}

// reconcile 是这套东西的心脏：对比"这次扫到的"和"上次记着的"，决定发什么。
// 单独拿出来是为了能直接单测，不用真去扫磁盘。
func reconcile(st *alertState, cur []Alert, now time.Time, cooldown time.Duration) []alertEvent {
	seen := map[string]bool{}
	events := []alertEvent{}
	for _, a := range cur {
		seen[a.Key] = true
		rec, ok := st.Records[a.Key]
		if !ok {
			st.Records[a.Key] = &alertRecord{
				Level: a.Level, Title: a.Title, Page: a.Page,
				FirstSeen: now.Unix(), LastNotified: now.Unix(),
			}
			a.Since = formatUnix(now.Unix())
			events = append(events, alertEvent{"new", a})
			continue
		}
		a.Since = formatUnix(rec.FirstSeen)
		if levelRank(a.Level) > levelRank(rec.Level) {
			rec.Level, rec.Title, rec.Page = a.Level, a.Title, a.Page
			rec.LastNotified = now.Unix()
			events = append(events, alertEvent{"worse", a})
			continue
		}
		if levelRank(a.Level) < levelRank(rec.Level) {
			// 变轻了：不能一声不吭把红条撤掉，得说一句，免得人以为一直很严重
			rec.Level, rec.Title, rec.Page = a.Level, a.Title, a.Page
			rec.LastNotified = now.Unix()
			events = append(events, alertEvent{"better", a})
			continue
		}
		if now.Sub(time.Unix(rec.LastNotified, 0)) >= cooldown {
			rec.LastNotified = now.Unix()
			events = append(events, alertEvent{"repeat", a})
		}
	}
	for k, rec := range st.Records {
		if seen[k] {
			continue
		}
		delete(st.Records, k)
		events = append(events, alertEvent{"recover", Alert{
			Key: k, Level: rec.Level, Title: rec.Title, Page: rec.Page,
			Since: formatUnix(rec.FirstSeen),
		}})
	}
	// 恢复的排后面说，先讲坏消息
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Kind != "recover" && events[j].Kind == "recover"
	})
	return events
}

func formatUnix(u int64) string {
	return time.Unix(u, 0).Format("2006-01-02 15:04:05")
}

// alertMessage 把一轮里的事件拼成一条消息。合并发，不一条一个。
func alertMessage(events []alertEvent) (subject, body string) {
	bad := 0
	for _, e := range events {
		if e.Kind != "recover" {
			bad++
		}
	}
	switch {
	case bad == 0:
		subject = brandName() + "：都恢复正常了"
	case bad == 1 && len(events) == 1:
		subject = brandName() + "：" + events[0].Alert.Title
	default:
		subject = fmt.Sprintf("%s：%d 件事需要你看一眼", brandName(), bad)
	}
	head := map[string]string{
		"new": "刚发现问题", "worse": "问题变严重了",
		"better": "没那么严重了", "repeat": "还是没解决", "recover": "已恢复正常",
	}[events[0].Kind]

	var b strings.Builder
	b.WriteString(head)
	b.WriteString("\n\n")
	for _, e := range events {
		b.WriteString("【")
		b.WriteString(map[string]string{
			"new": "新问题", "worse": "变严重", "better": "变轻了",
			"repeat": "仍未解决", "recover": "已恢复",
		}[e.Kind])
		b.WriteString("】")
		if e.Kind == "recover" {
			b.WriteString(e.Alert.Title)
			b.WriteString(" （之前从 ")
			b.WriteString(e.Alert.Since)
			b.WriteString(" 开始不对劲，现在已经好了）\n\n")
			continue
		}
		b.WriteString(e.Alert.Title)
		b.WriteString("\n")
		if e.Alert.Detail != "" {
			b.WriteString("　")
			b.WriteString(e.Alert.Detail)
			b.WriteString("\n")
		}
		if e.Alert.Action != "" {
			b.WriteString("　怎么办：")
			b.WriteString(e.Alert.Action)
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("（来自" + brandName() + "面板，这台机器上还能看到完整情况）")
	return subject, b.String()
}

func runAlertRound(now time.Time) int {
	return runAlertRoundForce(now, false)
}

// runAlertRoundForce force=true 是"人在面板上亲手点的现在查一遍"：
// 免打扰只管自动那一轮，人自己点的不挡——半夜点测试还要等早上才发，那才叫坑。
func runAlertRoundForce(now time.Time, force bool) int {
	alertRoundMu.Lock()
	defer alertRoundMu.Unlock()

	cur := collectAlerts()
	setAlertCache(cur, now)

	_, _, _, _, _, conf := alertSnapshot()
	if !conf.Enabled {
		return 0
	}
	if !force && conf.inQuiet(now) {
		// 免打扰时段：页面上的红黄条照常更新（打开面板就看得见），只是不往外发。
		// 关键是不动 alertState——一旦把"已通知"记下去，这段攒着的问题就再也不会发出去了。
		// 等过了这个时段，下一轮扫到同样的东西，还是第一次，照样一条消息出去。
		return 0
	}
	st := loadAlertState()
	events := reconcile(st, cur, now, alertCooldown)
	saveAlertState(st)
	if len(events) == 0 {
		return 0
	}
	subject, body := alertMessage(events)
	deliverAlert(conf, subject, body)
	return len(events)
}

// deliverAlert 把消息往每个开了的渠道各发一份。一个渠道挂了不影响别的。
func deliverAlert(conf alertConf, subject, body string) {
	if hook := conf.Webhook; hook != "" {
		if err := postWebhook(hook, subject+"\n\n"+body); err != nil {
			log.Printf("[alert] 推送到 webhook 失败: %v", err)
		}
	}
	if c := conf.Mail; c.ready() {
		if err := sendMailConf(c, subject, body); err != nil {
			log.Printf("[alert] 邮件发送失败: %v", err)
		}
	}
}

// startAlertLoop 后台常驻。启动后先等一分钟，让服务和数据都稳定下来。
func startAlertLoop() {
	safeGo("告警常驻循环", func() {
		timer := time.NewTimer(alertBootDelay)
		defer timer.Stop()
		for {
			<-timer.C
			// 单轮检查出意外只跳过这一轮，不能让整个告警循环停摆
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("本轮告警检查 panic，已跳过等下一轮：%v", r)
					}
				}()
				n := runAlertRound(time.Now())
				if n > 0 {
					log.Printf("[alert] 本轮发出 %d 条通知", n)
				}
			}()
			timer.Reset(alertTick)
		}
	})
}

func webhookBody(url, text string) ([]byte, string) {
	switch {
	case strings.Contains(url, "open.feishu.cn"), strings.Contains(url, "open.larksuite.com"):
		return mustJSON(map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": text},
		}), "application/json"
	case strings.Contains(url, "oapi.dingtalk.com"):
		return mustJSON(map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": text},
		}), "application/json"
	case strings.Contains(url, "qyapi.weixin.qq.com"):
		return mustJSON(map[string]any{
			"msgtype": "text",
			"text":    map[string]any{"content": text},
		}), "application/json"
	}
	return mustJSON(map[string]any{"text": text, "subject": brandName() + "告警"}), "application/json"
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func postWebhook(hook, text string) error {
	if !strings.HasPrefix(hook, "https://") && !strings.HasPrefix(hook, "http://") {
		return fmt.Errorf("地址必须以 http:// 或 https:// 开头")
	}
	body, ct := webhookBody(hook, text)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(hook, ct, bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 只读前 4KB 回话：机器人一般会回 {"code":0}，出问题时这段就是原因
	back, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("对方返回 %d：%s", resp.StatusCode, clipText(string(back), 200))
	}
	// 飞书/钉钉/企微的坑：HTTP 200 但 body 里 code 不是 0，其实是失败
	var r struct {
		Code    *int   `json:"code"`
		ErrCode *int   `json:"errcode"`
		Msg     string `json:"msg"`
		ErrMsg  string `json:"errmsg"`
	}
	if json.Unmarshal(back, &r) == nil {
		if r.Code != nil && *r.Code != 0 {
			return fmt.Errorf("对方拒收（code=%d）：%s", *r.Code, clipText(firstNonEmpty(r.Msg, string(back)), 200))
		}
		if r.ErrCode != nil && *r.ErrCode != 0 {
			return fmt.Errorf("对方拒收（errcode=%d）：%s", *r.ErrCode, clipText(firstNonEmpty(r.ErrMsg, string(back)), 200))
		}
	}
	return nil
}
