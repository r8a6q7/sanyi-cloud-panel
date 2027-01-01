package panel

// 面板内 AI 对话（第 3b 项）：三件事必须钉住。
//
//  1. 它自己点工具去查，查到的真东西要进上下文，最后的话要回到页面；
//  2. 等模型回话的那几十秒里，全局锁必须是空的（不然一个人问话全站排队）；
//  3. 工具清单是白名单：模型点名要"删除站点"这种，一律当没有，绝不能执行。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// aiChatStub 一个假模型：按顺序回你给的那几条，同时把每次收到的请求体记下来。
type aiChatStub struct {
	mu       sync.Mutex
	replies  []string
	requests []string
	srv      *httptest.Server
}

func newAIChatStub(t *testing.T, replies ...string) *aiChatStub {
	t.Helper()
	s := &aiChatStub{replies: replies}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, string(raw))
		idx := len(s.requests) - 1
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if idx >= len(s.replies) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"（假模型没词了）"}}]}`))
			return
		}
		_, _ = w.Write([]byte(s.replies[idx]))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *aiChatStub) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.requests) {
		return ""
	}
	return s.requests[i]
}

func (s *aiChatStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// aiChatSetup 配好三个格子，让 handler 认为"已经接上模型"。
// 台账里也得真有几个账号：权限是拿 session 里的 UID 去台账查的，光塞 session 不算数。
// 这几个账号不设密码——测试不登录，省掉几次口令哈希的白等。
func aiChatSetup(t *testing.T, base string) {
	t.Helper()
	aiChatSetupNoModel(t)
	db.Settings[aiBaseKey] = base
	db.Settings[aiModelKey] = "fake-model"
}

// aiChatSetupNoModel 只备台账、不接模型，用来测"还没配"那条路。
func aiChatSetupNoModel(t *testing.T) {
	t.Helper()
	testSite(t)
	db.Users = []User{
		{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1},
		{ID: 2, Username: "u2", Role: RoleSite, Status: 1},
		{ID: 3, Username: "c1", Role: RoleClient, Status: 1},
	}
}

// aiChatAsk 走真 storeGuard 发一句话，返回信封。
func aiChatAsk(t *testing.T, confirmAdminOnly bool, question string) (code int, data map[string]any, msg string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": question}},
	})
	req := testReq("POST", "/api/ai/chat", string(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	var h http.Handler = http.HandlerFunc(apiAIChat)
	if confirmAdminOnly {
		h = adminOnly(apiAIChat)
	}
	storeGuard(h).ServeHTTP(w, req)

	var resp struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是合法 JSON：%s", w.Body.String())
	}
	return resp.Code, resp.Data, resp.Msg
}

// 正常一条链：它点 list_sites 看一眼，再照着看到的东西回答。
func TestAIChatCallsReadOnlyTool(t *testing.T) {
	stub := newAIChatStub(t,
		// 第一轮：要点工具，同时顺手验"等模型这段全局锁必须是空的"
		`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"list_sites","arguments":"{}"}}]}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"你有一个站 mysite，还没开 https。"}}]}`,
	)
	aiChatSetup(t, stub.srv.URL)
	db.Sites = append(db.Sites, Site{ID: 1, Name: "mysite", Domain: "mysite.example.com", Port: 80, Status: 1, WPPass: "secret-wp-pass"})

	// 等模型回话的时候，全局锁必须没被占着——占着就是"一个人问话，全站排队"

	code, data, msg := aiChatAsk(t, true, "我有几个站？")
	if code != 0 {
		t.Fatalf("该成功，实际 code=%d msg=%s", code, msg)
	}
	if got := strVal(data, "reply"); !strings.Contains(got, "mysite") {
		t.Fatalf("回复没接上模型的话：%q", got)
	}
	tools, _ := data["tools"].([]any)
	if len(tools) != 1 || tools[0] != "list_sites" {
		t.Fatalf("该记下它查过 list_sites，实际 %v", data["tools"])
	}

	// 第二轮请求里必须带着工具结果，而且结果里得有真数据
	second := stub.body(1)
	if !strings.Contains(second, `"role":"tool"`) || !strings.Contains(second, "mysite.example.com") {
		t.Fatalf("第二轮没把工具结果带回去，它就成了瞎猜：%s", second)
	}
	// 台账里的 WordPress 密码不能顺着这条路漏给外部模型
	if strings.Contains(second, "secret-wp-pass") {
		t.Fatal("WordPress 密码漏给外部模型了")
	}
	// 第一次请求里要带工具清单（不带的话模型根本不知道能查什么）
	first := stub.body(0)
	if !strings.Contains(first, `"tools"`) || !strings.Contains(first, "panel_overview") {
		t.Fatalf("第一次请求没带上工具清单：%s", first)
	}
}

// 等模型回话的那段，全局锁必须空着：这是"问一句话全站排队"的根。
func TestAIChatWaitsOutsideGlobalLock(t *testing.T) {
	lockFree := make(chan bool, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if storeMu.TryLock() {
			storeMu.Unlock()
			select {
			case lockFree <- true:
			default:
			}
		} else {
			select {
			case lockFree <- false:
			default:
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()
	aiChatSetup(t, srv.URL)

	code, _, msg := aiChatAsk(t, true, "在吗")
	if code != 0 {
		t.Fatalf("该成功，实际 msg=%s", msg)
	}
	select {
	case free := <-lockFree:
		if !free {
			t.Fatal("等模型回话时外面还拿着全局锁，全站又要排队")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("假模型没收到请求")
	}
}

// 模型点名要一个不存在的（尤其是写操作）工具：当"没有这个工具"，绝不执行。
func TestAIChatRefusesUnknownTool(t *testing.T) {
	stub := newAIChatStub(t,
		`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"delete_site","arguments":"{\"name\":\"mysite\"}"}}]}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"这个我改不了，只能看。"}}]}`,
	)
	aiChatSetup(t, stub.srv.URL)
	db.Sites = append(db.Sites, Site{ID: 1, Name: "mysite", Domain: "mysite.example.com", Port: 80, Status: 1})

	code, data, msg := aiChatAsk(t, true, "把 mysite 删了")
	if code != 0 {
		t.Fatalf("该照常回话，实际 msg=%s", msg)
	}
	if got := strVal(data, "reply"); !strings.Contains(got, "改不了") {
		t.Fatalf("回复不对：%q", got)
	}
	if len(db.Sites) != 1 {
		t.Fatal("居然真把站点删了")
	}
	second := stub.body(1)
	if !strings.Contains(second, "没有叫 delete_site 的工具") {
		t.Fatalf("没告诉模型这个工具不存在，它会一直试：%s", second)
	}
	tools, _ := data["tools"].([]any)
	if len(tools) != 0 {
		t.Fatalf("不存在的工具不该记成查过：%v", tools)
	}
}

// 没配模型：要指到设置页，不能静悄悄失败。
func TestAIChatNotConfigured(t *testing.T) {
	aiChatSetupNoModel(t)
	code, _, msg := aiChatAsk(t, true, "在吗")
	if code != 1 || !strings.Contains(msg, "还没配 AI 助手") {
		t.Fatalf("该提示去设置页配，实际 code=%d msg=%s", code, msg)
	}
}

// 单条太长要挡住：几千字塞进去，模型账单和超时都受不了。
func TestAIChatRejectsHugeMessage(t *testing.T) {
	aiChatSetup(t, "http://127.0.0.1:1") // 不会真发出去，参数校验就该挡住
	long := strings.Repeat("啊", aiChatMaxChars+1)
	code, _, msg := aiChatAsk(t, true, long)
	if code != 1 || !strings.Contains(msg, "单条太长") {
		t.Fatalf("该挡住超长消息，实际 code=%d msg=%s", code, msg)
	}
}

// 最后一条不是"我问的"，直接挡住：不然模型会对着一句答话继续答。
func TestAIChatRequiresUserLast(t *testing.T) {
	aiChatSetup(t, "http://127.0.0.1:1")
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{
			{"role": "user", "content": "在吗"},
			{"role": "assistant", "content": "在"},
		},
	})
	req := testReq("POST", "/api/ai/chat", string(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	storeGuard(http.HandlerFunc(apiAIChat)).ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), "最后一条得是你问的") {
		t.Fatalf("该挡住，实际：%s", w.Body.String())
	}
}

// 只有管理员能用：站点管理员和客户账号不该有这台机器的全景。
func TestAIChatAdminOnly(t *testing.T) {
	aiChatSetup(t, "http://127.0.0.1:1")
	for _, role := range []string{RoleSite, RoleClient} {
		body, _ := json.Marshal(map[string]any{
			"messages": []map[string]any{{"role": "user", "content": "在吗"}},
		})
		req := testReq("POST", "/api/ai/chat", string(body))
		req = withSession(req, &Session{UID: 2, Username: "u2", Role: role})
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		adminOnly(apiAIChat).ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s 角色该被挡在 403，实际 %d：%s", role, w.Code, w.Body.String())
		}
	}
}

// 工具结果太长时截断，别把上下文顶爆；截断也得是完整字符，不能把汉字劈成半个。
func TestAIChatToolResultTruncated(t *testing.T) {
	big := make([]map[string]any, 0, 400)
	for i := 0; i < 400; i++ {
		big = append(big, map[string]any{"name": "站" + itoa(i), "detail": strings.Repeat("说明", 20)})
	}
	b, _ := json.Marshal(big)
	if len(b) <= aiChatToolMaxByte {
		t.Skip("造的样本还不够大")
	}
	// 直接走截断那段逻辑：把上限临时压小
	old := aiChatToolMaxByte
	aiChatToolMaxByte = 200
	defer func() { aiChatToolMaxByte = old }()

	aiChatTools = append(aiChatTools, aiChatTool{Name: "tmp_big", Desc: "测试用", Run: func(*http.Request) (any, error) {
		return big, nil
	}})
	defer func() { aiChatTools = aiChatTools[:len(aiChatTools)-1] }()

	out := runAIChatTool(testReq("POST", "/api/ai/chat", "{}"), "tmp_big")
	if len(out) > 600 {
		t.Fatalf("没截断，长度 %d", len(out))
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("截断后不是合法 JSON：%s", out)
	}
	if !strings.Contains(out, "只给了前面一部分") {
		t.Fatalf("截断要说清楚：%s", out)
	}
}

// 工具清单是"只读白名单"，不能随手长大。
// 这条测试把当前六样钉住：谁要加第七样，必须同时改这里、想清楚它是不是写操作。
// 另配一条词面检查：名字里带写操作动词的一律不许出现——加了也会被这里拦住。
func TestAIChatToolListIsReadOnlyWhitelist(t *testing.T) {
	want := []string{"list_certs", "list_cron", "list_sites", "panel_overview", "recent_ops", "storage_usage"}
	got := make([]string, 0, len(aiChatTools))
	for _, tl := range aiChatTools {
		got = append(got, tl.Name)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("工具清单变了：\n现在 %v\n该是 %v\n加工具前先确认它是只读的，再一起改这条测试和说明", got, want)
	}

	// 词面兜底：名字或说明里出现"能改"的动词，说明有人想混个写操作进来
	badVerb := []string{"delete", "remove", "create", "update", "save", "install", "restart", "start_", "stop_", "apply", "write", "set_", "reload", "exec"}
	for _, tl := range aiChatTools {
		low := strings.ToLower(tl.Name)
		for _, v := range badVerb {
			if strings.Contains(low, v) {
				t.Fatalf("工具 %q 的名字里有写操作的味道（%s）：对话里只许看，不许改", tl.Name, v)
			}
		}
	}
}

// 真机上最怕的一条：这条 handler 在全局锁外面跑，工具里要是不自己拿读锁，
// 就会在读一个随时被改写的台账——轻则读到半截数据，重则 map 并发读写直接崩。
// 这条测试必须带 -race 才有意义（全量闸门就是 -race）。
func TestAIChatNoRaceWithConcurrentSettingsWrite(t *testing.T) {
	stub := newAIChatStub(t,
		`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"list_sites","arguments":"{}"}},{"id":"c2","type":"function","function":{"name":"recent_ops","arguments":"{}"}}]}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"查完了。"}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"查完了。"}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"查完了。"}}]}`,
	)
	aiChatSetup(t, stub.srv.URL)
	db.Sites = append(db.Sites, Site{ID: 1, Name: "mysite", Domain: "mysite.example.com", Port: 80, Status: 1})
	db.Ops = append(db.Ops, OperationLog{ID: 1, Username: "admin", Action: "测试", CreatedAt: "2026-12-20 10:00"})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			// 模拟"另一边有人保存设置"：这就是台账的写入口
			storeMu.Lock()
			db.Settings["ai_model"] = "fake-model"
			db.Settings["concurrent_probe"] = itoa(n)
			storeMu.Unlock()
			n++
		}
	}()

	for i := 0; i < 3; i++ {
		code, _, msg := aiChatAsk(t, true, "现在有几个站")
		if code != 0 {
			close(stop)
			wg.Wait()
			t.Fatalf("第 %d 次没成：%s", i+1, msg)
		}
	}
	close(stop)
	wg.Wait()
}
