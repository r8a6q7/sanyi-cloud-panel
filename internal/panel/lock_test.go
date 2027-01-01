package panel

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ===== 原 lock_bound_test.go =====
// suppressLockDump 把"抓堆栈"的闸门先踩到当下：除了专门验证据的那条，
// 其它测试不要每次超时都往测试输出里甩 512KB 堆栈。
func suppressLockDump() {
	dumpGuard.Store(time.Now().UnixNano())
}

// withLockWait 临时改短等锁上限，出错也不忘还原（不然别的测试跟着遭殃）。
func withLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := storeLockWait
	storeLockWait = d
	t.Cleanup(func() { storeLockWait = old })
}

// 写锁被占着：写请求必须在上限到点后回 503，不能挂住。
func TestWriteRequestTurnsBusyInsteadOfHanging(t *testing.T) {
	testSite(t)
	withLockWait(t, 150*time.Millisecond)
	suppressLockDump()

	entered := make(chan struct{}, 1)
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		okJSON(w, nil, "ok")
	}))

	storeMu.Lock() // 装作有谁占着写锁不放
	w := httptest.NewRecorder()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		h.ServeHTTP(w, testReq("POST", "/api/firewall/apply", "{}"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("锁被占着，请求还在死等——等锁上限没生效")
	}
	waited := time.Since(start)
	storeMu.Unlock()

	select {
	case <-entered:
		t.Fatal("锁被占着，请求居然进到 handler 里了")
	default:
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("该回 503 面板正忙，实际 %d：%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "面板正忙") || !strings.Contains(body, itoa(codeBusy)) {
		t.Fatalf("503 的正文要说人话并带上 %d 这个码：%s", codeBusy, body)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("503 得带 Retry-After，浏览器/反代才知道过会儿再试")
	}
	if waited < 100*time.Millisecond {
		t.Fatalf("等得太快了（%v），像是根本没等就拒了", waited)
	}
}

// 写锁被占着：读请求也一样，不能读也不让读、就在那儿转圈。
func TestReadRequestTurnsBusyInsteadOfHanging(t *testing.T) {
	testSite(t)
	withLockWait(t, 150*time.Millisecond)
	suppressLockDump()

	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okJSON(w, nil, "ok")
	}))
	storeMu.Lock()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(w, testReq("GET", "/api/sites", ""))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("读请求还在死等写锁")
	}
	storeMu.Unlock()

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("该回 503，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "面板正忙") {
		t.Fatalf("正文不对：%s", w.Body.String())
	}
}

// 页面（不是 /api/）也得给人话，而不是一屏 JSON；并且 5 秒后自己重试。
func TestBusyPageIsHumanReadable(t *testing.T) {
	withLockWait(t, 150*time.Millisecond)
	suppressLockDump()
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okJSON(w, nil, "ok")
	}))
	storeMu.Lock()
	r := testReq("GET", "/sites", "")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, r); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("页面请求还在死等")
	}
	storeMu.Unlock()

	body := w.Body.String()
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(body, "面板正忙") {
		t.Fatalf("页面该回 503 加一句人话：%d %s", w.Code, body)
	}
	if !strings.Contains(body, "http-equiv=\"refresh\"") {
		t.Fatalf("页面要带自动重试：%s", body)
	}
}

// 超时要留证据：日志里写清等了多少秒、是哪个请求，并 dump 一次堆栈（谁占着锁看这里）。
func TestLockTimeoutLeavesEvidence(t *testing.T) {
	testSite(t)
	withLockWait(t, 350*time.Millisecond) // 要超过账本 200ms 的"慢"门槛，才能验到那一条
	dumpGuard.Store(0)                    // 这条就是要看堆栈，先把闸门放开

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldOut)

	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okJSON(w, nil, "ok")
	}))
	storeMu.Lock()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), testReq("POST", "/api/firewall/apply", "{}"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("还在死等")
	}
	storeMu.Unlock()

	out := buf.String()
	if !strings.Contains(out, "等全局写锁超时") || !strings.Contains(out, "/api/firewall/apply") {
		t.Fatalf("日志没记下是谁等了多久：%s", out)
	}
	// 慢锁账本里也要留一条，`/api/diag/lock` 才看得到
	st := lockStats()
	if n, _ := st["slow"].(int64); n < 1 {
		t.Fatalf("慢锁账本没记下这次超时：%+v", st)
	}
	if rows, ok := st["rows"].([]lockRec); ok {
		found := false
		for _, row := range rows {
			if row.Path == "/api/firewall/apply" && row.WaitMs >= 300 && row.HoldMs == 0 {
				found = true
			}
		}
		if !found {
			t.Fatalf("账本里没有这条等锁超时：%+v", rows)
		}
	}
	if !strings.Contains(out, "goroutine") {
		t.Fatalf("超时该抓一份堆栈，日志里没看到：%s", out[:min(len(out), 400)])
	}
}

