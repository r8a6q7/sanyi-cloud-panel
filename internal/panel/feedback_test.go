package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// resetFeedback 每个用例都从干净账本开始，免得互相串。
func resetFeedback(t *testing.T) {
	t.Helper()
	if db == nil {
		db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	}
	feedbackMu.Lock()
	feedbackEvents = nil
	feedbackMu.Unlock()
	DataDir = t.TempDir()
}

func TestActionCodeStableAndShort(t *testing.T) {
	a := actionCode("应用商店 → 安装 WordPress")
	b := actionCode("应用商店 → 安装 WordPress")
	if a != b {
		t.Fatalf("同一个动作两次算出来的码不一样：%s / %s", a, b)
	}
	if len(a) != 4 {
		t.Fatalf("错误码应该是 4 位，实际 %q", a)
	}
	if strings.Trim(a, "0123456789ABCDEF") != "" {
		t.Fatalf("错误码里混进了别的字符：%q", a)
	}
	if actionCode("网站 → 新建网站") == a {
		t.Fatal("两个不同的动作算出了同一个码，太巧了，得换算法")
	}
}

func TestRedactTextHidesSecrets(t *testing.T) {
	cases := []struct {
		in    string
		must  []string // 必须出现
		never []string // 绝不能出现
	}{
		{
			in:    "连不上 203.0.113.9，请检查防火墙",
			must:  []string{"x.x.x.x"},
			never: []string{"203.0.113.9"},
		},
		{
			in:    "站点 www.my-site.com 的配置读不到",
			must:  []string{"example.com"},
			never: []string{"my-site.com"},
		},
		{
			in:    "password=Zq7-Fake-Pass 登录失败",
			must:  []string{"password=***"},
			never: []string{"Zq7-Fake-Pass"},
		},
		{
			in:    "通知已发到 597396128@qq.com",
			must:  []string{"user@example.com"},
			never: []string{"597396128@qq.com"},
		},
		{
			in:    "客服电话 13812345678",
			must:  []string{"1**********"},
			never: []string{"13812345678"},
		},
		{
			in:    "打不开 /www/wwwroot/my-site.com/wp-config.php",
			must:  []string{"/…/wp-config.php"},
			never: []string{"/www/wwwroot", "my-site.com"},
		},
		{
			in:   "nginx 配置有误：缺少 server_name",
			must: []string{"缺少 server_name"},
		},
	}
	for _, c := range cases {
		got := redactText(c.in)
		for _, m := range c.must {
			if !strings.Contains(got, m) {
				t.Errorf("原文 %q 脱敏后应该含 %q，实际是 %q", c.in, m, got)
			}
		}
		for _, n := range c.never {
			if strings.Contains(got, n) {
				t.Errorf("原文 %q 脱敏后还留着 %q，实际是 %q", c.in, n, got)
			}
		}
	}
}

func TestNormalizeAPIPath(t *testing.T) {
	cases := map[string]string{
		"/api/sites/12":            "/api/sites/{id}",
		"/api/sites/12/wordpress":  "/api/sites/{id}/wordpress",
		"/api/backups/7/restore":   "/api/backups/{id}/restore",
		"/api/sites":               "/api/sites",
		"/api/ai/20261218/confirm": "/api/ai/{id}/confirm",
	}
	for in, want := range cases {
		if got := normalizeAPIPath(in); got != want {
			t.Errorf("路径 %q 归一化应该是 %q，实际 %q", in, want, got)
		}
	}
}

func TestActionNameFallsBackToPath(t *testing.T) {
	if got := actionName("POST", "/api/sites/3/wordpress"); got != "网站 → 安装 WordPress" {
		t.Fatalf("常用动作应该有中文名，实际 %q", got)
	}
	got := actionName("POST", "/api/something/9/odd")
	if !strings.Contains(got, "/api/something/{id}/odd") {
		t.Fatalf("没登记的动作要退回接口路径，实际 %q", got)
	}
}

func TestRecordErrEventMergesSameError(t *testing.T) {
	resetFeedback(t)
	ev := ErrEvent{
		Action: "应用商店 → 安装 WordPress",
		Detail: "数据库连接超时",
		Method: "POST",
		Path:   "/api/sites/3/wordpress",
		Status: 200,
	}
	recordErrEvent(ev)
	recordErrEvent(ev)
	recordErrEvent(ev)

	list := feedbackSnapshot()
	if len(list) != 1 {
		t.Fatalf("同样的错应该合成一条，实际 %d 条", len(list))
	}
	if list[0].Count != 3 {
		t.Fatalf("次数应该是 3，实际 %d", list[0].Count)
	}
	if list[0].Path != "/api/sites/{id}/wordpress" {
		t.Fatalf("路径应该归一化，实际 %q", list[0].Path)
	}
}

