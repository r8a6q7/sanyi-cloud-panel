// 面板内 AI 对话（待办第 3b 项）：给一个能自由打字的框。
//
// 跟「让 AI 把排障结果讲一遍」不一样：那条是把材料塞进提示词让它复述；
// 这里是让模型自己动手查——它想看看磁盘还剩多少，就自己点一下工具，
// 不用用户先点五个页面再把数字抄给它。
//
// 三条硬边界，写在这里也写在代码里：
//  1. 只读。工具清单里一个写操作都没有，模型要别的名字一律当"没有这个工具"。
//  2. 不编。提示词钉死「查不到就说查不到」，工具给什么它说什么。
//  3. 不占锁。整段（可能连着两三轮、每轮十几秒）在全局锁外面跑，
//     工具自己去拿一小段读锁，抄完就放。
package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	aiChatMaxMsgs     = 12    // 一次带上来的对话条数上限（含历史）
	aiChatMaxChars    = 4000  // 单条字数上限
	aiChatMaxTotalCh  = 20000 // 一次请求的总字数上限
	aiChatMaxToolCall = 3     // 一轮最多同时点几个工具
	aiChatRounds      = 3     // 最多来回几趟（含第一次），别让它在工具里打转
	aiChatCallTime    = 20 * time.Second
)

// aiChatToolMaxByte 单个工具结果塞回给模型的字节上限。
// 是变量不是常量：截断那段只有把上限压低才测得到（见 aichat_test.go）。
var aiChatToolMaxByte = 8000

// aiChatSysPrompt 系统提示词。三件事必须说死：能查不能改、查不到就说查不到、说话像人。
const aiChatSysPrompt = "你是装在这台服务器上的管理面板里的助手。你只能「查」：用给你的工具看机器和面板现在的状态，" +
	"然后把看到的东西用大白话讲给人听。你改不了任何东西，也不许教人乱敲命令；" +
	"工具里没查到的，就直接说没查到、告诉他去面板哪一页看，绝对不要编数字、编原因。" +
	"回答要短：先一句话说结论，再说该点哪儿；对方没问的别硬凑。"

// aiChatTool 一个只读工具。参数一律不收：这些都是"看一眼现状"，不需要挑参数，
// 少一层参数解析就少一类"模型把参数写歪"的坑。
type aiChatTool struct {
	Name string
	Desc string
	Run  func(r *http.Request) (any, error)
}

var aiChatTools = []aiChatTool{
	{
		Name: "panel_overview",
		Desc: "这台机器的概况：主机名、系统、开了多久、CPU 占用和负载、内存、磁盘各分区用了多少、网卡速率。问「机器累不累」「磁盘满没满」先看这个。",
		Run: func(r *http.Request) (any, error) {
			return overview(), nil
		},
	},
	{
		Name: "list_sites",
		Desc: "这台面板管着的网站清单：名字、域名、端口、有没有启用、有没有开 PHP 和版本、有没有强制 https、有没有证书（以及证书到期日）。不含任何密码。",
		Run:  aiChatToolSites,
	},
	{
		Name: "list_certs",
		Desc: "SSL 证书清单：域名、覆盖哪些名字、签发者、到期日、状态。问「哪个站证书快过期了」看这个。",
		Run:  aiChatToolCerts,
	},
	{
		Name: "list_cron",
		Desc: "计划任务清单：名字、周期、开没开、上次跑的时间。看不到具体命令内容。",
		Run:  aiChatToolCron,
	},
	{
		Name: "storage_usage",
		Desc: "存储占用：整站备份、数据库导出、数据库备份、回收站各占多少，加上这块盘总共多大、还剩多少。",
		Run:  aiChatToolStorage,
	},
	{
		Name: "recent_ops",
		Desc: "最近 20 条操作记录：谁、什么时候、做了什么。问「最近谁动过东西」看这个。",
		Run:  aiChatToolRecentOps,
	},
}

// ---------- 工具实现 ----------
//
// 每个工具自己拿一小段读锁：这个 handler 在全局锁外面跑（见 pathSelfLocked），
// 不自己拿就跟并发写请求抢内存。抄成快照就放手，别拿着锁去算证书、算磁盘。

