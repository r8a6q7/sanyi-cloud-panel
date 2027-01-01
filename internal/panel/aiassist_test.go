package panel

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 三种用法的地址写法都得归一到一个真接口上，少补一段就是 404。
func TestChatURL(t *testing.T) {
	cases := map[string]string{
		"https://api.deepseek.com":         "https://api.deepseek.com/v1/chat/completions",
		"https://api.deepseek.com/":        "https://api.deepseek.com/v1/chat/completions",
		"https://api.deepseek.com/v1":      "https://api.deepseek.com/v1/chat/completions",
		"https://api.deepseek.com/v1/":     "https://api.deepseek.com/v1/chat/completions",
		"http://127.0.0.1:11434":           "http://127.0.0.1:11434/v1/chat/completions",
		"http://127.0.0.1:11434/v1":        "http://127.0.0.1:11434/v1/chat/completions",
		"https://x.cn/v1/chat/completions": "https://x.cn/v1/chat/completions",
		"  https://a.b  ":                  "https://a.b/v1/chat/completions",
		"":                                 "",
	}
	for in, want := range cases {
		if got := chatURL(in); got != want {
			t.Fatalf("chatURL(%q) = %q，应该是 %q", in, got, want)
		}
	}
}

func TestKeyMask(t *testing.T) {
	if keyMask("") != "" {
		t.Fatal("没钥匙就不该显示掩码")
	}
	if keyMask("sk-abcdefgh1234") != "****1234" {
		t.Fatalf("掩码要露最后四位，得到 %q", keyMask("sk-abcdefgh1234"))
	}
	if keyMask("abcd") != "****" {
		t.Fatalf("短钥匙整把打掉，得到 %q", keyMask("abcd"))
	}
}

func TestAIErrHumanByStatus(t *testing.T) {
	cases := []struct {
		code int
		body string
		want string
	}{
		{401, "", "钥匙不对"},
		{403, "", "钥匙不对"},
		{404, "", "没找到接口"},
		{429, "", "限流"},
		{400, `{"error":{"message":"model not found"}}`, "模型名它不认识"},
		{500, "", "对方自己出错了"},
	}
	for _, c := range cases {
		got := aiErrHuman(nil, c.code, c.body)
		if !strings.Contains(got, c.want) {
			t.Fatalf("%d 应该提示「%s」，实际：%s", c.code, c.want, got)
		}
	}
}

func TestAIErrHumanByError(t *testing.T) {
	cases := []struct {
		msg  string
		want string
	}{
		{"dial tcp 127.0.0.1:11434: connect: connection refused", "没人应答"},
		{"dial tcp: lookup nope.invalid: no such host", "解析不出来"},
		{"context deadline exceeded", "没回话"},
		{"x509: certificate signed by unknown authority", "证书"},
	}
	for _, c := range cases {
		got := aiErrHuman(errString(c.msg), 0, "")
		if !strings.Contains(got, c.want) {
			t.Fatalf("%q 应该提示「%s」，实际：%s", c.msg, c.want, got)
		}
	}
}

type strErr string

func (e strErr) Error() string { return string(e) }

func errString(s string) error { return strErr(s) }

// 真发一次请求：本地假接口，验"发出去 → 拿回来 → 解析对"这条链。
func TestAIChatSuccess(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"通了，我是本地假模型"}}]}`))
	}))
	defer srv.Close()

	rep, err := aiChat(aiConf{Base: srv.URL, Key: "sk-test-1234", Model: "fake-model"}, "sys", "hi", 5*time.Second)
	if err != nil {
		t.Fatalf("应该成功，报错了：%v", err)
	}
	if rep.Text != "通了，我是本地假模型" {
		t.Fatalf("回复解析错了：%q", rep.Text)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("请求打到 %q，应该是 /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer sk-test-1234" {
		t.Fatalf("钥匙没带上，实际头：%q", gotAuth)
	}
	if gotModel != "fake-model" {
		t.Fatalf("模型名没传过去，实际：%q", gotModel)
	}
}

// 不填钥匙（本机 Ollama 就是这样）时，不能带一个空的 Authorization 头。
func TestAIChatNoKeyNoAuthHeader(t *testing.T) {
	var hadAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hadAuth = r.Header["Authorization"]
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	if _, err := aiChat(aiConf{Base: srv.URL, Model: "m"}, "", "hi", 5*time.Second); err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if hadAuth {
		t.Fatal("没填钥匙就不该发 Authorization 头")
	}
}

func TestAIChatUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer srv.Close()

	_, err := aiChat(aiConf{Base: srv.URL, Key: "bad", Model: "m"}, "", "hi", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "钥匙不对") {
		t.Fatalf("401 要提示钥匙不对，实际：%v", err)
	}
}

// 地址上是个讲 HTML 的网站（填错成官网），不能报成"连不上"或崩掉。
func TestAIChatNotOpenAICompatible(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>欢迎</body></html>"))
	}))
	defer srv.Close()

	_, err := aiChat(aiConf{Base: srv.URL, Model: "m"}, "", "hi", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "不是 OpenAI 兼容") {
		t.Fatalf("要明确说这个地址不是兼容接口，实际：%v", err)
	}
}

// 端口上没人：提示要能指到"Ollama 起来了吗"。
func TestAIChatConnRefused(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("本机开不了端口")
	}
	addr := l.Addr().String()
	_ = l.Close() // 立刻放掉，制造"没人应答"

	_, err = aiChat(aiConf{Base: "http://" + addr, Model: "m"}, "", "hi", 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "没人应答") {
		t.Fatalf("要提示没人应答，实际：%v", err)
	}
}

// 模型一个字不回（有的服务会这样），不能说"成功"。
func TestAIChatEmptyReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()

	_, err := aiChat(aiConf{Base: srv.URL, Model: "m"}, "", "hi", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "一个字没回") {
		t.Fatalf("空回复要明说，实际：%v", err)
	}
}
