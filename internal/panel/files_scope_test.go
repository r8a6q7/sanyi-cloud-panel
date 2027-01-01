// 站点管理员用文件管理：边界必须收在“自己那个站”里。
//
// 这一层最容易出的事故是路径逃逸：接口本身没写错，但某一条少传了 base、
// 或者绝对路径/软链绕过校验，对方就能翻别人家的站、甚至读 /etc。
// 所以这里不测“功能好不好用”（另有用例），只盯边界：
//   - 该看的看得见，且不暴露服务器绝对路径；
//   - 上跳一级、绝对路径、点别人的站，一律拒绝；
//   - 单站令牌同样只能碰自己那个站；
//   - 客户（只读身份）连页面和接口都进不来。
package panel

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scopeEnv 造两台站：a 归站点管理员（uid=2），b 没分配；另加一个客户（uid=9）。
func scopeEnv(t *testing.T) (web string, a, b Site) {
	t.Helper()
	oldRoot := NginxWebRoot
	web = t.TempDir()
	NginxWebRoot = web
	t.Cleanup(func() { NginxWebRoot = oldRoot })

	a = mkSite(1, 2, "a")
	b = mkSite(2, 0, "b")
	a.RootPath = filepath.Join(web, "a")
	b.RootPath = filepath.Join(web, "b")
	db.Sites = []Site{a, b}
	for _, s := range db.Sites {
		if err := os.MkdirAll(s.RootPath, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(a.RootPath, "a-only.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.RootPath, "b-only.txt"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	return web, a, b
}

type filesListResp struct {
	Code int `json:"code"`
	Data struct {
		Base     string `json:"base"`
		Locked   bool   `json:"locked"`
		SiteID   int    `json:"site_id"`
		SiteName string `json:"site_name"`
		Choices  []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"choices"`
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	} `json:"data"`
}

func listAs(t *testing.T, u User, target string) filesListResp {
	t.Helper()
	r := reqAs(t, u)
	r.URL, _ = r.URL.Parse(target)
	w := httptest.NewRecorder()
	apiFilesList(w, r)
	var out filesListResp
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON：%s", w.Body.String())
	}
	return out
}

// 站点管理员：只看到自己站里的东西，不给整个网站根目录，也不给绝对路径。
func TestFilesScopeSiteAdminSeesOwnSiteOnly(t *testing.T) {
	withTestDB(t, func() {
		_, a, _ := scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		got := listAs(t, site, "/api/files?path=")
		if got.Code != 0 {
			t.Fatalf("站点管理员该能进文件页，实际 code=%d", got.Code)
		}
		if !got.Data.Locked || got.Data.SiteID != a.ID || got.Data.SiteName != "a" {
			t.Fatalf("范围该锁在 a 站，实际 locked=%v site=%d %q", got.Data.Locked, got.Data.SiteID, got.Data.SiteName)
		}
		if got.Data.Base != "" {
			t.Fatalf("站点管理员不该拿到服务器绝对路径，实际 %q", got.Data.Base)
		}
		if len(got.Data.Entries) != 1 || got.Data.Entries[0].Name != "a-only.txt" {
			t.Fatalf("该只看到自己站里的一个文件，实际 %+v", got.Data.Entries)
		}
		if len(got.Data.Choices) != 1 || got.Data.Choices[0].ID != a.ID {
			t.Fatalf("下拉里该只有自己那一个站，实际 %+v", got.Data.Choices)
		}
	})
}

// 上跳、绝对路径、点别人的站：全要拒；自己站的绝对路径要给认。
func TestFilesScopeSiteAdminCannotEscape(t *testing.T) {
	withTestDB(t, func() {
		_, a, b := scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		cases := []struct{ name, target string }{
			{"上跳一级", "/api/files?path=.."},
			{"上跳到别人站", "/api/files?path=../b"},
			{"别人站的绝对路径", "/api/files?path=" + b.RootPath},
			{"系统目录绝对路径", "/api/files?path=/etc"},
			{"点别人的站号", "/api/files?path=&site=2"},
			{"点一个不存在的站号", "/api/files?path=&site=99"},
		}
		for _, c := range cases {
			if got := listAs(t, site, c.target); got.Code == 0 {
				t.Fatalf("%s 应该被拒，实际放过了：%+v", c.name, got.Data)
			}
		}
		// 自己站的绝对路径认：有人习惯把路径复制粘进来
		if got := listAs(t, site, "/api/files?path="+a.RootPath); got.Code != 0 {
			t.Fatalf("自己站的绝对路径该认，实际 code=%d", got.Code)
		}
	})
}

// 客户是只读身份：文件接口 403，文件页跳回他自己的站点列表。
func TestFilesScopeClientIsRefused(t *testing.T) {
	withTestDB(t, func() {
		scopeEnv(t)
		cli := mkUser(9, "client9", RoleClient)
		db.Users = []User{cli}
		// 多人使用开着，这类账号才有会话；关着时他们连登录都不成立（那是另一回事）
		db.Settings["multi_user_enabled"] = "1"

		ran := false
		gate := filesGate(func(w http.ResponseWriter, r *http.Request) { ran = true })
		w := httptest.NewRecorder()
		// 接口层：真实链路里会话是 apiAuth 塞进上下文的，这里直接塞（闸门只认上下文）
		gate(w, withSession(httptest.NewRequest("POST", "/api/files/delete", nil),
			&Session{UID: cli.ID, Username: cli.Username, Role: cli.Role}))
		if ran {
			t.Fatal("客户不该走到文件接口里")
		}
		if w.Code != http.StatusForbidden {
			t.Fatalf("客户调文件接口该 403，实际 %d", w.Code)
		}

		pageRan := false
		page := pageAuthFiles(func(w http.ResponseWriter, r *http.Request) { pageRan = true })
		w2 := httptest.NewRecorder()
		page(w2, reqAs(t, cli))
		if pageRan {
			t.Fatal("客户不该打开文件管理页")
		}
		if loc := w2.Header().Get("Location"); loc != "/client/sites" {
			t.Fatalf("客户该被送回 /client/sites，实际 %q", loc)
		}
	})
}

// 单站令牌：范围只能是它绑定的那个站，哪怕请求里点别的站号。
func TestFilesScopeSingleSiteTokenLocked(t *testing.T) {
	withTestDB(t, func() {
		_, a, b := scopeEnv(t)
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		tok := &APIToken{ID: 1, SiteID: b.ID, Name: "只给b"}
		r := withAPIToken(reqAs(t, admin), tok)
		r.URL, _ = r.URL.Parse("/api/files?path=&site=" + itoa(a.ID))

		sc, err := filesScopeOf(r)
		if err != nil {
			t.Fatalf("单站令牌该算出范围：%v", err)
		}
		if !sc.Locked || sc.SiteID != b.ID {
			t.Fatalf("单站令牌该锁在 b 站，实际 locked=%v site=%d", sc.Locked, sc.SiteID)
		}
		if sc.Base != b.RootPath {
			t.Fatalf("单站令牌的根该是 b 站目录，实际 %q", sc.Base)
		}
	})
}

// 管理员：整个网站根目录，不受限。
func TestFilesScopeAdminIsWholeWebroot(t *testing.T) {
	withTestDB(t, func() {
		web, _, _ := scopeEnv(t)
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}

		sc, err := filesScopeOf(reqAs(t, admin))
		if err != nil {
			t.Fatalf("管理员该拿到范围：%v", err)
		}
		if sc.Locked || sc.Base != web {
			t.Fatalf("管理员该看整个网站根目录，实际 locked=%v base=%q", sc.Locked, sc.Base)
		}
	})
}

// 站点管理员一个站都没分到：给一句人话，不是 500。
func TestFilesScopeSiteAdminWithoutSite(t *testing.T) {
	withTestDB(t, func() {
		scopeEnv(t)
		site := mkUser(3, "site3", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		got := listAs(t, site, "/api/files?path=")
		if got.Code == 0 {
			t.Fatal("没分配站点的人不该看到整台机器的文件")
		}
	})
}

// 写操作同样要收边界：拿“删”和“写”这两条最狠的试。
func TestFilesScopeWritesCannotEscape(t *testing.T) {
	withTestDB(t, func() {
		_, a, b := scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		post := func(h http.HandlerFunc, body, target string) string {
			r := withSession(httptest.NewRequest("POST", target, strings.NewReader(body)),
				&Session{UID: site.ID, Username: site.Username, Role: site.Role})
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h(w, r)
			return w.Body.String()
		}

		// 删别人站的文件：拒，且文件必须还在
		out := post(apiFilesDelete, `{"path":"../b/b-only.txt"}`, "/api/files/delete")
		if !strings.Contains(out, `"code":1`) {
			t.Fatalf("删别人站的该拒，实际 %s", out)
		}
		if _, err := os.Stat(filepath.Join(b.RootPath, "b-only.txt")); err != nil {
			t.Fatal("别人站的文件被删掉了，边界漏了")
		}

		// 写系统文件：拒
		out = post(apiFilesWrite, `{"path":"/etc/sanyi-test-should-not-exist","content":"x"}`, "/api/files/write")
		if !strings.Contains(out, `"code":1`) {
			t.Fatalf("往 /etc 写该拒，实际 %s", out)
		}

		// 正常改自己站里的文件：要成
		out = post(apiFilesWrite, `{"path":"a-only.txt","content":"A2"}`, "/api/files/write")
		if !strings.Contains(out, `"code":0`) {
			t.Fatalf("改自己站的文件该成，实际 %s", out)
		}
		if got, _ := os.ReadFile(filepath.Join(a.RootPath, "a-only.txt")); string(got) != "A2" {
			t.Fatalf("自己站的文件没写进去，实际 %q", got)
		}
	})
}

// 站点管理员传文件：请求体是 multipart，绝不能先被 FormValue 解析一遍。
//
// 这一条是真机上抓出来的：filesSiteParam 原先在查不到 ?site= 时回退去读
// r.FormValue("site")，而 FormValue 会把整个 multipart 请求体吃掉，
// 之后本接口的 MultipartReader 直接报 "called twice"，
// 站点管理员看到的是「没收到文件内容（浏览器可能太旧）」——人被这句话带偏，
// 以为是浏览器的问题，其实是面板自己把请求体读干了。
func TestSiteAdminMultipartUploadNotEatenByFormValue(t *testing.T) {
	withTestDB(t, func() {
		web, a, _ := scopeEnv(t)
		_ = a.ID
		boss := mkUser(2, "boss", RoleSite)
		db.Users = []User{mkUser(1, "admin", RoleAdmin), boss}
		db.Settings["multi_user_enabled"] = "1"

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		if err := mw.WriteField("path", ""); err != nil {
			t.Fatal(err)
		}
		if err := mw.WriteField("rels", "index.html"); err != nil {
			t.Fatal(err)
		}
		fw, err := mw.CreateFormFile("file", "index.html")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(fw, "<h1>自己站</h1>"); err != nil {
			t.Fatal(err)
		}
		_ = mw.Close()

		// 故意不带 ?site=（外部调 API 的人常常不带）：只有一个站的站点管理员
		// 应当能直接传，靠的就是"别把请求体读掉"。
		req := httptest.NewRequest("POST", "/api/files/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req = withSession(req, &Session{UID: boss.ID, Username: boss.Username, Role: RoleSite})
		w := httptest.NewRecorder()
		apiFilesUpload(w, req)

		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("回话不是 JSON：%s", w.Body.String())
		}
		if resp.Code != 0 {
			t.Fatalf("站点管理员传自己站的文件被拒了：%s", resp.Msg)
		}
		if b, err := os.ReadFile(filepath.Join(web, "a", "index.html")); err != nil || !strings.Contains(string(b), "自己站") {
			t.Fatalf("文件没落到自己站里：%v %q", err, string(b))
		}
	})
}