func aiChatToolSites(r *http.Request) (any, error) {
	type row struct {
		Name       string `json:"name"`
		Domain     string `json:"domain"`
		Port       int    `json:"port"`
		Enabled    bool   `json:"enabled"`
		PHP        bool   `json:"php"`
		PHPVer     string `json:"php_version,omitempty"`
		ForceHTTPS bool   `json:"force_https"`
		CertUntil  string `json:"cert_valid_to,omitempty"`
		CertState  string `json:"cert_state,omitempty"`
	}
	storeMu.RLock()
	sites := visibleSites(r)
	certUntil := map[string]string{}
	certState := map[string]string{}
	for _, c := range db.Certs {
		certUntil[strings.ToLower(c.Domain)] = c.ValidTo
		certState[strings.ToLower(c.Domain)] = c.Status
	}
	out := make([]row, 0, len(sites))
	for _, s := range sites {
		d := strings.ToLower(s.Domain)
		out = append(out, row{
			Name: s.Name, Domain: domainDisplay(s.Domain), Port: s.Port,
			Enabled: s.Status == 1, PHP: s.PHPEnabled == 1, PHPVer: s.PHPVersion,
			ForceHTTPS: s.ForceHTTPS == 1, CertUntil: certUntil[d], CertState: certState[d],
		})
	}
	storeMu.RUnlock()
	return out, nil
}

func aiChatToolCerts(r *http.Request) (any, error) {
	type row struct {
		Domain  string   `json:"domain"`
		Domains []string `json:"domains,omitempty"`
		Issuer  string   `json:"issuer,omitempty"`
		ValidTo string   `json:"valid_to"`
		Status  string   `json:"status"`
	}
	storeMu.RLock()
	certs := visibleCerts(r)
	out := make([]row, 0, len(certs))
	for _, c := range certs {
		out = append(out, row{
			Domain: domainDisplay(c.Domain), Domains: c.Domains,
			Issuer: c.Issuer, ValidTo: c.ValidTo, Status: c.Status,
		})
	}
	storeMu.RUnlock()
	return out, nil
}

func aiChatToolCron(r *http.Request) (any, error) {
	type row struct {
		Name    string `json:"name"`
		Timing  string `json:"timing"`
		Enabled bool   `json:"enabled"`
		LastRun string `json:"last_run,omitempty"`
	}
	storeMu.RLock()
	jobs := make([]CronJob, len(db.Crons))
	copy(jobs, db.Crons)
	storeMu.RUnlock()
	out := make([]row, 0, len(jobs))
	for _, j := range jobs {
		// 命令行不往外给：里面可能有路径、库名，模型用不上，漏出去没好处
		out = append(out, row{Name: j.Name, Timing: j.Timing, Enabled: j.Status == 1, LastRun: j.LastRun})
	}
	return out, nil
}

func aiChatToolStorage(r *http.Request) (any, error) {
	storeMu.RLock()
	snap := storageSnapshotNow()
	storeMu.RUnlock()
	total, used, free := diskUsageOf(DataDir)
	if total == 0 {
		total, used, free = diskUsageOf(NginxWebRoot)
	}
	resp := map[string]any{
		"areas":     snap.areas,
		"total":     snap.total,
		"total_str": humanSize(snap.total),
	}
	if total > 0 {
		resp["disk"] = map[string]any{
			"total_str": humanSize(total), "used_str": humanSize(used), "free_str": humanSize(free),
			"percent": round1(float64(used) / float64(total) * 100),
		}
	}
	return resp, nil
}

func aiChatToolRecentOps(r *http.Request) (any, error) {
	type row struct {
		User   string `json:"user"`
		Action string `json:"action"`
		Detail string `json:"detail,omitempty"`
		At     string `json:"at"`
	}
	storeMu.RLock()
	n := len(db.Ops)
	start := n - 20
	if start < 0 {
		start = 0
	}
	ops := make([]OperationLog, n-start)
	copy(ops, db.Ops[start:])
	storeMu.RUnlock()
	out := make([]row, 0, len(ops))
	// 最近的在前面，模型看前几条就够判断了
	for i := len(ops) - 1; i >= 0; i-- {
		out = append(out, row{User: ops[i].Username, Action: ops[i].Action, Detail: ops[i].Detail, At: ops[i].CreatedAt})
	}
	return out, nil
}

// aiChatToolNames 给报错信息用（"这里只有这几样"）。
func aiChatToolNames() string {
	names := make([]string, 0, len(aiChatTools))
	for _, t := range aiChatTools {
		names = append(names, t.Name)
	}
	sort.Strings(names)
	return strings.Join(names, "、")
}