// 锁空着的时候不能被这套轮询拖慢：正常请求必须还是毫秒级进 handler。
func TestFreeLockNotSlowedDown(t *testing.T) {
	testSite(t)
	withLockWait(t, 150*time.Millisecond)

	got := make(chan struct{}, 1)
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		okJSON(w, nil, "ok")
	}))
	start := time.Now()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("GET", "/api/sites", ""))
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("锁空着该正常回话，实际 %d", w.Code)
	}
	if elapsed > 80*time.Millisecond {
		t.Fatalf("锁空着还慢了：%v", elapsed)
	}
	<-got
}

// ===== 原 lock_paths_test.go =====
// 一张清单：所有"handler 自己管锁"的路径（method + 实际路径）。
// 新加豁免的接口要往这里补一行——它同时钉住 storeGuard 和 pathSelfLocked 不脱节。
var selfLockedPaths = []struct {
	method string
	path   string
}{
	{"POST", "/login"},
	{"POST", "/api/cron/1/run"},
	{"POST", "/api/update/apply"},
	{"GET", "/api/sites/1/upstream"},
	{"POST", "/api/alerts/scan"},
	{"POST", "/api/sites/orphans/disable"},
	{"POST", "/api/ai/chat"},
	{"POST", "/api/migrate/scan"},
	{"POST", "/api/migrate/upload"},
	{"GET", "/api/update/check"},
	{"POST", "/api/sites/paste"},
	{"POST", "/api/sites/1/ai/checks"},
	{"POST", "/api/sites/1/ai/publish"},
	{"POST", "/mcp"},
	{"POST", "/api/files/upload"},
	{"POST", "/api/files/unzip"},
	{"POST", "/api/settings/password"},
	{"POST", "/api/sites"},
	{"DELETE", "/api/sites/1"},
	{"PUT", "/api/sites/1"},
	{"POST", "/api/market/wordpress"},
	{"POST", "/api/sites/1/toggle"},
	{"POST", "/api/sites/1/repair-dir"},
	{"POST", "/api/trash/empty"},
	{"POST", "/api/trash/orphans/purge"},
	{"POST", "/api/trash/1/purge"},
	{"DELETE", "/api/db-trash/1"},
	{"DELETE", "/api/databases/1"},
	{"GET", "/api/sites/orphans/dirs"},
	{"POST", "/api/sites/orphans/dirs/purge"},
	{"GET", "/api/apps/orphans"},
	{"POST", "/api/apps/orphans/purge"},
	{"GET", "/api/sites/orphans/isolation"},
	{"POST", "/api/sites/orphans/isolation/purge"},
	{"GET", "/api/cron/orphans"},
	{"POST", "/api/cron/orphans/purge"},
	{"POST", "/api/sites/isolate-all"},
	{"POST", "/api/sites/shared-identity"},
	{"POST", "/api/php/extensions"},
	{"POST", "/api/php/settings"},
	{"POST", "/api/docker/install"},
	{"POST", "/api/docker/daemon"},
	{"POST", "/api/docker/abc123/start"},
	{"GET", "/api/docker"},
}

// 清单本身得对得上 pathSelfLocked：写错一行等于测试白跑。
func TestSelfLockedPathListMatchesCode(t *testing.T) {
	for _, c := range selfLockedPaths {
		if !pathSelfLocked(c.method, c.path) {
			t.Fatalf("%s %s 应该算自管锁，pathSelfLocked 却说不是", c.method, c.path)
		}
	}
}

