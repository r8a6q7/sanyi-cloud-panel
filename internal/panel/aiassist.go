// AI 接入口：一套设置（地址 + 钥匙 + 模型名），三种用法。
//
// 为什么不内置模型：这台机器内存 2G，1.5B 的量化模型就要 1.1G，跑起来面板自己就
// 被挤死了。所以面板只当"打电话的人"，脑子放在别处，三种用法填的是同三个格子：
//   - 云接口：https://api.deepseek.com + 一把 Key + 模型名（按量花小钱）
//   - 本机 Ollama：http://127.0.0.1:11434 + Key 空着 + 模型名（不花钱，但要你有内存）
//   - 任何 OpenAI 兼容的服务：填它的地址、Key、模型名
//
// 不填也照样用——面板的核心功能一个都不依赖 AI。
package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	aiBaseKey  = "ai_base_url"
	aiKeyKey   = "ai_api_key"
	aiModelKey = "ai_model"
)

// aiConf 三个格子的内容。Key 只在服务端用，不回传给页面。
type aiConf struct {
	Base  string
	Key   string
	Model string
}

func aiConfNow() aiConf {
	return aiConf{
		Base:  strings.TrimSpace(db.getSetting(aiBaseKey)),
		Key:   strings.TrimSpace(db.getSetting(aiKeyKey)),
		Model: strings.TrimSpace(db.getSetting(aiModelKey)),
	}
}

func (c aiConf) ready() bool { return c.Base != "" && c.Model != "" }

// chatURL 把用户填的地址补成真正的接口地址。
// 三种服务的地址写法都不一样，让人自己去拼 /v1/chat/completions 是故意为难人：
//
//	https://api.deepseek.com          → …/v1/chat/completions
//	https://api.deepseek.com/v1       → …/v1/chat/completions
//	http://127.0.0.1:11434/v1         → …/v1/chat/completions
//	https://x/v1/chat/completions     → 原样
func chatURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	switch {
	case b == "":
		return ""
	case strings.HasSuffix(b, "/chat/completions"):
		return b
	case strings.HasSuffix(b, "/v1"):
		return b + "/chat/completions"
	default:
		return b + "/v1/chat/completions"
	}
}

// keyMask 只露最后四位：主人一眼认出是哪把钥匙，别人抄不走。
func keyMask(k string) string {
	if k == "" {
		return ""
	}
	if len(k) <= 4 {
		return "****"
	}
	return "****" + k[len(k)-4:]
}

// aiReply 一次对话的结果
type aiReply struct {
	Text string
	Ms   int
}

// aiHTTPDo 把一段已经拼好的 JSON 发过去，把回包原样交回来。
//
// 网络错误、非 2xx 这两类一律在这里翻成人话（aiErrHuman），调用方只管解析。
// 抽出来是因为"自由对话"那边也要发请求，两边各写一份网络处理迟早会走样。
func aiHTTPDo(c aiConf, url string, body []byte, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("地址填得不对：%s", err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New(aiErrHuman(err, 0, ""))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New(aiErrHuman(nil, resp.StatusCode, string(raw)))
	}
	return raw, nil
}

// aiChat 发一句话过去，等它回一句。非流式：面板现在要的是"够不够用"，不是打字机效果。
func aiChat(c aiConf, sys, user string, timeout time.Duration) (aiReply, error) {
	start := time.Now()
	url := chatURL(c.Base)
	if url == "" || c.Model == "" {
		return aiReply{}, errors.New("还没填地址或模型名")
	}

	msgs := []map[string]string{}
	if strings.TrimSpace(sys) != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": sys})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": user})
	body, _ := json.Marshal(map[string]any{
		"model":       c.Model,
		"messages":    msgs,
		"max_tokens":  512,
		"temperature": 0.3,
		"stream":      false,
	})

	raw, err := aiHTTPDo(c, url, body, timeout)
	if err != nil {
		return aiReply{}, err
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return aiReply{}, errors.New("它回了话，但不是这个格式——这个地址多半不是 OpenAI 兼容的接口")
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return aiReply{}, errors.New("连上了，但它一个字没回。换个模型名试试")
	}
	return aiReply{Text: strings.TrimSpace(out.Choices[0].Message.Content), Ms: int(time.Since(start).Milliseconds())}, nil
}

// aiErrHuman 把技术报错翻成"下一步该干什么"。
// 这里最忌讳把 Go 的英文错误原样甩给用户：他看不懂，也不知道要改哪儿。
func aiErrHuman(err error, code int, body string) string {
	if err != nil {
		s := err.Error()
		switch {
		case strings.Contains(s, "context deadline exceeded") || strings.Contains(s, "Client.Timeout"):
			return "等了半天没回话。地址对吗？本机跑 Ollama 的话，它起来了吗？"
		case strings.Contains(s, "connection refused"):
			return "这个地址没人应答。端口对吗？本机的 Ollama 是不是没启动？"
		case strings.Contains(s, "no such host"):
			return "这个域名解析不出来，地址里是不是打错字了？"
		case strings.Contains(s, "certificate"):
			return "对方的证书有问题（自签证书常见）。换 https 的正规地址，或者用 http。"
		case strings.Contains(s, "http: server gave HTTP response to HTTPS client"):
			return "地址填了 https，但对方只讲 http。把开头改成 http:// 再试。"
		}
		return "连不上：" + s
	}

	// 有状态码：按码说人话，正文里的 model 字样一并利用上
	b := strings.ToLower(body)
	switch {
	case code == 401 || code == 403:
		return "钥匙不对，或者这把钥匙没开这个权限（401/403）。到发钥匙的那个网站重新复制一次。"
	case code == 404:
		return "这个地址上没找到接口（404）。地址尾巴只填到 /v1 就行，后面的不用自己加。"
	case code == 429:
		return "被限流了，或者免费额度用完了（429）。过一会儿再试，或者换一家。"
	case code == 400 && strings.Contains(b, "model"):
		return "模型名它不认识（400）。去发钥匙的那个网站看一下模型清单，照抄一个。"
	case code >= 500:
		return "对方自己出错了（" + itoa(code) + "）。不是你填错了，过一会儿再试。"
	}
	return "对方回了 " + itoa(code) + "：" + firstLine(body)
}