// findAIChatTool 按名字找工具。找不到就是找不到：绝不"猜一个差不多的"执行。
func findAIChatTool(name string) (aiChatTool, bool) {
	for _, t := range aiChatTools {
		if t.Name == name {
			return t, true
		}
	}
	return aiChatTool{}, false
}

// runAIChatTool 执行一个工具，把结果压成一段 JSON 文本塞回给模型。
// 出错也当作"结果"交给模型，让它自己跟用户说人话，别在这层直接 500。
func runAIChatTool(r *http.Request, name string) string {
	t, ok := findAIChatTool(name)
	if !ok {
		// 别用字符串拼 JSON：模型可能点一个带引号的名字，拼出来就不是合法 JSON 了
		b, _ := json.Marshal(map[string]any{
			"error": "面板里没有叫 " + name + " 的工具。这里只能查这几样：" + aiChatToolNames() + "，而且都只能看不能改",
		})
		return string(b)
	}
	data, err := t.Run(r)
	if err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return string(b)
	}
	b, err := json.Marshal(data)
	if err != nil {
		return `{"error":"这个工具查出来的东西没法整理成文本"}`
	}
	if len(b) > aiChatToolMaxByte {
		// 塞太多会把上下文顶爆，也更容易让它跑偏；截一段并明说截了
		cut := aiChatToolMaxByte
		for cut > 0 && !utf8RuneStart(b[cut]) {
			cut--
		}
		small, _ := json.Marshal(map[string]any{
			"note":    "结果太长，只给了前面一部分；需要更细就问得具体一点",
			"preview": string(b[:cut]),
		})
		return string(small)
	}
	return string(b)
}

// utf8RuneStart 判断这个字节是不是一个字符的开头（截断时别把汉字劈成半个）。
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// ---------- 和模型来回 ----------

type aiToolCall struct {
	ID   string
	Name string
}

type aiTurn struct {
	Text      string
	ToolCalls []aiToolCall
	Assistant map[string]any // 原样塞回对话用的那条 assistant 消息
}

// aiChatTurn 发一轮，拿回"说的话"和"想点的工具"。
// 各家兼容接口都按 OpenAI 的 tools/tool_calls 走，这里只认这一种形状。
func aiChatTurn(c aiConf, msgs []map[string]any) (aiTurn, error) {
	body, _ := json.Marshal(map[string]any{
		"model":       c.Model,
		"messages":    msgs,
		"tools":       aiChatToolsWire(),
		"tool_choice": "auto",
		"max_tokens":  800,
		"temperature": 0.3,
		"stream":      false,
	})
	raw, err := aiHTTPDo(c, chatURL(c.Base), body, aiChatCallTime)
	if err != nil {
		return aiTurn{}, err
	}

	var out struct {
		Choices []struct {
			Message json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return aiTurn{}, errors.New("它回了话，但不是这个格式——这个地址多半不是 OpenAI 兼容的接口")
	}
	var msg map[string]any
	if err := json.Unmarshal(out.Choices[0].Message, &msg); err != nil {
		return aiTurn{}, errors.New("它回的内容看不懂，换个模型名试试")
	}

	turn := aiTurn{Assistant: msg}
	turn.Text, _ = msg["content"].(string)
	turn.Text = strings.TrimSpace(turn.Text)

	if calls, ok := msg["tool_calls"].([]any); ok {
		for _, it := range calls {
			o, _ := it.(map[string]any)
			fn, _ := o["function"].(map[string]any)
			id, _ := o["id"].(string)
			name, _ := fn["name"].(string)
			if strings.TrimSpace(name) == "" {
				continue
			}
			turn.ToolCalls = append(turn.ToolCalls, aiToolCall{ID: id, Name: strings.TrimSpace(name)})
		}
	}
	return turn, nil
}

// aiChatToolsWire 把工具清单翻成接口要的形状。
func aiChatToolsWire() []map[string]any {
	out := make([]map[string]any, 0, len(aiChatTools))
	for _, t := range aiChatTools {
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Desc,
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
		})
	}
	return out
}

// ---------- 接口 ----------

