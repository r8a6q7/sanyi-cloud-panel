package panel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 直接调 handler 时没有中间件注入登录态，手工补一个，
// 不然走到"记操作日志"那一步会拿 nil 解引用。
func withAdminSession(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessKey, &Session{UID: 1, Username: "admin", Role: RoleAdmin}))
}

// 改站时目录不许动：目录跟网站名、配置文件名是一套的，
// 放开了改会让站点指到一个空目录，页面立刻白屏，而面板不会替你搬文件。
func TestSiteRootPathIsImmutable(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		s := mkSite(10, 0, "web1")
		s.RootPath = NginxWebRoot + "/web1"
		s.Port = 80
		// 停用状态：只验台账改动，不去碰系统 nginx
		s.Status = 0
		db.Sites = []Site{s}

		body := `{"root_path":"` + NginxWebRoot + `/other"}`
		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		// 注意：业务失败沿用全项目约定——HTTP 200 + body 里 code:1，
		// 所以这里看 body，不看状态码。
		body1 := w.Body.String()
		if strings.Contains(body1, `"code":0`) {
			t.Fatal("改目录竟然成功了：站点会指到空目录，页面白屏")
		}
		if !strings.Contains(body1, "不能改") {
			t.Fatalf("拒绝理由要说人话，实际：%s", body1)
		}
		if db.Sites[0].RootPath != NginxWebRoot+"/web1" {
			t.Fatalf("目录被改了：%s", db.Sites[0].RootPath)
		}

		// 原样提交（前端 readonly 会把原值一起带上来）应当通过，不能把正常保存也拦掉
		body2 := `{"root_path":"` + NginxWebRoot + `/web1","domain":"a.example.com"}`
		r2 := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(body2))
		r2.Header.Set("Content-Type", "application/json")
		r2.SetPathValue("id", "10")
		r2 = withAdminSession(r2)
		w2 := httptest.NewRecorder()
		apiSitesUpdate(w2, r2)
		if !strings.Contains(w2.Body.String(), `"code":0`) {
			t.Fatalf("原值提交被误拦：%s", w2.Body.String())
		}
		if db.Sites[0].Domain != "a.example.com" {
			t.Fatal("域名没写进去")
		}
	})
}

// 备注要能清空。以前是「非空才写」，用户删掉备注保存后它又冒出来。
func TestSiteRemarkCanBeCleared(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		s := mkSite(10, 0, "web1")
		s.Remark = "老备注"
		db.Sites = []Site{s}

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"remark":""}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if w.Code != 200 {
			t.Fatalf("清空备注失败：%s", w.Body.String())
		}
		if db.Sites[0].Remark != "" {
			t.Fatalf("备注没清掉，还是：%q", db.Sites[0].Remark)
		}
	})
}

// 域名要能解绑：以前走「非空才写」，用户把域名删干净保存，域名又冒出来了
// （跟备注那个老毛病一模一样），结果想改成纯 IP 访问只能删站重建。
func TestSiteDomainCanBeCleared(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(21, 0, "web21")
		s.Domain = "a.example.com"
		s.Port = 80
		s.RootPath = NginxWebRoot + "/web21"
		s.Status = 0 // 停用：只验台账，不碰系统 nginx
		db.Sites = []Site{s}

		body := `{"domain":"","port":80}`
		r := httptest.NewRequest("PUT", "/api/sites/21", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "21")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if got := db.Sites[0].Domain; got != "" {
			t.Fatalf("域名没解绑，还是 %q", got)
		}
		// 得告诉用户"现在怎么打开"，不然以为站被改坏了
		if !strings.Contains(w.Body.String(), "解绑") {
			t.Fatalf("解绑后要说清楚现在怎么打开，实际：%s", w.Body.String())
		}
	})
}

// 没传 domain 字段的请求（比如只改备注）不许动域名——改空和没提是两回事。
func TestSiteDomainKeptWhenFieldOmitted(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(22, 0, "web22")
		s.Domain = "keep.example.com"
		s.Port = 80
		s.RootPath = NginxWebRoot + "/web22"
		s.Status = 0
		db.Sites = []Site{s}

		body := `{"remark":"只改备注"}`
		r := httptest.NewRequest("PUT", "/api/sites/22", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "22")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if db.Sites[0].Domain != "keep.example.com" {
			t.Fatalf("没传 domain 却把域名改了：%q", db.Sites[0].Domain)
		}
	})
}

// 解绑后这个站得靠端口区分。80 的默认位已经有别的"没域名"站在用，
// 就得自动让开端口——两个 server_name _ 撞在一起，后改的那个看着在跑其实不生效。
func TestSiteDomainClearYields80ToExisting(t *testing.T) {
	withTestDB(t, func() {
		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		// 邻居：没域名、运行中、占着 80 的默认位
		a := mkSite(23, 0, "iponly")
		a.Domain = ""
		a.Port = 80
		a.Status = 1
		a.RootPath = NginxWebRoot + "/iponly"
		// 本站：有域名，要解绑
		b := mkSite(24, 0, "web24")
		b.Domain = "b.example.com"
		b.Port = 80
		b.Status = 0
		b.RootPath = NginxWebRoot + "/web24"
		db.Sites = []Site{a, b}

		body := `{"domain":"","port":80}`
		r := httptest.NewRequest("PUT", "/api/sites/24", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "24")
		r = withAdminSession(r)
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)

		if !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("解绑被拦了：%s", w.Body.String())
		}
		if got := db.Sites[1].Port; got == 80 {
			t.Fatal("80 已经被别的没域名站占着，还留在 80 上会撞车")
		}
	})
}
