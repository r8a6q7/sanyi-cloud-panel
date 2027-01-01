package panel

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 这里测的全是"会不会越权"这类事。功能跑通了但权限串了，比功能没做还糟。
func withTestDB(t *testing.T, fn func()) {
	t.Helper()
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()
	fn()
}

func mkUser(id int, name, role string) User {
	return User{ID: id, Username: name, Role: role, Status: 1,
		Password: hashPassword("Test-Pass-123"), SessToken: randomToken(), CreatedAt: now()}
}

func mkSite(id, owner int, name string) Site {
	return Site{ID: id, Name: name, Domain: name + ".example.com", OwnerID: owner, Status: 1}
}

// reqAs 造一个"已登录成某个用户"的请求，走的是真实签名流程。
func reqAs(t *testing.T, u User) *http.Request {
	t.Helper()
	sess := Session{UID: u.ID, Username: u.Username, Role: u.Role, Token: u.SessToken,
		Exp: time.Now().Add(time.Hour).Unix()}
	raw, _ := json.Marshal(sess)
	val := base64.RawURLEncoding.EncodeToString(raw) + "." + sign(raw)
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: val})
	return r
}

func TestSiteOwnershipIsolation(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		boss := mkUser(2, "boss", RoleSite)
		other := mkUser(3, "other", RoleSite)
		db.Users = []User{admin, boss, other}
		// 多人使用是关着的时候，站点管理员的会话本来就该被拒；
		// 这组测的是归属隔离，所以先打开开关
		db.Settings["multi_user_enabled"] = "1"
		db.Sites = []Site{
			mkSite(10, 0, "loose"),   // 未分配
			mkSite(11, 2, "bossweb"), // 归 boss
			mkSite(12, 3, "otherweb"),
		}

		// 管理员看得见全部
		if got := len(visibleSites(reqAs(t, admin))); got != 3 {
			t.Fatalf("管理员应看到 3 个站点，实际 %d", got)
		}

		// 站点管理员只看得见自己的，未分配的也不该露给他
		vis := visibleSites(reqAs(t, boss))
		if len(vis) != 1 || vis[0].Name != "bossweb" {
			t.Fatalf("站点管理员只应看到自己的站，实际 %+v", vis)
		}

		// 别人的站不能操作
		if canTouchSite(reqAs(t, boss), &db.Sites[2]) {
			t.Fatal("越权：站点管理员能操作别人的站")
		}
		// 未分配的站也不能碰
		if canTouchSite(reqAs(t, boss), &db.Sites[0]) {
			t.Fatal("越权：站点管理员能操作未分配的站")
		}
		// 自己的站能操作
		if !canTouchSite(reqAs(t, boss), &db.Sites[1]) {
			t.Fatal("自己的站反而不让操作")
		}
	})
}

// Cookie 里写的是旧身份时，必须以台账为准，不然降级后还能当管理员用满 12 小时。
func TestSessionRoleFollowsDatabase(t *testing.T) {
	withTestDB(t, func() {
		u := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{u}
		db.Settings["multi_user_enabled"] = "1"
		r := reqAs(t, u) // Cookie 里 role=admin

		// 台账里把他降成站点管理员
		db.Users[0].Role = RoleSite
		s := readSession(r)
		if s == nil {
			t.Fatal("降级不该导致会话直接失效")
		}
		if s.Role != RoleSite {
			t.Fatalf("身份应跟着台账走（site），实际拿到 %q", s.Role)
		}
		if isAdmin(r) {
			t.Fatal("降级后仍被判定为管理员，这是提权漏洞")
		}
	})
}

func TestDisabledUserSessionRejected(t *testing.T) {
	withTestDB(t, func() {
		u := mkUser(1, "helper", RoleSite)
		db.Users = []User{u}
		db.Settings["multi_user_enabled"] = "1"
		r := reqAs(t, u)
		if readSession(r) == nil {
			t.Fatal("正常账号不该被拒")
		}
		db.Users[0].Status = 0
		if readSession(r) != nil {
			t.Fatal("停用后旧会话仍然有效，等于没停用")
		}
	})
}