func TestRecordErrEventRingCap(t *testing.T) {
	resetFeedback(t)
	for i := 0; i < maxFeedbackEvents+30; i++ {
		recordErrEvent(ErrEvent{
			Action: "接口 POST /api/x/" + itoa(i),
			Detail: "错 " + itoa(i),
			Method: "POST",
			Path:   "/api/x",
			Status: 500,
		})
	}
	list := feedbackSnapshot()
	if len(list) != maxFeedbackEvents {
		t.Fatalf("账本最多留 %d 条，实际 %d", maxFeedbackEvents, len(list))
	}
	// 最新的应该在最前面
	if !strings.Contains(list[0].Detail, itoa(maxFeedbackEvents+29)) {
		t.Fatalf("最新的那条应该排最前，实际 %q", list[0].Detail)
	}
}

func TestBuildFeedbackTextIsCleanAndUseful(t *testing.T) {
	resetFeedback(t)
	ev := ErrEvent{
		Code:    actionCode("证书 → 申请免费证书"),
		Action:  "证书 → 申请免费证书",
		Detail:  "域名 www.acme-shop.com 验证失败，服务器 203.0.113.9 连不上",
		Status:  200,
		Count:   2,
		FirstAt: "2026-12-18 10:00:00",
		LastAt:  "2026-12-18 10:05:00",
	}
	text := buildFeedbackText(&ev)

	for _, must := range []string{"反馈信息", "错误码：", "动作：证书 → 申请免费证书", "次数：2 次", "版本：v", "系统：", "已打码", "example.com", "x.x.x.x"} {
		if !strings.Contains(text, must) {
			t.Errorf("反馈文本里应该含 %q，实际：\n%s", must, text)
		}
	}
	for _, never := range []string{"acme-shop.com", "203.0.113.9"} {
		if strings.Contains(text, never) {
			t.Errorf("反馈文本里漏了 %q，实际：\n%s", never, text)
		}
	}
}