// 走真 storeGuard：外面不许拿着锁，handler 里再加读锁也不能卡住。
func TestSelfLockedPathsAreNotLockedByGuard(t *testing.T) {
	testSite(t)

	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 外面要真拿着锁，这里 TryLock 就拿不到——那就是"写锁套读锁"的前奏
		if !storeMu.TryLock() {
			t.Errorf("%s %s：storeGuard 还拿着全局锁，handler 里再拿读锁就是自锁", r.Method, r.URL.Path)
			return
		}
		storeMu.Unlock()

		// sysGuardGate 对自管锁请求会自己补读锁，这一步以前就是把面板冻死的地方
		done := make(chan string, 1)
		go func() {
			done <- sysGuardModeFor(r)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Errorf("%s %s：读那把锁卡住了（自锁）", r.Method, r.URL.Path)
		}
		okJSON(w, nil, "ok")
	}))

	for _, c := range selfLockedPaths {
		req := testReq(c.method, c.path, "{}")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		func() {
			defer func() { _ = recover() }()
			h.ServeHTTP(w, req)
		}()
	}
}

// 反面：普通写接口必须照旧被 storeGuard 拿写锁罩住（别把豁免放得太宽）。
func TestNormalWritePathStillLocked(t *testing.T) {
	testSite(t)
	got := make(chan bool, 1)
	h := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 外面已经拿了写锁，TryLock 必然拿不到
		if storeMu.TryLock() {
			storeMu.Unlock()
			got <- false
			return
		}
		got <- true
		okJSON(w, nil, "ok")
	}))
	h.ServeHTTP(httptest.NewRecorder(), testReq("POST", "/api/firewall/apply", "{}"))
	select {
	case locked := <-got:
		if !locked {
			t.Fatal("普通写接口外面没拿锁：全局锁等于被拆了")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("普通写接口卡住了")
	}
}

// 反面教材钉死：不自管锁的 handler 里，一个 storeMu.Lock() 都不许有。
//
// 2026-12-22 实际发生：给 GET /api/php/settings 加了一句 storeMu.Lock() 去复制
// 站点表。这条 GET 不在 pathSelfLocked 里，storeGuard 早就替它拿着读锁了——
// 读锁没放就伸手要写锁，是自锁。表现不是报错，是整站 503「面板正忙」，
// /login 也一起进不来，日志里全是"等全局读锁超时 15 秒"。
//
// 所以这里直接看源码：这条 handler 里出现 storeMu.Lock 就算红。
func TestNonSelfLockedHandlerDoesNotTakeWriteLock(t *testing.T) {
	fd := pkgFuncDecl("apiPHPSettings")
	if fd == nil {
		t.Fatal("包里找不到 apiPHPSettings（改名了就把这条测试一起改）")
	}
	if takesStoreLock(fd) {
		t.Fatal("apiPHPSettings 又去拿写锁了：这条 GET 外面已被 storeGuard 用读锁罩住，" +
			"再要写锁就是自锁，整站会卡成 503")
	}
}

// pkgFuncDecl 在包内所有非测试 .go 里找顶层函数。不按文件名找——
// 同包文件会按话题合并，把测试钉死在某个文件名上，一次排版就碎。
func pkgFuncDecl(name string) *ast.FuncDecl {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		return nil
	}
	pkg, ok := pkgs["panel"]
	if !ok {
		return nil
	}
	for _, f := range pkg.Files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if ok && fd.Recv == nil && fd.Name != nil && fd.Name.Name == name {
				return fd
			}
		}
	}
	return nil
}

// ===== 原 lock_self_test.go =====
var handlerIdentRe = regexp.MustCompile(`^api[A-Z][A-Za-z0-9_]*$`)

// 路由模板里的 {id} / {name} 这类占位符，判断前要换成具体值。
var routePlaceholderRe = regexp.MustCompile(`\{[a-z]+\}`)

// takesStoreLock 这个函数体里是不是真的调了 storeMu.Lock()。
func takesStoreLock(fd *ast.FuncDecl) bool {
	if fd.Body == nil {
		return false
	}
	hit := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if ok && id.Name == "storeMu" && sel.Sel.Name == "Lock" {
			hit = true
			return false
		}
		return true
	})
	return hit
}

// lastAPIIdent 从 handler 表达式（apiAuth(filesGate(apiFilesLift))）里取出最里层的那个 api 函数名。
func lastAPIIdent(e ast.Expr) string {
	name := ""
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && handlerIdentRe.MatchString(id.Name) {
			name = id.Name
		}
		return true
	})
	return name
}

