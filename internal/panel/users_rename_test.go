package panel

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// putUser 走一遍改账号接口。返回响应体，方便断言文案。
func putUser(t *testing.T, actor User, id int, body string) string {
	t.Helper()
	r := httptest.NewRequest("PUT", "/api/users/"+itoa(id), strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", itoa(id))
	r.AddCookie(reqAs(t, actor).Cookies()[0])
	w := httptest.NewRecorder()
	apiUsersUpdate(w, r)
	return w.Body.String()
}

// 改登录用户名：这条以前压根没有入口，用户想换掉 admin 只能改库。
func TestRenameUserOK(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Settings["multi_user_enabled"] = "1"

		out := putUser(t, admin, 2, `{"username":"laowang"}`)
		if !strings.Contains(out, `"code":0`) {
			t.Fatalf("改名应该成功，实际：%s", out)
		}
		if db.findUser("laowang") == nil {
			t.Fatal("台账里没有新名字")
		}
		if db.findUser("helper") != nil {
			t.Fatal("台账里旧名字还在，等于一个号两个名")
		}
		if !strings.Contains(out, "换成了 laowang") {
			t.Fatalf("提示里应该说清换成了什么，实际：%s", out)
		}
	})
}

// 重名要拦住。大小写不同也算重名——登录是精确比较，admin 和 Admin 会变成
// 两个号，人眼根本分不清。
func TestRenameUserRejectsDuplicate(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Settings["multi_user_enabled"] = "1"

		if out := putUser(t, admin, 2, `{"username":"admin"}`); !strings.Contains(out, "已经有人用了") {
			t.Fatalf("同名应被拦，实际：%s", out)
		}
		if out := putUser(t, admin, 2, `{"username":"ADMIN"}`); !strings.Contains(out, "已经有人用了") {
			t.Fatalf("大小写不同也算重名，应被拦，实际：%s", out)
		}
		if db.findUser("helper") == nil {
			t.Fatal("被拦之后原名字不该动")
		}
	})
}

// 格式跟新建账号一套：字母数字下划线 3-32 位。
func TestRenameUserRejectsBadName(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Settings["multi_user_enabled"] = "1"

		for _, bad := range []string{"张三", "ab", "has space", "a.b"} {
			out := putUser(t, admin, 2, `{"username":"`+bad+`"}`)
			if !strings.Contains(out, "用户名只能用") {
				t.Fatalf("%q 应被拒，实际：%s", bad, out)
			}
		}
	})
}

// 改自己：同一个请求里 target 和当前用户是同一个对象。改名之后
// 1) 会话里的名字下一次请求会从台账刷新成新名（readSession 做的事）；
// 2) 操作日志记的得是"旧名 → 新名"，不然事后查不出是谁改的。
func TestRenameSelfKeepsSession(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"

		out := putUser(t, admin, 1, `{"username":"wangqiang"}`)
		if !strings.Contains(out, `"code":0`) {
			t.Fatalf("改自己的名字应成功，实际：%s", out)
		}

		// 会话还认这个人（UID 查台账，名字不是凭据）
		r := reqAs(t, admin)
		s := readSession(r)
		if s == nil || s.UID != 1 {
			t.Fatal("改完名字，原来的登录态不该失效")
		}
		if s.Username != "wangqiang" {
			t.Fatalf("会话里的名字应从台账刷新成新名，实际 %q", s.Username)
		}

		// 日志要留下"admin → wangqiang"，用旧名当操作人
		var found bool
		for _, l := range db.Ops {
			if strings.Contains(l.Action, "改登录用户名") && strings.Contains(l.Detail, "admin → wangqiang") {
				if l.Username != "admin" {
					t.Fatalf("操作人应记旧名 admin，实际 %q", l.Username)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("没找到改名日志：%+v", db.Ops)
		}
	})
}

// 名字没变就不算改名：照常保存，不能报错也不能多写一条日志。
func TestRenameUserSameNameIsNoop(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		helper := mkUser(2, "helper", RoleSite)
		db.Users = []User{admin, helper}
		db.Settings["multi_user_enabled"] = "1"

		out := putUser(t, admin, 2, `{"username":"helper"}`)
		if !strings.Contains(out, `"code":0`) {
			t.Fatalf("名字没变不该报错，实际：%s", out)
		}
		for _, l := range db.Ops {
			if strings.Contains(l.Action, "改登录用户名") {
				t.Fatal("名字没变却记了一条改名日志")
			}
		}
	})
}
