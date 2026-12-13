package main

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
