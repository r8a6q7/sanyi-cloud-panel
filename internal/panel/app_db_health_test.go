package panel

// 应用连库、应用体检。这两块都是「面板得替用户把话说清」的地方：
// 库参数不该让人手抄，程序坏了不该显示绿灯。

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------- 连库 ----------

func withTestStore(t *testing.T) {
	t.Helper()
	oldDB := db
	oldWeb := NginxWebRoot
	dir := t.TempDir()
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	NginxWebRoot = filepath.Join(dir, "wwwroot")
	t.Cleanup(func() { db = oldDB; NginxWebRoot = oldWeb })
}

// 挑库：空不报错、不存在的库必须拦住、存在的放行
func TestAppDbPick(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "p"}}

	if name, why := appDbPick(""); name != "" || why != "" {
		t.Fatalf("没挑库不该报错，实际 %q / %q", name, why)
	}
	if name, why := appDbPick("  orderdb  "); name != "orderdb" || why != "" {
		t.Fatalf("挑了个存在的库该通过，实际 %q / %q", name, why)
	}
	name, why := appDbPick("nope")
	if name != "" || why == "" {
		t.Fatalf("挑了个不存在的库必须拦住，实际 %q / %q", name, why)
	}
	if !strings.Contains(why, "nope") || !strings.Contains(why, "数据库") {
		t.Fatalf("提示要说清是哪个库、该去哪儿建：%q", why)
	}
}

// 参数文件：六项都在、权限 600、放在程序目录里
func TestWriteAppEnv(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "S3cret-pw"}}
	a := App{ID: 1, Name: "order", Db: "orderdb", Run: appSvcRunManual}

	p, err := writeAppEnv(a)
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(NginxWebRoot, "order", appDbEnvFile) {
		t.Fatalf("参数文件该放在程序目录里，实际 %s", p)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("文件里有数据库密码，权限必须是 600，实际 %o", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(p)
	body := string(raw)
	for _, want := range []string{
		"DB_HOST=127.0.0.1", "DB_PORT=3306", "DB_NAME=orderdb",
		"DB_USER=sanyi_orderdb", "DB_PASS=S3cret-pw",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("文件里少了 %s：\n%s", want, body)
		}
	}
}

// 外部库：地址按人家那台机器拼，不能写成本机
func TestWriteAppEnvExternal(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "clouddb", Account: "u", Password: "p", Host: "10.0.0.9", Port: 3307, External: true}}
	a := App{ID: 1, Name: "shop", Db: "clouddb"}
	p, err := writeAppEnv(a)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), "DB_HOST=10.0.0.9") || !strings.Contains(string(raw), "DB_PORT=3307") {
		t.Fatalf("外部库的地址写错了：\n%s", raw)
	}
}

// 页面拿到的连接参数里不许有密码
func TestAppDbPayloadHasNoPassword(t *testing.T) {
	withTestStore(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "S3cret-pw"}}
	a := App{ID: 1, Name: "order", Db: "orderdb"}
	if _, err := writeAppEnv(a); err != nil {
		t.Fatal(err)
	}
	pay := appDbPayload(a)
	for k, v := range pay {
		if s, ok := v.(string); ok && strings.Contains(s, "S3cret-pw") {
			t.Fatalf("密码从 %s 这个字段漏出去了", k)
		}
	}
	if pay["file_exists"] != true {
		t.Fatalf("文件明明写了，页面该看到 file_exists=true")
	}
	if pay["user"] != "sanyi_orderdb" {
		t.Fatalf("账号该带出来，实际 %v", pay["user"])
	}
}

// 库的记录没了：写参数要报错，不能悄悄写个空文件
func TestWriteAppEnvMissingDb(t *testing.T) {
	withTestStore(t)
	a := App{ID: 1, Name: "order", Db: "gone"}
	if _, err := writeAppEnv(a); err == nil {
		t.Fatal("库的记录不在，应该报错")
	}
	if _, err := os.Stat(filepath.Join(NginxWebRoot, "order", appDbEnvFile)); err == nil {
		t.Fatal("报错了就不该留下文件")
	}
}

