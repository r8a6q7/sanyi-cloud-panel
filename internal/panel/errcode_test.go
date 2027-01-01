package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 错误码这套东西只有两件事要紧：
//   1) 码不能撞车、不能改含义 —— 撞了调用方永远分不清，改了老脚本当场错乱；
//   2) 码表跟文档必须一模一样 —— 文档少写一个，接进来的人就永远查不到这个码是啥。
// 下面三条就是钉这两件事。另外附一条：只读拦截真的回 1112，不是嘴上说说。

func TestErrCodeTableNoDuplicate(t *testing.T) {
	seen := map[int]string{}
	names := map[string]int{}
	for _, e := range errcodeTable {
		if old, ok := seen[e.Code]; ok {
			t.Fatalf("码 %d 撞了：%s 和 %s", e.Code, old, e.Name)
		}
		seen[e.Code] = e.Name
		if old, ok := names[e.Name]; ok {
			t.Fatalf("名字 %s 撞了：%d 和 %d", e.Name, old, e.Code)
		}
		names[e.Name] = e.Code
		if e.Name == "" || strings.ContainsAny(e.Name, " \t") {
			t.Fatalf("码 %d 的名字得是一段不带空格的英文", e.Code)
		}
	}
	if _, ok := seen[codeOK]; !ok {
		t.Fatal("码表里必须有 0（成功）")
	}
	if len(seen) < 10 {
		t.Fatalf("码表只剩 %d 条，是不是被删了", len(seen))
	}
}

// 文档里那张表是给外人看的唯一出处，代码里加了码而文档没加，等于没说。
func TestErrCodeDocInSync(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "对外API说明.md"))
	if err != nil {
		t.Fatalf("读不到文档：%v", err)
	}
	// 表行长这样：| 1101 | bad_param | 200 | 参数不对… |
	re := regexp.MustCompile(`(?m)^\|\s*(\d+)\s*\|\s*([a-z_]+)\s*\|`)
	doc := map[int]string{}
	for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
		var code int
		for _, c := range m[1] {
			code = code*10 + int(c-'0')
		}
		doc[code] = m[2]
	}
	for _, e := range errcodeTable {
		got, ok := doc[e.Code]
		if !ok {
			t.Fatalf("文档里少了码 %d（%s）", e.Code, e.Name)
		}
		if got != e.Name {
			t.Fatalf("码 %d 文档写的是 %s，代码是 %s", e.Code, got, e.Name)
		}
	}
	// 反过来也查：文档里有、代码里没有的，说明码被删了而文档没跟上
	inCode := map[int]bool{}
	for _, e := range errcodeTable {
		inCode[e.Code] = true
	}
	for c, name := range doc {
		if !inCode[c] {
			t.Fatalf("文档里的码 %d（%s）在代码里找不到", c, name)
		}
	}
}

func TestReadOnlyRejectCarriesCode(t *testing.T) {
	roStore(t, true)
	req := httptest.NewRequest(http.MethodPost, "/api/sites", nil)
	rec := httptest.NewRecorder()
	readonlyReject(rec, req)
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON：%v（%s）", err, rec.Body.String())
	}
	if out.Code != codeReadOnly {
		t.Fatalf("只读拦截该回 %d，实际 %d", codeReadOnly, out.Code)
	}
	if !strings.Contains(out.Msg, "只给人看") {
		t.Fatalf("文案该说清楚原因，实际：%s", out.Msg)
	}
}

// 续期一个不存在的证书：老代码回 code=1，调用方只能猜"是不是参数错了"。
// 现在必须明确说"不存在"，而且 HTTP 还是 200（老前端只看 code）。
func TestSSLRenewUnknownCertCode(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = old })

	req := httptest.NewRequest(http.MethodPost, "/api/ssl/987654/renew", nil)
	req.SetPathValue("id", "987654")
	req = roSession(req)
	rec := httptest.NewRecorder()
	apiSSLRenew(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP 该是 200（老前端只看 code），实际 %d", rec.Code)
	}
	var out struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON：%v", err)
	}
	if out.Code != codeCertNotFound {
		t.Fatalf("证书不存在该回 %d，实际 %d（%s）", codeCertNotFound, out.Code, rec.Body.String())
	}
}
