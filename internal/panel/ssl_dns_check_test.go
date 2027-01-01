package panel

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// 手动 TXT 那条路上，用户最贵的资源是"每小时 5 次验证机会"。
// 所以面板要能自己先查一遍记录生效没有，别让人盲试。
// 这些测试全部走替身，不真去敲公网 DNS（又慢又会被网络环境影响）。

func stubTXTLookup(t *testing.T, m map[string][]string, errs map[string]error) {
	t.Helper()
	old := dnsTXTLookup
	dnsTXTLookup = func(name string) ([]string, error) {
		if errs != nil {
			if e, ok := errs[name]; ok {
				return nil, e
			}
		}
		if v, ok := m[name]; ok {
			return v, nil
		}
		return nil, errStr("no such host")
	}
	t.Cleanup(func() { dnsTXTLookup = old })
}

func TestCheckDNSRecordsBothFound(t *testing.T) {
	stubTXTLookup(t, map[string][]string{
		"_acme-challenge.example.com": {"other-value", "AAA111"},
		"_acme-challenge.www.example.com": {
			"'" + "bbb222" + "'", // 服务商把引号一起存进去的常见情况
		},
	}, nil)
	recs := []dnsTxtRecord{
		{Name: "_acme-challenge.example.com", Value: "aaa111"},
		{Name: "_acme-challenge.www.example.com", Value: "BBB222"},
	}
	checks, allOK := checkDNSRecords(recs)
	if !allOK {
		t.Fatalf("两条都对上了，却判成没生效：%+v", checks)
	}
	if len(checks) != 2 || !checks[0].Found || !checks[1].Found {
		t.Fatalf("单条结果不对：%+v", checks)
	}
	if checks[0].Seen != 2 {
		t.Errorf("第一个名字下现有 2 条 TXT，应该报 2，实际 %d", checks[0].Seen)
	}
	if checks[1].Err != "" {
		t.Errorf("带引号的值应该能认出来，不该报错：%q", checks[1].Err)
	}
}

// 同一个名字下有多条 TXT 是常态（同一张证书的 www 那条可能就挂在这），
// 只加了一条也够——只要我们要的那个值在，就不能报"没生效"。
func TestCheckDNSRecordsOneOfManyMatches(t *testing.T) {
	stubTXTLookup(t, map[string][]string{
		"_acme-challenge.example.com": {"x", "y", "needle"},
	}, nil)
	checks, allOK := checkDNSRecords([]dnsTxtRecord{{Name: "_acme-challenge.example.com", Value: "needle"}})
	if !allOK || len(checks) != 1 || !checks[0].Found {
		t.Fatalf("值在三条里，应该算查到：%+v allOK=%v", checks, allOK)
	}
}

func TestCheckDNSRecordsMissAndLookupError(t *testing.T) {
	stubTXTLookup(t,
		map[string][]string{"_acme-challenge.a.com": {"别的值"}},
		map[string]error{"_acme-challenge.b.com": errStr("lookup _acme-challenge.b.com: no such host")})
	checks, allOK := checkDNSRecords([]dnsTxtRecord{
		{Name: "_acme-challenge.a.com", Value: "want"},
		{Name: "_acme-challenge.b.com", Value: "want"},
	})
	if allOK {
		t.Fatal("都没对上却判成生效了")
	}
	if checks[0].Found || checks[0].Seen != 1 {
		t.Errorf("第一条应该『没查到值、名下有一条别人的』，实际 %+v", checks[0])
	}
	if checks[1].Err == "" {
		t.Error("查不动的那条必须带一句人话原因")
	}
	if !strings.Contains(checks[1].Err, "查不到任何记录") {
		t.Errorf("no such host 应该翻成『查不到任何记录』，实际 %q", checks[1].Err)
	}
}

func TestCheckDNSRecordsEmptyMeansNotOK(t *testing.T) {
	stubTXTLookup(t, map[string][]string{}, nil)
	if _, allOK := checkDNSRecords(nil); allOK {
		t.Fatal("一条记录都没有，不能算『都查到了』")
	}
}

// 接口层：状态机里挂着两条记录，GET 一次要回两条结果 + 一句人话。
func TestAPISSLDNSCheckReportsPerRecord(t *testing.T) {
	testSite(t)
	stubTXTLookup(t, map[string][]string{"_acme-challenge.example.com": {"good"}}, nil)

	oldJob := sslJob
	sslJob = &sslJobState{steps: newSSLSteps()}
	t.Cleanup(func() { sslJob = oldJob })
	sslJob.mu.Lock()
	sslJob.domain = "example.com"
	sslJob.phase = "dns"
	sslJob.running = false
	sslJob.dnsRecords = []dnsTxtRecord{
		{Name: "_acme-challenge.example.com", Value: "good"},
		{Name: "_acme-challenge.www.example.com", Value: "bad"},
	}
	sslJob.mu.Unlock()

	w := httptest.NewRecorder()
	apiSSLDNSCheck(w, testReq("GET", "/api/ssl/dns/check", ""))
	if w.Code != 200 {
		t.Fatalf("状态码 %d：%s", w.Code, w.Body.String())
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			AllOK   bool          `json:"all_ok"`
			Records []dnsTxtCheck `json:"records"`
			Msg     string        `json:"msg"`
			Domain  string        `json:"domain"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的 JSON 读不动：%v（%s）", err, w.Body.String())
	}
	if resp.Code != 0 {
		t.Fatalf("code=%d", resp.Code)
	}
	if resp.Data.AllOK {
		t.Error("还有一条没查到，all_ok 不能是 true")
	}
	if len(resp.Data.Records) != 2 || !resp.Data.Records[0].Found || resp.Data.Records[1].Found {
		t.Fatalf("两条的结论不对：%+v", resp.Data.Records)
	}
	if resp.Data.Msg == "" || resp.Data.Domain != "example.com" {
		t.Errorf("缺少人话结论或域名：%+v", resp.Data)
	}
}

// 没在等记录时（比如普通方式在跑），查这个接口要如实说没东西可查，别回空成功。
func TestAPISSLDNSCheckNothingPending(t *testing.T) {
	testSite(t)
	oldJob := sslJob
	sslJob = &sslJobState{steps: newSSLSteps()}
	t.Cleanup(func() { sslJob = oldJob })

	w := httptest.NewRecorder()
	apiSSLDNSCheck(w, testReq("GET", "/api/ssl/dns/check", ""))
	// 这个项目的失败回的是 200 + code=1（前端认 code，不认状态码），所以这里看 code
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的 JSON 读不动：%v（%s）", err, w.Body.String())
	}
	if resp.Code == 0 {
		t.Fatalf("没有在等记录却回了成功：%s", w.Body.String())
	}
	if !strings.Contains(resp.Msg, "没有在等 TXT 记录") {
		t.Errorf("提示没写清：%s", resp.Msg)
	}
}
