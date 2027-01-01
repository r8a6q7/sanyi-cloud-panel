package panel

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// 公告：日期窗口算错，就会「设了不显示」或者「过期了还挂着」，
// 用户会以为面板坏了。这里把边界一个个钉住。

func day(s string) time.Time {
	t, _ := time.Parse(dateLayout, s)
	return t
}

func TestNoticeWindow(t *testing.T) {
	base := Announcement{ID: 1, Content: "机房今晚维护", Enabled: true}

	cases := []struct {
		name  string
		n     Announcement
		today string
		want  bool
	}{
		{"没填日期=一直显示", base, "2026-12-17", true},
		{"关掉的不管日期都不显示", Announcement{Enabled: false, Content: "x"}, "2026-12-17", false},
		{"开始日期还没到", Announcement{Enabled: true, Content: "x", StartsAt: "2026-12-20"}, "2026-12-19", false},
		{"开始日期当天要显示", Announcement{Enabled: true, Content: "x", StartsAt: "2026-12-20"}, "2026-12-20", true},
		{"结束日期当天还要显示", Announcement{Enabled: true, Content: "x", EndsAt: "2026-12-20"}, "2026-12-20", true},
		{"结束日期过了就不显示", Announcement{Enabled: true, Content: "x", EndsAt: "2026-12-20"}, "2026-12-21", false},
		{"区间中间", Announcement{Enabled: true, Content: "x", StartsAt: "2026-12-01", EndsAt: "2026-12-31"}, "2026-12-17", true},
	}
	for _, c := range cases {
		if got := noticeInWindow(c.n, day(c.today)); got != c.want {
			t.Errorf("%s：得到 %v，应该是 %v", c.name, got, c.want)
		}
	}
}

func TestAddNoticeValidation(t *testing.T) {
	withTestDB(t, func() {
		if _, err := addNotice("   ", "", ""); err == nil {
			t.Fatal("空内容也发出去了，客户会看到一条空横幅")
		}
		if _, err := addNotice(strings.Repeat("字", maxNoticeLen+1), "", ""); err == nil {
			t.Fatal("超过 500 字没拦住，横幅放不下")
		}
		if _, err := addNotice("维护", "2026/12/20", ""); err == nil {
			t.Fatal("斜杠日期没拦住，后面按日期比较会算错")
		}
		if _, err := addNotice("维护", "2026-12-20", "2026-12-01"); err == nil {
			t.Fatal("结束早于开始没拦住，这条永远显示不出来")
		}

		n, err := addNotice("  机房今晚维护，20 点断十分钟  ", "", "")
		if err != nil {
			t.Fatalf("正常公告发不出去：%v", err)
		}
		if n.Content != "机房今晚维护，20 点断十分钟" {
			t.Fatalf("首尾空格没去掉：%q", n.Content)
		}
		if !n.Enabled || n.ID == 0 {
			t.Fatal("新公告应该是默认打开、有编号的")
		}
		// 返回的必须真在台账里：写回指针写错了，接口回写就会丢
		if len(db.Notices) != 1 || db.Notices[0].ID != n.ID {
			t.Fatal("返回的公告不在台账里，后面开关会找不到")
		}
	})
}

func TestActiveNoticesFilterAndOrder(t *testing.T) {
	withTestDB(t, func() {
		db.Notices = []Announcement{
			{ID: 1, Content: "旧的有效", Enabled: true},
			{ID: 2, Content: "关掉的", Enabled: false},
			{ID: 3, Content: "已经过期", Enabled: true, EndsAt: "2026-12-01"},
			{ID: 4, Content: "新的有效", Enabled: true, StartsAt: "2026-12-17"},
		}
		got := activeNotices(day("2026-12-17"))
		if len(got) != 2 {
			t.Fatalf("应该只剩 2 条有效的，实际 %d 条", len(got))
		}
		if got[0].ID != 4 || got[1].ID != 1 {
			t.Fatalf("顺序不对：新发的要排前面，实际 %d,%d", got[0].ID, got[1].ID)
		}
	})
}

func TestNoticeToggleAndDelete(t *testing.T) {
	withTestDB(t, func() {
		n, _ := addNotice("维护", "", "")
		if err := setNoticeEnabled(n.ID, false); err != nil {
			t.Fatalf("关不掉：%v", err)
		}
		if db.Notices[0].Enabled {
			t.Fatal("关了但台账里还是打开状态")
		}
		if err := setNoticeEnabled(999, true); err == nil {
			t.Fatal("不存在的编号应该报错，不能装成功")
		}
		if err := deleteNotice(n.ID); err != nil {
			t.Fatalf("删不掉：%v", err)
		}
		if len(db.Notices) != 0 {
			t.Fatal("删了但还在台账里")
		}
		if err := deleteNotice(n.ID); err == nil {
			t.Fatal("删两次应该报『没有这条公告』")
		}
	})
}

