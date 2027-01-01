package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSSLJobStateMachine(t *testing.T) {
	old := sslJob
	sslJob = &sslJobState{}
	defer func() { sslJob = old }()

	if !sslJob.begin("a.example.com") {
		t.Fatal("第一次应该能开始")
	}
	if sslJob.begin("b.example.com") {
		t.Fatal("已经在跑了，第二次必须拒绝")
	}
	sslJob.setStage("正在申请")
	if s := sslJob.snapshot(); s["domain"] != "a.example.com" || s["stage"] != "正在申请" {
		t.Fatalf("状态不对：%v", s)
	}
	sslJob.failWith("a.example.com", "80 端口连不上")
	s := sslJob.snapshot()
	if s["running"].(bool) || s["fail"] != "80 端口连不上" {
		t.Fatalf("失败后状态不对：%v", s)
	}
	if !sslJob.begin("c.example.com") {
		t.Fatal("失败之后应该能重新开始")
	}
	sslJob.succeed("c.example.com", "证书已装好")
	s = sslJob.snapshot()
	if s["running"].(bool) || s["last_domain"] != "c.example.com" {
		t.Fatalf("成功后状态不对：%v", s)
	}
}

// 申请证书的入口只做校验+下单，绝不能在这里同步跑 acme。
func TestSSLApplyRejectsBadInput(t *testing.T) {
	old := sslJob
	sslJob = &sslJobState{}
	defer func() { sslJob = old }()

	cases := []struct {
		body string
		want string
	}{
		{`{}`, "域名不能为空"},
		{`{"domain":"   "}`, "域名不能为空"},
		{`{"domain":"not a domain!"}`, "域名不合法"},
		{`{"domain":"a.example.com","email":"bad-mail"}`, "邮箱格式不对"},
	}
	for _, c := range cases {
		r := adminReq("POST", "/api/ssl/apply")
		r.Body = io.NopCloser(strings.NewReader(c.body))
		rec := httptest.NewRecorder()
		apiSSLApply(rec, r)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s 返回的不是 JSON：%s", c.body, rec.Body.String())
		}
		if resp["code"].(float64) == 0 {
			t.Fatalf("%s 应该被拦下", c.body)
		}
		if msg, _ := resp["msg"].(string); !strings.Contains(msg, c.want) {
			t.Fatalf("%s 提示不对：%s", c.body, msg)
		}
		if sslJob.snapshot()["running"].(bool) {
			t.Fatal("被拦下的请求不该启动后台任务")
		}
	}
}

var _ http.Handler = http.HandlerFunc(apiSSLApply)