// 关掉多人使用 = 非管理员立刻登不上，但数据还在。
func TestMultiUserOffKicksSiteUsers(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}

		db.Settings["multi_user_enabled"] = "0"
		if readSession(reqAs(t, helper)) != nil {
			t.Fatal("关掉多人使用后，站点管理员不该还能登录")
		}
		if readSession(reqAs(t, admin)) == nil {
			t.Fatal("管理员必须始终能登录，否则自己把自己锁门外")
		}
		if len(db.Users) != 2 {
			t.Fatal("关掉开关不该删账号数据")
		}

		db.Settings["multi_user_enabled"] = "1"
		if readSession(reqAs(t, helper)) == nil {
			t.Fatal("重新打开后，原账号应该能直接登录")
		}
	})
}

// 最后一个管理员不能被降级、停用、删除，否则没人管得动面板。
func TestLastAdminGuard(t *testing.T) {
	withTestDB(t, func() {
		a := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{a}
		if activeAdmins(a.ID) != 0 {
			t.Fatal("除了自己之外没有别的管理员，应返回 0")
		}

		b := mkUser(2, "admin2", RoleAdmin)
		db.Users = append(db.Users, b)
		if activeAdmins(a.ID) != 1 {
			t.Fatal("应该数到 1 个别的管理员")
		}

		// 被停用的管理员不算数
		db.Users[1].Status = 0
		if activeAdmins(a.ID) != 0 {
			t.Fatal("停用的管理员不该算进可用人数")
		}
	})
}

func TestUserNameRule(t *testing.T) {
	ok := []string{"abc", "helper_01", "A1234567890123456789012345678901"}
	bad := []string{"ab", "张三", "a b", "user-name", "user@1", ""}
	for _, v := range ok {
		if !userNameRe.MatchString(v) {
			t.Errorf("应允许的用户名被拒: %q", v)
		}
	}
	for _, v := range bad {
		if userNameRe.MatchString(v) {
			t.Errorf("不该允许的用户名被放过: %q", v)
		}
	}
}

// 权限拒绝必须是 403，不能是 200 + body 里 code=1。
// 200 会让任何不看 body 的调用方把"无权"当"成功"。
func TestAdminOnlyReturns403(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Settings["multi_user_enabled"] = "1"

		reached := false
		h := adminOnly(func(w http.ResponseWriter, r *http.Request) { reached = true })

		// 站点管理员：拦下 + 403
		w := httptest.NewRecorder()
		h(w, reqAs(t, helper))
		if reached {
			t.Fatal("站点管理员被放进了管理员接口")
		}
		if w.Code != http.StatusForbidden {
			t.Fatalf("权限不足应返回 403，实际 %d", w.Code)
		}

		// 管理员：放行
		reached = false
		w2 := httptest.NewRecorder()
		h(w2, reqAs(t, admin))
		if !reached {
			t.Fatal("管理员被自己人拦住了")
		}
	})
}

// 未登录访问需要登录的接口，应 401 而不是 200。
func TestAnyRoleReturns401WhenAnonymous(t *testing.T) {
	withTestDB(t, func() {
		h := anyRole(func(w http.ResponseWriter, r *http.Request) {})
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("未登录应返回 401，实际 %d", w.Code)
		}
	})
}