func TestFeedbackTextAPIHitByPath(t *testing.T) {
	resetFeedback(t)
	recordErrEvent(ErrEvent{
		Action: "网站 → 新建网站",
		Detail: "nginx 启动失败",
		Method: "POST",
		Path:   "/api/sites",
		Status: 200,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/feedback/text?path=/api/sites&msg=nginx", nil)
	req = asAdmin(req)
	w := httptest.NewRecorder()
	apiFeedbackText(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("状态码应该是 200，实际 %d", w.Code)
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Text string `json:"text"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回的不是合法 JSON：%v", err)
	}
	if resp.Code != 0 {
		t.Fatalf("业务码应该是 0，实际 %d", resp.Code)
	}
	if !strings.Contains(resp.Data.Text, "nginx 启动失败") {
		t.Fatalf("应该命中那条错误，实际文本：\n%s", resp.Data.Text)
	}
}

func TestFeedbackTextAPIWithNoErrors(t *testing.T) {
	resetFeedback(t)
	req := asAdmin(httptest.NewRequest(http.MethodGet, "/api/feedback/text", nil))
	w := httptest.NewRecorder()
	apiFeedbackText(w, req)

	body := w.Body.String()
	if !strings.Contains(body, "没有自动抓到错误记录") {
		t.Fatalf("一条错误都没有时应该给提示，实际：%s", body)
	}
}

// 中间件这一层最容易出错：只有 5xx 和接口里的业务错误该进账本，
// 401/404 这种正常拦人不许记，否则账本一开就被刷满。
func TestRecordErrorsMiddlewareFilter(t *testing.T) {
	resetFeedback(t)

	run := func(status int, body string, path string) {
		h := recordErrors(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		req := httptest.NewRequest(http.MethodPost, path, nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	run(http.StatusOK, `{"code":0,"msg":"好了"}`, "/api/sites")
	if n := len(feedbackSnapshot()); n != 0 {
		t.Fatalf("成功请求不该记账，实际 %d 条", n)
	}

	run(http.StatusUnauthorized, `{"code":1001,"msg":"未登录"}`, "/api/sites")
	run(http.StatusNotFound, `{"code":1005,"msg":"没找到"}`, "/api/x")
	if n := len(feedbackSnapshot()); n != 0 {
		t.Fatalf("4xx 不该记账，实际 %d 条", n)
	}

	run(http.StatusOK, `{"code":2,"msg":"这一步会动系统，先问一句"}`, "/api/sites")
	if n := len(feedbackSnapshot()); n != 0 {
		t.Fatalf("code=2 是再确认一次，不是错误，实际 %d 条", n)
	}

	run(http.StatusOK, `{"code":1,"msg":"nginx 重载失败"}`, "/api/sites")
	if n := len(feedbackSnapshot()); n != 1 {
		t.Fatalf("业务错误应该记一条，实际 %d 条", n)
	}

	run(http.StatusInternalServerError, `{"code":2000,"msg":"炸了"}`, "/api/backups")
	if n := len(feedbackSnapshot()); n != 2 {
		t.Fatalf("500 应该再记一条，实际 %d 条", n)
	}
}

// 崩溃必须留堆栈，不然作者拿到错误码也只能瞎猜。
func TestRecordPanicKeepsStack(t *testing.T) {
	resetFeedback(t)
	req := httptest.NewRequest(http.MethodPost, "/api/sites/9/wordpress", nil)
	recordPanic(req, "runtime error: index out of range", []byte("goroutine 1 [running]:\nmain.foo()\n\t/app/foo.go:12"))

	list := feedbackSnapshot()
	if len(list) != 1 {
		t.Fatalf("崩溃应该记一条，实际 %d 条", len(list))
	}
	if !list[0].Panic {
		t.Fatal("这条应该标成崩溃")
	}
	if !strings.Contains(list[0].Stack, "foo.go:12") {
		t.Fatalf("堆栈没留下来：%q", list[0].Stack)
	}
	if list[0].Action != "网站 → 安装 WordPress" {
		t.Fatalf("崩溃也要说清是哪个动作，实际 %q", list[0].Action)
	}
}

// 客户账号也得能复制反馈：他最容易撞上我们没发现的坑，
// 不给他这条路，等于这个功能只服务了自己。
func TestFeedbackTextAllowedForClientRole(t *testing.T) {
	resetFeedback(t)
	db.Users = []User{{ID: 9, Username: "kefu", Role: RoleClient, Status: 1}}
	recordErrEvent(ErrEvent{
		Action: "网站 → 新建网站", Detail: "站点名称不能为空", Status: 200, Path: "/api/sites",
	})
	req := withSession(httptest.NewRequest(http.MethodGet, "/api/feedback/text", nil),
		&Session{UID: 9, Username: "kefu", Role: RoleClient})
	w := httptest.NewRecorder()
	anyRole(apiFeedbackText)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("客户复制反馈该放行，实际 %d：%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "反馈信息") {
		t.Fatalf("客户拿到的文本不对：%s", w.Body.String())
	}
}

// 但看清单、清空、改联系方式是管理员的事，客户不能碰。
func TestFeedbackAdminOnlyEndpointsRejectClient(t *testing.T) {
	resetFeedback(t)
	db.Users = []User{{ID: 9, Username: "kefu", Role: RoleClient, Status: 1}}
	cli := &Session{UID: 9, Username: "kefu", Role: RoleClient}
	cases := []struct {
		name string
		h    http.HandlerFunc
		req  *http.Request
	}{
		{"看清单", apiFeedbackRecent, httptest.NewRequest(http.MethodGet, "/api/feedback/recent", nil)},
		{"清空", apiFeedbackClear, httptest.NewRequest(http.MethodPost, "/api/feedback/clear", nil)},
		{"改联系方式", apiFeedbackContact, httptest.NewRequest(http.MethodPost, "/api/feedback/contact", nil)},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		adminOnly(c.h)(w, withSession(c.req, cli))
		if w.Code == http.StatusOK {
			t.Fatalf("客户不该能%s，实际放行了：%s", c.name, w.Body.String())
		}
	}
}

// 几天前的一次记录，报告里要标一句"旧记录"，免得人当成现在还在报。
func TestFeedbackTextMarksOldEvent(t *testing.T) {
	old := ErrEvent{
		Code: "396D", Action: "面板升级", Detail: "已经是最新版（2.0.1），不用升",
		Status: http.StatusOK, Count: 1,
		FirstAt: "2026-12-22 16:04:51", LastAt: "2026-12-22 16:04:51",
	}
	txt := buildFeedbackText(&old)
	if !strings.Contains(txt, "这条是旧记录") {
		t.Fatalf("旧记录没标出来：\n%s", txt)
	}
	// 刚刚发生的就不该带这句
	fresh := old
	fresh.FirstAt, fresh.LastAt = now(), now()
	if got := buildFeedbackText(&fresh); strings.Contains(got, "这条是旧记录") {
		t.Fatalf("刚发生的记录不该标成旧记录：\n%s", got)
	}
}