// 公告存不住就是个假功能：重启一次就没了。
func TestNoticesSurviveRestart(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Users = []User{mkUser(1, "admin", RoleAdmin)}
			if _, err := addNotice("重启也得在", "2026-12-17", "2026-12-31"); err != nil {
				t.Fatalf("发不出去：%v", err)
			}
			db.save()

			raw, err := os.ReadFile(DBPath)
			if err != nil {
				t.Fatalf("数据文件没落盘：%v", err)
			}
			if !strings.Contains(string(raw), "重启也得在") {
				t.Fatal("数据文件里没有这条公告，重启就丢了")
			}
		})
	})
}

// 开工前四句话：拦一次、同意完不再拦。

func TestNeedsTerms(t *testing.T) {
	if needsTerms(nil) {
		t.Fatal("没登录的人不该被拦在这，会把人挡在登录页外面")
	}
	if needsTerms(&User{ID: 0, Username: "api:x", Role: RoleAdmin}) {
		t.Fatal("API 令牌没有台账账号，没地方记同意，不该拦")
	}
	if !needsTerms(&User{ID: 3, Username: "a", AgreedAt: ""}) {
		t.Fatal("没同意过的老账号升级上来，应该拦一次")
	}
	if needsTerms(&User{ID: 3, Username: "a", AgreedAt: "2026-12-17 10:00:00"}) {
		t.Fatal("同意过了还拦，每次登录都看一遍谁都烦")
	}
}

func TestAgreeSavesAndStopsBlocking(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			admin := mkUser(1, "admin", RoleAdmin)
			db.Users = []User{admin}

			// 没同意：访问后台被押到同意页
			w := httptest.NewRecorder()
			pageAuth(handleDashboard)(w, reqAs(t, admin))
			if w.Code != http.StatusFound || w.Header().Get("Location") != "/agree" {
				t.Fatalf("没同意却能进后台：%d %q", w.Code, w.Header().Get("Location"))
			}

			// 点同意
			r := reqAs(t, admin)
			r.Method = "POST"
			r.URL.Path = "/api/agree"
			w2 := httptest.NewRecorder()
			apiAuth(anyRole(apiTermsAgree))(w2, r)
			if w2.Code != 200 {
				t.Fatalf("点同意返回 %d：%s", w2.Code, w2.Body.String())
			}
			if db.Users[0].AgreedAt == "" {
				t.Fatal("同意时间没记上，下次登录还得再点一遍")
			}
			if raw, _ := os.ReadFile(DBPath); !strings.Contains(string(raw), db.Users[0].AgreedAt) {
				t.Fatal("同意时间没落盘，重启又要人再同意一次")
			}

			// 同意后不再被押走
			w3 := httptest.NewRecorder()
			pageAuth(handleDashboard)(w3, reqAs(t, db.Users[0]))
			if w3.Code == http.StatusFound && w3.Header().Get("Location") == "/agree" {
				t.Fatal("已经同意了还被押到同意页")
			}
		})
	})
}

// 客户没同意的时候，客户后台的闸门和同意页不能互相踢，否则浏览器报重定向次数过多。
func TestClientCanReachAgreeWithoutLoop(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			cli := mkUser(4, "cli2", RoleClient)
			db.Users = []User{cli}
			db.Settings["multi_user_enabled"] = "1"

			w := httptest.NewRecorder()
			r := reqAs(t, cli)
			r.URL.Path = "/agree"
			pageAuth(handleAgree)(w, r)
			if w.Code != 200 {
				t.Fatalf("客户打不开同意页：%d → %q", w.Code, w.Header().Get("Location"))
			}
			if !strings.Contains(w.Body.String(), "本软件免费提供") {
				t.Fatal("同意页上没有那四条，用户不知道自己在同意什么")
			}
		})
	})
}

func TestAgreePageRedirectsWhenAlreadyAgreed(t *testing.T) {
	withTestDB(t, func() {
		cli := mkUser(4, "cli2", RoleClient)
		cli.AgreedAt = "2026-12-17 10:00:00"
		db.Users = []User{cli}
		db.Settings["multi_user_enabled"] = "1"

		w := httptest.NewRecorder()
		pageAuth(handleAgree)(w, reqAs(t, cli))
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/client/sites" {
			t.Fatalf("同意过了还停在同意页：%d %q", w.Code, w.Header().Get("Location"))
		}
	})
}

// 没点同意就直接调接口，等于绕开条款，必须挡住；同意这一个是例外。
func TestAPIBlockedBeforeAgree(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			admin := mkUser(1, "admin", RoleAdmin)
			db.Users = []User{admin}

			r := reqAs(t, admin)
			r.Method = "POST"
			w := httptest.NewRecorder()
			apiAuth(adminOnly(apiNoticesCreate))(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("没同意却能调接口：%d %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "四句话") {
				t.Fatalf("拦了但没告诉人去哪儿点同意：%s", w.Body.String())
			}
			if len(db.Notices) != 0 {
				t.Fatal("被拦下的请求却真把公告写进去了")
			}

			w2 := httptest.NewRecorder()
			r2 := reqAs(t, admin)
			r2.Method = "POST"
			r2.URL.Path = "/api/agree"
			apiAuth(anyRole(apiTermsAgree))(w2, r2)
			if w2.Code != 200 {
				t.Fatalf("同意接口自己被拦了：%d %s", w2.Code, w2.Body.String())
			}
		})
	})
}
