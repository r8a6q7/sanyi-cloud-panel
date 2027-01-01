package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 整页粘进来要原样写，不能再套一层壳——套了就成"页面里又套了个页面"，
// 豆包/AI 生成的那种整页 HTML 都会带 <!doctype html>，走的就是这条。
func TestWrapPastedHTMLKeepsFullPage(t *testing.T) {
	full := "<!doctype html>\n<html><body><h1>你好</h1></body></html>"
	if got := wrapPastedHTML(full); got != full {
		t.Fatalf("整页被改动了：%q", got)
	}
	upper := "<HTML><body>Hi</body></HTML>"
	if got := wrapPastedHTML(upper); got != upper {
		t.Fatalf("大写 <HTML> 被当成片段套壳了：%q", got)
	}
}

// 只粘中间一段内容时，要补上 charset 和手机适配，否则中文乱码、手机上缩成一条。
func TestWrapPastedHTMLWrapsFragment(t *testing.T) {
	got := wrapPastedHTML("<p>只有一段</p>")
	for _, want := range []string{"<!doctype html>", `<meta charset="utf-8">`, "<p>只有一段</p>", "viewport"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺 %q：%s", want, got)
		}
	}
}

// 面板的约定：表单不对也回 200，靠 body 里的 code=1 告诉前端"这事儿没成"。
// 所以这里断言的是内容，不是 HTTP 状态码。
func assertBizFail(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	body := rec.Body.String()
	if !strings.Contains(body, `"code":1`) {
		t.Fatalf("居然当成成功了：%s", body)
	}
	if !strings.Contains(body, want) {
		t.Fatalf("提示不对，想看到 %q，实际：%s", want, body)
	}
}

func postPaste(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/sites/paste", apiSitesPaste)
	rec := httptest.NewRecorder()
	storeGuard(mux).ServeHTTP(rec, testReq("POST", "/api/sites/paste", body))
	return rec
}

// 空内容必须当场拦住：放过去就是个空白站，用户还以为建成了。
func TestPasteSiteRejectsEmpty(t *testing.T) {
	withTestDB(t, func() {
		rec := postPaste(t, `{"name":"p1","html":"   "}`)
		assertBizFail(t, rec, "还没粘内容")
	})
}

// 超过 5MB 要拦住，并且告诉他大在哪、该怎么办。
func TestPasteSiteRejectsTooLarge(t *testing.T) {
	withTestDB(t, func() {
		huge := strings.Repeat("a", maxPasteHTML+10)
		rec := postPaste(t, `{"name":"p2","html":"`+huge+`"}`)
		assertBizFail(t, rec, "超过上限")
	})
}

// 名字这类校验必须在动 nginx 之前拦住：测试机上没有 nginx 权限，
// 这条能过就说明"表单不对"是在建站之前就挡下了（真机才不会卡在半路）。
func TestPasteSiteRejectsBadNameBeforeTouchingNginx(t *testing.T) {
	withTestDB(t, func() {
		rec := postPaste(t, `{"name":"","html":"<p>hi</p>"}`)
		assertBizFail(t, rec, "站点名称不能为空")
		if len(db.Sites) != 0 {
			t.Fatalf("校验没拦住，台账里被塞了 %d 个站", len(db.Sites))
		}
	})
}

// 已经用过的站名要拒绝，别让两个站抢同一个目录和同一份配置。
func TestPasteSiteRejectsDuplicateName(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{ID: 1, Name: "taken", Status: 1}}
		rec := postPaste(t, `{"name":"taken","html":"<p>hi</p>"}`)
		assertBizFail(t, rec, "已经用过")
	})
}
