package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 权限相关的判断函数（canTouchSite / certBelongsTo / visibleCerts）本来就有测试，
// 但那只能证明"函数判得对"，证明不了 handler 里真的调了它——把那行删掉，函数测试照样绿。
// 这组直接打 handler，钉住两件事：越权请求被拒，且台账一个字节都没被改。

func decodeJSONResp(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	return m
}

func postAs(t *testing.T, u User, path, idKey, idVal string) (*httptest.ResponseRecorder, *http.Request) {
	t.Helper()
	r := reqAs(t, u)
	r.Method = http.MethodPost
	r.URL.Path = path
	if idKey != "" {
		r.SetPathValue(idKey, idVal)
	}
	rec := httptest.NewRecorder()
	return rec, r
}

func TestSitesToggleHandlerRejectsOtherSite(t *testing.T) {
	withTestDB(t, func() {
		boss := mkUser(2, "boss", RoleSite)
		other := mkUser(3, "other", RoleSite)
		db.Users = []User{boss, other}
		db.Settings["multi_user_enabled"] = "1"
		db.Sites = []Site{
			mkSite(11, 2, "bossweb"),
			mkSite(12, 3, "otherweb"),
		}

		rec, r := postAs(t, boss, "/api/sites/12/toggle", "id", "12")
		apiSitesToggle(rec, r)

		m := decodeJSONResp(t, rec)
		if m["code"] == float64(0) {
			t.Fatalf("越权：站点管理员把别人站点的开关改成功了：%s", rec.Body.String())
		}
		// 光看 code 不够：越权放过去以后，后面的系统操作在测试环境里也会失败，
		// 那也返回非 0，看上去像"被拒了"。必须认准理由，才算真的被归属校验挡下。
		if msg, _ := m["msg"].(string); !strings.Contains(msg, "不属于你") {
			t.Fatalf("拒绝理由不是「不属于你」，说明请求不是被归属校验挡下的：%s", msg)
		}
		if db.Sites[1].Status != 1 {
			t.Fatalf("被拒的请求不该动台账，实际 status=%d", db.Sites[1].Status)
		}
		if db.Sites[0].Status != 1 {
			t.Fatalf("自己的站也不该被动，实际 status=%d", db.Sites[0].Status)
		}
	})
}

// 客户账号连自己的站都不能开关：客户账号只读，这是产品口径，不是权限细节。
func TestSitesToggleHandlerRejectsClientRole(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		cli := mkUser(2, "c1", RoleClient)
		db.Users = []User{admin, cli}
		db.Settings["multi_user_enabled"] = "1"
		c, err := addCustomer("老张", "", "", "", "")
		if err != nil {
			t.Fatalf("建客户失败：%v", err)
		}
		c.UserID = cli.ID
		db.Customers[0] = *c
		s := mkSite(11, 0, "kweb")
		s.CustomerID = c.ID
		db.Sites = []Site{s}

		rec, r := postAs(t, cli, "/api/sites/11/toggle", "id", "11")
		apiSitesToggle(rec, r)

		m := decodeJSONResp(t, rec)
		if m["code"] == float64(0) {
			t.Fatalf("越权：客户账号把站点开关改成功了：%s", rec.Body.String())
		}
		if msg, _ := m["msg"].(string); !strings.Contains(msg, "只能看") {
			t.Fatalf("拒绝理由不像「客户只读」：%s", msg)
		}
		if db.Sites[0].Status != 1 {
			t.Fatalf("被拒的请求不该动台账，实际 status=%d", db.Sites[0].Status)
		}
	})
}

func TestSSLRenewHandlerRejectsOtherDomain(t *testing.T) {
	withTestDB(t, func() {
		boss := mkUser(2, "boss", RoleSite)
		other := mkUser(3, "other", RoleSite)
		db.Users = []User{boss, other}
		db.Settings["multi_user_enabled"] = "1"
		db.Sites = []Site{mkSite(11, 2, "bossweb"), mkSite(12, 3, "otherweb")}
		db.Certs = []SSLCert{{ID: 5, Domain: "otherweb.example.com", Status: "valid"}}

		rec, r := postAs(t, boss, "/api/ssl/5/renew", "id", "5")
		apiSSLRenew(rec, r)

		m := decodeJSONResp(t, rec)
		if m["code"] == float64(0) {
			t.Fatalf("越权：站点管理员能续别人域名的证书：%s", rec.Body.String())
		}
		if msg, _ := m["msg"].(string); !strings.Contains(msg, "不属于") {
			t.Fatalf("拒绝理由不像「不是你的域名」：%s", msg)
		}
	})
}

func TestSSLListHandlerHidesOtherDomains(t *testing.T) {
	withTestDB(t, func() {
		boss := mkUser(2, "boss", RoleSite)
		other := mkUser(3, "other", RoleSite)
		db.Users = []User{boss, other}
		db.Settings["multi_user_enabled"] = "1"
		db.Sites = []Site{mkSite(11, 2, "bossweb"), mkSite(12, 3, "otherweb")}
		db.Certs = []SSLCert{
			{ID: 5, Domain: "bossweb.example.com", Status: "valid"},
			{ID: 6, Domain: "otherweb.example.com", Status: "valid"},
		}

		r := reqAs(t, boss)
		r.URL.Path = "/api/ssl"
		rec := httptest.NewRecorder()
		apiSSLList(rec, r)

		body := rec.Body.String()
		if strings.Contains(body, "otherweb.example.com") {
			t.Fatalf("越权：站点管理员的证书列表里出现了别人的域名：%s", body)
		}
		if !strings.Contains(body, "bossweb.example.com") {
			t.Fatalf("自己的证书反而没列出来：%s", body)
		}
	})
}
