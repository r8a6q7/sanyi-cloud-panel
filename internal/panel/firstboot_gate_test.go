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

// 新装的机器有两个闸门同时关着：开工前那四句话没同意、初始密码还没改。
// 两道闸门以前谁也不让谁——同意页要求先改密，改密接口要求先同意——
// 浏览器打开就是「重定向次数过多」，人根本进不了面板。
// 这组用例把两条路都钉住：先同意、再改密，顺序不能反，也不能互相锁死。

func newBootCookie(t *testing.T, u User) *http.Cookie {
	t.Helper()
	sess := Session{UID: u.ID, Username: u.Username, Role: u.Role,
		Token: u.SessToken, Exp: time.Now().Add(time.Hour).Unix()}
	raw, _ := json.Marshal(sess)
	val := base64.RawURLEncoding.EncodeToString(raw) + "." + sign(raw)
	return &http.Cookie{Name: sessionCookie, Value: val}
}

func freshBootState() User {
	u := mkUser(1, "admin", RoleAdmin)
	u.SessToken = "tok-boot"
	u.AgreedAt = ""
	db.Users = []User{u}
	db.Settings["default_password_in_use"] = "1"
	return u
}

func doWithCookie(h http.Handler, method, path string, c *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(c)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestFirstBootAgreePageIsReachable(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			u := freshBootState()
			h := buildHandler()
			ck := newBootCookie(t, u)

			// 同意页本身必须能打开，不能因为是"初始密码"就被押去设置页
			w := doWithCookie(h, "GET", "/agree", ck)
			if w.Code != http.StatusOK {
				t.Fatalf("/agree 应当直接给页面（200），实际 %d，跳到 %q", w.Code, w.Header().Get("Location"))
			}

			// 设置页这时不该放行：还没同意，先同意再改密
			w = doWithCookie(h, "GET", "/settings", ck)
			if w.Code != http.StatusFound || w.Header().Get("Location") != "/agree" {
				t.Fatalf("未同意时 /settings 应押回 /agree，实际 %d → %q", w.Code, w.Header().Get("Location"))
			}

			// 仪表盘同理
			w = doWithCookie(h, "GET", "/dashboard", ck)
			if w.Code != http.StatusFound || w.Header().Get("Location") != "/agree" {
				t.Fatalf("未同意时 /dashboard 应押回 /agree，实际 %d → %q", w.Code, w.Header().Get("Location"))
			}
		})
	})
}

func TestFirstBootAgreeAPINotBlockedByInitialPassword(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			u := freshBootState()
			h := buildHandler()
			ck := newBootCookie(t, u)

			w := doWithCookie(h, "POST", "/api/agree", ck)
			if w.Code != http.StatusOK {
				t.Fatalf("/api/agree 在初始密码没改时也该放行（200），实际 %d，body=%s",
					w.Code, strings.TrimSpace(w.Body.String()))
			}
			if got := db.userByID(u.ID).AgreedAt; got == "" {
				t.Fatalf("同意了却没记下时间")
			}

			// 同意之后，闸门该换成"先改密码"
			w = doWithCookie(h, "GET", "/dashboard", ck)
			if w.Code != http.StatusFound || w.Header().Get("Location") != "/settings?force=1" {
				t.Fatalf("同意后仍用初始密码，应押到设置页改密，实际 %d → %q", w.Code, w.Header().Get("Location"))
			}

			// 改密接口这时必须能调，否则就是另一头锁死
			w = doWithCookie(h, "POST", "/api/settings/password", ck)
			if w.Code == http.StatusForbidden {
				t.Fatalf("已同意后 /api/settings/password 不该被 403 挡住，body=%s", strings.TrimSpace(w.Body.String()))
			}

			// 还没同意时，改密也不该是 403，而应提示先同意（有明确去处，不是死锁）
			db.Users[0].AgreedAt = ""
			w = doWithCookie(h, "POST", "/api/settings/password", ck)
			if w.Code != http.StatusForbidden {
				t.Fatalf("未同意时改密应被拦住并提示去同意，实际 %d", w.Code)
			}
			if !strings.Contains(w.Body.String(), "同意") {
				t.Fatalf("未同意时改密的提示应指向同意页，实际：%s", strings.TrimSpace(w.Body.String()))
			}
		})
	})
}

func TestFirstBootClearsAfterBothGates(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			u := freshBootState()
			u.AgreedAt = "2026-12-18 10:00:00"
			db.Users = []User{u}
			db.Settings["default_password_in_use"] = "0"

			h := buildHandler()
			ck := newBootCookie(t, u)
			w := doWithCookie(h, "GET", "/dashboard", ck)
			if w.Code != http.StatusOK {
				t.Fatalf("两道闸门都过了还进不去仪表盘，实际 %d → %q", w.Code, w.Header().Get("Location"))
			}
		})
	})
}