// "0" 是合法值，不能被当成"没传"。这个坑踩过一次：
// 传 {"status":"0"} 想停用账号，结果被解析成"保持原值"，账号一直停不掉。
func TestZeroIsNotMissing(t *testing.T) {
	if got := intFromAny("0", 5); got != 0 {
		t.Fatalf("intFromAny(\"0\") 应返回 0，实际 %d", got)
	}
	if got := intFromAny("", 5); got != 5 {
		t.Fatalf("空串应返回默认值，实际 %d", got)
	}
	if got := intFromAny("12", 5); got != 12 {
		t.Fatalf("正常数字解析错，实际 %d", got)
	}

	// 真正走一遍停用接口：改完必须能从库里读回 0
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Settings["multi_user_enabled"] = "1"

		body := strings.NewReader(`{"status":"0"}`)
		r := httptest.NewRequest("PUT", "/api/users/2", body)
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "2")
		r.AddCookie(reqAs(t, admin).Cookies()[0])

		w := httptest.NewRecorder()
		apiUsersUpdate(w, r)
		if w.Code != 200 {
			t.Fatalf("停用请求失败: %s", w.Body.String())
		}
		if db.userByID(2).Status != 0 {
			t.Fatal("停用没写进库：0 被当成没填了")
		}
	})
}

// 站点改归属同理：owner_id 传 0 是"收回自己名下"，不能被忽略。
func TestSiteOwnerCanBeResetToZero(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Sites = []Site{mkSite(10, 2, "web1")}

		r := httptest.NewRequest("PUT", "/api/sites/10", strings.NewReader(`{"owner_id":"0"}`))
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("id", "10")
		r.AddCookie(reqAs(t, admin).Cookies()[0])
		// 直接调 handler 没有中间件，登录态得自己塞进 context，
		// 不然走到「记操作日志」那一步 sessionOf 是 nil，空指针。
		r = withAdminSession(r)
		apiSitesUpdate(httptest.NewRecorder(), r)
		if db.Sites[0].OwnerID != 0 {
			t.Fatalf("归属应改回 0，实际 %d", db.Sites[0].OwnerID)
		}
	})
}

// 页面渲染和接口必须用同一套过滤。
// 之前证书页是把全量 db.Certs 直接塞进模板的，接口过滤了、页面没过滤，
// 站点管理员一进「网站加密锁」就能看见别人所有域名——等于过滤形同虚设。
func TestSSLPageFiltersCertsByOwner(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		boss := mkUser(2, "boss", RoleSite)
		db.Users = []User{admin, boss}
		db.Settings["multi_user_enabled"] = "1"
		db.Sites = []Site{mkSite(10, 2, "bossweb"), mkSite(11, 0, "loose")}
		db.Certs = []SSLCert{
			{ID: 1, Domain: "bossweb.example.com", Status: "valid"},
			{ID: 2, Domain: "otherweb.example.com", Status: "valid"},
		}

		// 接口
		w := httptest.NewRecorder()
		apiSSLList(w, reqAs(t, boss))
		if strings.Contains(w.Body.String(), "otherweb") {
			t.Fatal("接口把别人的证书发出去了")
		}

		// 页面（服务端渲染，直接进 HTML）
		w2 := httptest.NewRecorder()
		handleSSL(w2, reqAs(t, boss))
		page := w2.Body.String()
		if strings.Contains(page, "otherweb.example.com") {
			t.Fatal("证书页把别人的域名渲染出来了")
		}
		if !strings.Contains(page, "bossweb.example.com") {
			t.Fatal("自己的证书应当看得见")
		}

		// 管理员照旧全看
		w3 := httptest.NewRecorder()
		apiSSLList(w3, reqAs(t, admin))
		if !strings.Contains(w3.Body.String(), "otherweb") {
			t.Fatal("管理员应当看到全部证书")
		}
	})
}

// 数据库台账里有库账号和密码，站点管理员一点都拿不到。
func TestSitesPageDoesNotLeakDatabases(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		boss := mkUser(2, "boss", RoleSite)
		db.Users = []User{admin, boss}
		db.Settings["multi_user_enabled"] = "1"
		db.Sites = []Site{mkSite(10, 2, "bossweb")}
		db.Dbs = []Database{{ID: 1, Name: "bossdb", Account: "bossdb_user", Password: "Leak-Me-123", SiteName: "bossweb"}}

		w := httptest.NewRecorder()
		handleSites(w, reqAs(t, boss))
		if strings.Contains(w.Body.String(), "Leak-Me-123") {
			t.Fatal("数据库密码漏进站点管理员的页面了")
		}
	})
}