// apiAIChat 面板里那个能自由打字的框。
//
// 收 {messages:[{role,content}...]}，回 {reply, tools, ms}。
// 整段在全局锁外面（pathSelfLocked 里登记了），因为一次问话可能连着等两三轮模型。
func apiAIChat(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	arr, _ := m["messages"].([]any)
	if len(arr) == 0 {
		failJSON(w, "没收到问题。在框里打一句话再发", 1)
		return
	}
	if len(arr) > aiChatMaxMsgs {
		failJSON(w, "对话太长了，一次最多带 "+strconv.Itoa(aiChatMaxMsgs)+" 条。换个新话题就重新开一个框", 1)
		return
	}

	msgs := make([]map[string]any, 0, len(arr)+1)
	total := 0
	for _, it := range arr {
		o, _ := it.(map[string]any)
		role := strings.TrimSpace(strVal(o, "role"))
		text := strVal(o, "content")
		if role != "user" && role != "assistant" {
			failJSON(w, "对话里只能有「我问」和「它答」，别的东西不收", 1)
			return
		}
		if strings.TrimSpace(text) == "" {
			failJSON(w, "有一条是空的，删掉再发", 1)
			return
		}
		n := len([]rune(text))
		if n > aiChatMaxChars {
			failJSON(w, "单条太长了（最多 "+strconv.Itoa(aiChatMaxChars)+" 字）。分段问，它一段一段查得清", 1)
			return
		}
		total += n
		if total > aiChatMaxTotalCh {
			failJSON(w, "这次带上来的话太长了，加起来别超过 "+strconv.Itoa(aiChatMaxTotalCh)+" 字", 1)
			return
		}
		msgs = append(msgs, map[string]any{"role": role, "content": text})
	}
	if msgs[len(msgs)-1]["role"] != "user" {
		failJSON(w, "最后一条得是你问的那句", 1)
		return
	}

	// 三个格子是台账里的 map，这个 handler 在全局锁外面，自己拿一小段读锁抄出来。
	// 不抄就是在读一个随时可能被设置的 handler 改写的 map——真机上会直接崩。
	storeMu.RLock()
	c := aiConfNow()
	storeMu.RUnlock()
	if !c.ready() {
		failJSON(w, "还没配 AI 助手。到「设置 → AI 助手」把地址和模型名填上（不填的话，面板其它功能照常用）", 1)
		return
	}
	msgs = append([]map[string]any{{"role": "system", "content": aiChatSysPrompt}}, msgs...)

	start := time.Now()
	used := []string{}
	seen := map[string]bool{}

	for round := 0; round < aiChatRounds; round++ {
		turn, err := aiChatTurn(c, msgs)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		if len(turn.ToolCalls) == 0 {
			if turn.Text == "" {
				failJSON(w, "连上了，但它一个字没回。换个模型名，或者问得具体一点", 1)
				return
			}
			okJSON(w, map[string]any{
				"reply": turn.Text,
				"tools": used,
				"ms":    int(time.Since(start).Milliseconds()),
			}, "")
			return
		}

		// 把它这条（带 tool_calls 的）原样放回去，少了这条，下一轮它会不认账
		msgs = append(msgs, turn.Assistant)
		for i, tc := range turn.ToolCalls {
			if i >= aiChatMaxToolCall {
				msgs = append(msgs, map[string]any{
					"role": "tool", "tool_call_id": tc.ID,
					"content": `{"error":"一次最多查三样，剩下的等下一句再问"}`,
				})
				continue
			}
			// 点名要的东西不在清单里：也回一条（告诉它"没有这个"），但不算"查过"
			if _, exists := findAIChatTool(tc.Name); !exists {
				msgs = append(msgs, map[string]any{
					"role": "tool", "tool_call_id": tc.ID,
					"content": runAIChatTool(r, tc.Name),
				})
				continue
			}
			// 同一个工具反复点没有意义（数据是同一份快照），挡掉省一轮
			if seen[tc.Name] {
				msgs = append(msgs, map[string]any{
					"role": "tool", "tool_call_id": tc.ID,
					"content": `{"error":"这个刚查过了，数据没变，直接用刚才的结果"}`,
				})
				continue
			}
			seen[tc.Name] = true
			used = append(used, tc.Name)
			msgs = append(msgs, map[string]any{
				"role": "tool", "tool_call_id": tc.ID,
				"content": runAIChatTool(r, tc.Name),
			})
		}
	}

	failJSON(w, "它连着查了好几轮还没收住。换个问法，比如「现在磁盘还剩多少」这种一句话能答完的", 1)
}