// ---------- 接口 ----------

// apiAssistantGet 读设置。钥匙只回掩码，明文永不回到浏览器。
func apiAssistantGet(w http.ResponseWriter, r *http.Request) {
	c := aiConfNow()
	okJSON(w, map[string]any{
		"base":     c.Base,
		"model":    c.Model,
		"has_key":  c.Key != "",
		"key_mask": keyMask(c.Key),
		"ready":    c.ready(),
		"url_hint": chatURL(c.Base),
	}, "ok")
}

// apiAssistantSave 存设置。钥匙的三种情况在下面分开写清楚，别让"留空"变成"清掉"。
func apiAssistantSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)

	base := strings.TrimSpace(strVal(m, "base"))
	if base != "" && !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		failJSON(w, "地址要以 http:// 或 https:// 开头，比如 https://api.deepseek.com", 1)
		return
	}
	model := strings.TrimSpace(strVal(m, "model"))
	db.setSetting(aiBaseKey, base)
	db.setSetting(aiModelKey, model)

	// 钥匙：勾了「清掉」就清；填了新值就换；空着又没勾，就保持原样不动。
	if b, ok := m["clear_key"].(bool); ok && b {
		db.setSetting(aiKeyKey, "")
	} else if k := strings.TrimSpace(strVal(m, "key")); k != "" {
		db.setSetting(aiKeyKey, k)
	}

	c := aiConfNow()
	db.logOp(sessionOf(r).Username, "改 AI 设置", c.Base)
	okJSON(w, map[string]any{
		"has_key":  c.Key != "",
		"key_mask": keyMask(c.Key),
		"ready":    c.ready(),
		"url_hint": chatURL(c.Base),
	}, "存好了")
}

// apiAssistantTest 试一下：发一句最短的话，看它能不能回。
// 这是全套设置里唯一能证明"真的通"的动作，所以错误提示必须指到能改的地方。
func apiAssistantTest(w http.ResponseWriter, r *http.Request) {
	c := aiConfNow()
	if !c.ready() {
		failJSON(w, "还没填地址或模型名，先在旁边填上再试", 1)
		return
	}
	rep, err := aiChat(c,
		"你是一个服务器管理面板的助手。回答只用一句中文，别超过二十个字。",
		"回一句「通了」，再说你现在是什么模型。", 30*time.Second)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	okJSON(w, map[string]any{"reply": rep.Text, "ms": rep.Ms}, "通了")
}

// apiDiagnoseExplain 把排障已经查出来的结果交给 AI，让它用更白的话讲一遍。
//
// 这里最怕的是 AI 自由发挥：材料里明明只写了"没首页文件"，它可能给你编一套
// "数据库连不上"。所以提示词把范围锁死——只解释给的材料，看不出来就说看不出来。
func apiDiagnoseExplain(w http.ResponseWriter, r *http.Request) {
	c := aiConfNow()
	if !c.ready() {
		failJSON(w, "还没配 AI 助手。到「设置」里填地址和模型名（不填也能用，下面那些明细就是结论）", 1)
		return
	}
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
		failJSON(w, "站点不存在，刷新页面看看", 1)
		return
	}

	res := diagnoseSite(*site)
	var b strings.Builder
	b.WriteString("网站名字：" + site.Name + "\n")
	if d := domainDisplay(site.Domain); d != "" {
		b.WriteString("域名：" + d + "\n")
	} else if site.Domain != "" {
		b.WriteString("域名：" + site.Domain + "\n")
	} else {
		b.WriteString("域名：没绑，靠 IP 加端口打开\n")
	}
	b.WriteString("面板自动检查的结论：" + res.Verdict + "\n")
	b.WriteString("面板已经给的处理步骤：\n")
	for _, st := range res.Steps {
		b.WriteString("- " + st + "\n")
	}
	b.WriteString("各项实际看到的情况：\n")
	for _, it := range res.Signals {
		mark := "正常"
		if !it.OK {
			mark = "有问题"
		}
		b.WriteString("- " + it.Label + "：" + it.Value + "（" + mark + "）\n")
	}

	sys := "你是服务器管理面板的助手。下面是一次自动检查的结果。请用大白话向完全不懂电脑的人解释：" +
		"现在是什么情况、最可能是哪儿不对、他该点哪儿。只根据给的材料说，" +
		"材料里没提到的问题一个字都不要编；实在判断不出来，就直接说看不出来、要去看日志。" +
		"不超过三句话，不要罗列命令，不要用 nginx、502 这类词替代具体意思。"

	rep, err := aiChat(c, sys, b.String(), 30*time.Second)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	okJSON(w, map[string]any{"text": rep.Text, "ms": rep.Ms}, "ok")
}