// ---------- 端口预检 ----------

func TestAppPortInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if !appPortInUse(addr) {
		t.Fatalf("端口正被听着，该判占用")
	}
	_ = l.Close()
	// 关掉之后可能还有 TIME_WAIT，重试一小会儿
	for i := 0; i < 20; i++ {
		if !appPortInUse(addr) {
			return
		}
	}
	t.Fatalf("端口已经关了，不该判占用：%s", addr)
}

// ---------- 体检 ----------

func appOnTarget(t *testing.T, ts *httptest.Server) App {
	t.Helper()
	addr := strings.TrimPrefix(ts.URL, "http://")
	return App{ID: 1, Name: "order", Domain: "order.example.com", Target: addr, Path: "/"}
}

// 后端一直 500：这是最坑的一种，必须判红
func TestHealthAppAnswer500(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", 500)
	}))
	defer ts.Close()
	it := healthAppAnswer(appOnTarget(t, ts))
	if it.Status != healthBad {
		t.Fatalf("500 必须判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
	if !strings.Contains(it.Detail, "500") {
		t.Fatalf("要说清是 500：%s", it.Detail)
	}
}

// 200 / 404：一个健康、一个只是没这个页面，都不许判红
func TestHealthAppAnswerOKAndNotFound(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hi"))
	}))
	defer ok.Close()
	if it := healthAppAnswer(appOnTarget(t, ok)); it.Status != healthOK {
		t.Fatalf("200 该判 ok，实际 %s（%s）", it.Status, it.Detail)
	}

	nf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer nf.Close()
	if it := healthAppAnswer(appOnTarget(t, nf)); it.Status != healthWarn {
		t.Fatalf("404 该判 warn（可能只是没这个路径），实际 %s", it.Status)
	}
}

// 端口没人听：判红，并说清访客会看到 502
func TestHealthAppAnswerDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	it := healthAppAnswer(App{ID: 1, Name: "order", Domain: "order.example.com", Target: addr})
	if it.Status != healthBad || !strings.Contains(it.Detail, "502") {
		t.Fatalf("端口不通该判 bad 并提 502，实际 %s（%s）", it.Status, it.Detail)
	}
}