func TestSelfLockedRoutesAreRegistered(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("解析源码失败：%v", err)
	}
	pkg, ok := pkgs["panel"]
	if !ok {
		t.Fatal("没找到 panel 包")
	}

	selfLockers := map[string]bool{} // handler 名 → 体里真调了 storeMu.Lock()
	for _, f := range pkg.Files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil {
				continue
			}
			if takesStoreLock(fd) {
				selfLockers[fd.Name.Name] = true
			}
		}
	}

	type route struct{ method, path, handler string }
	var routes []route
	for _, f := range pkg.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "HandleFunc" {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "mux" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			spec, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			parts := strings.SplitN(spec, " ", 2)
			if len(parts) != 2 || !strings.HasPrefix(parts[1], "/api") {
				return true
			}
			fn := lastAPIIdent(call.Args[1])
			if fn != "" {
				routes = append(routes, route{parts[0], parts[1], fn})
			}
			return true
		})
	}
	if len(routes) == 0 {
		t.Fatal("一条路由都没解析出来，闸门自己坏了")
	}

	var bad []string
	for _, rt := range routes {
		if !selfLockers[rt.handler] {
			continue
		}
		// pathSelfLocked 是按真实请求路径判断的（里面有 /api/sites/\d+/ai/ 这种正则），
		// 直接把路由模板塞进去，{id} 匹配不上 \d+，会造出一堆假失败。
		// 统一把模板里的占位符换成 1 再去问。
		concrete := routePlaceholderRe.ReplaceAllString(rt.path, "1")
		if pathSelfLocked(rt.method, concrete) {
			continue
		}
		bad = append(bad, rt.method+" "+rt.path+"（"+rt.handler+"）")
	}
	if len(bad) > 0 {
		t.Fatalf("这些 handler 自己会拿 storeMu.Lock()，但路径没登记进 pathSelfLocked，"+
			"上线就是自锁死（响应不回、之后全站等锁超时）：\n  %s\n"+
			"补法：在 server.go 的 pathSelfLocked 里加一条，写清它为什么要自管锁。",
			strings.Join(bad, "\n  "))
	}
}

// ===== 原 lock_reentry_test.go =====
// callUnderWriteLock 模拟 storeGuard：先拿住全局写锁，再调 handler。
// 正常情况毫秒级返回；返回 nil 表示卡住了（锁重入）。
func callUnderWriteLock(fn func()) bool {
	done := make(chan struct{})
	go func() {
		storeMu.Lock()
		defer storeMu.Unlock()
		fn()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func TestHandlersDoNotReacquireGlobalLock(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		sess := &Session{UID: admin.ID, Username: admin.Username, Role: admin.Role}

		mkReq := func(method, target, body string) *http.Request {
			r := httptest.NewRequest(method, target, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			return r.WithContext(withSession(r, sess).Context())
		}

		cases := []struct {
			name string
			call func()
		}{
			{"加账号", func() {
				w := httptest.NewRecorder()
				apiUsersAdd(w, mkReq("POST", "/api/users", `{"username":"newbie","password":"Pass-1234","role":"site"}`))
				if w.Code != 200 {
					t.Errorf("加账号失败：%s", w.Body.String())
				}
			}},
			{"多人使用开关", func() {
				w := httptest.NewRecorder()
				apiMultiUserToggle(w, mkReq("POST", "/api/settings/multi_user", `{"enabled":"1"}`))
				if w.Code != 200 {
					t.Errorf("开关失败：%s", w.Body.String())
				}
			}},
			{"客户邮件开关", func() {
				w := httptest.NewRecorder()
				apiMailNotifySave(w, mkReq("POST", "/api/mail/notify", `{"on":true}`))
				if w.Code != 200 {
					t.Errorf("邮件开关失败：%s", w.Body.String())
				}
			}},
			{"邮件状态", func() {
				apiMailNotifyGet(httptest.NewRecorder(), mkReq("GET", "/api/mail/notify", ""))
			}},
			{"发信台账", func() {
				apiMailLogs(httptest.NewRecorder(), mkReq("GET", "/api/mail/logs", ""))
			}},
			{"流量汇总", func() {
				apiTrafficSummary(httptest.NewRecorder(), mkReq("GET", "/api/traffic/summary", ""))
			}},
		}

		for _, c := range cases {
			ok := callUnderWriteLock(c.call)
			if !ok {
				t.Fatalf("%s：handler 自己又拿了全局锁，真机上点这一下整个面板就卡死", c.name)
			}
		}
	})
}