// 端口通、但不是 HTTP：说清"被别的程序占了或者不是 HTTP 服务"，别叫人去查代码
func TestHealthAppAnswerNotHTTP(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			// 收到就关，HTTP 客户端会拿到空响应
			_ = c.Close()
		}
	}()
	it := healthAppAnswer(App{ID: 1, Name: "order", Domain: "order.example.com", Target: l.Addr().String()})
	if it.Status != healthBad {
		t.Fatalf("不回 HTTP 该判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
	if !strings.Contains(it.Detail, "占") && !strings.Contains(it.Detail, "HTTP") {
		t.Fatalf("要说清可能被占用、或者不是 HTTP 服务：%s", it.Detail)
	}
}

// 挂路径的应用探的是那个路径，探 / 会误判
func TestHealthAppAnswerUsesPath(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path
		if r.URL.Path != "/api" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer ts.Close()
	a := appOnTarget(t, ts)
	a.Path = "/api"
	if it := healthAppAnswer(a); it.Status != healthOK {
		t.Fatalf("挂 /api 的应用该探 /api，实际 %s（%s）", it.Status, it.Detail)
	}
	if got != "/api" {
		t.Fatalf("探错路径了：%s", got)
	}
}

// 没挂库的应用：库那一项不该冒红
func TestHealthAppDbNone(t *testing.T) {
	withTestStore(t)
	it := healthAppDb(App{ID: 1, Name: "order"})
	if it.Status != healthOK {
		t.Fatalf("没挂库该判 ok，实际 %s（%s）", it.Status, it.Detail)
	}
}

// 挂了库但台账里没了：红，并指到数据库页
func TestHealthAppDbMissingRecord(t *testing.T) {
	withTestStore(t)
	it := healthAppDb(App{ID: 1, Name: "order", Db: "gone"})
	if it.Status != healthBad || !strings.Contains(it.Detail, "gone") {
		t.Fatalf("库的记录不在该判 bad 并点名，实际 %s（%s）", it.Status, it.Detail)
	}
}

// ---------- 建/改/删这三处要跟库和端口接上 ----------

// 建应用时挑了库：参数文件当场写好、目录路径回给页面，页面不用再去猜
func TestAppCreateWithDb(t *testing.T) {
	appTestEnv(t)
	db.Dbs = []Database{{ID: 1, Name: "orderdb", Account: "sanyi_orderdb", Password: "pw"}}

	raw, _ := json.Marshal(map[string]any{
		"name": "order", "domain": "order.example.com", "target": "39001",
		"run": "manual", "db": "orderdb",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppCreate(w, req)

	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("该建成：%v", resp["msg"])
	}
	msg, _ := resp["msg"].(string)
	envPath := filepath.Join(NginxWebRoot, "order", appDbEnvFile)
	if !strings.Contains(msg, envPath) {
		t.Fatalf("消息里要给出参数文件在哪，实际：%s", msg)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("参数文件没落地：%v", err)
	}
	data, _ := resp["data"].(map[string]any)
	if data["db"] != "orderdb" {
		t.Fatalf("页面要能直接拿到挂了哪个库：%v", data["db"])
	}
	if data["dir"] != filepath.Join(NginxWebRoot, "order") {
		t.Fatalf("页面要能直接拿到程序目录：%v", data["dir"])
	}
}

// 库名不存在：建应用要当场拒，别建完了才发现没库
func TestAppCreateRejectsUnknownDb(t *testing.T) {
	appTestEnv(t)
	raw, _ := json.Marshal(map[string]any{"name": "order", "domain": "order.example.com", "target": "39002", "db": "nope"})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppCreate(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) == 0 {
		t.Fatal("挑了不存在的库该被拒")
	}
	if len(db.Apps) != 0 {
		t.Fatal("被拒了不该留下台账")
	}
}

// 端口被别的程序占着：照建，但消息要说清（自己跑=大概率绑不上）
func TestAppCreateWarnsPortBusy(t *testing.T) {
	appTestEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, portStr, _ := net.SplitHostPort(l.Addr().String())

	raw, _ := json.Marshal(map[string]any{"name": "busy", "domain": "busy.example.com", "target": portStr, "run": "manual"})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader(string(raw)))
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppCreate(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("端口被占不该拦着不让建：%v", resp["msg"])
	}
	if !strings.Contains(resp["msg"].(string), "已经有程序在听") {
		t.Fatalf("消息要提醒端口被占：%v", resp["msg"])
	}
}

// 删应用：消息必须告诉人程序文件还在哪，别让人以为被删掉了
func TestAppDeleteTellsDir(t *testing.T) {
	appTestEnv(t)
	db.Apps = append(db.Apps, App{ID: 1, Name: "order", Domain: "order.example.com", Path: "/",
		Target: "127.0.0.1:39003", Status: 1, Run: appSvcRunManual})

	req := httptest.NewRequest(http.MethodPost, "/api/apps/1/delete", nil)
	req.SetPathValue("id", "1")
	req = withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiAppDelete(w, req)

	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["code"].(float64) != 0 {
		t.Fatalf("该删成功：%v", resp["msg"])
	}
	if want := filepath.Join(NginxWebRoot, "order"); !strings.Contains(resp["msg"].(string), want) {
		t.Fatalf("消息要给程序目录 %s，实际：%v", want, resp["msg"])
	}
}
