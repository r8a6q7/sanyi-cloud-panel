package panel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// ===== 原 database_external_test.go =====
// 地址只放域名和 IPv4。写 http://、带端口、带斜杠都得拦住——
// 拦不住的话用户会填 "http://1.2.3.4:3306"，然后得到一句"连不上"，永远查不出来。
func TestValidDbHost(t *testing.T) {
	good := []string{"db.example.com", "10.0.0.8", "mysql-01", "rds.internal.local"}
	for _, h := range good {
		if !validDbHost(h) {
			t.Fatalf("这个地址该放行：%q", h)
		}
	}
	bad := []string{"", "http://1.2.3.4", "1.2.3.4:3306", "a b", "db/x", "db;drop", ".com", "-x"}
	for _, h := range bad {
		if validDbHost(h) {
			t.Fatalf("这个地址该拦住：%q", h)
		}
	}
}

func TestValidExternalIdent(t *testing.T) {
	for _, s := range []string{"blog", "wp_blog", "my-db", "Shop$1"} {
		if !validExternalIdent(s) {
			t.Fatalf("该放行：%q", s)
		}
	}
	for _, s := range []string{"", "a b", "a`b", "a'b", "a;b", strings.Repeat("x", 65)} {
		if validExternalIdent(s) {
			t.Fatalf("该拦住：%q", s)
		}
	}
}

// 密码里带 @ / : / 也不能把连接串拆坏。手拼字符串就一定出事，所以走 Config。
func TestExternalDSNSurvivesWeirdPassword(t *testing.T) {
	d := Database{Name: "blog", Account: "u1", Password: "p@ss:w/ord?#1", Host: "10.0.0.8", Port: 3307, External: true}
	dsn := externalDSN(d)
	cfg, err := mysqlParseDSNForTest(dsn)
	if err != nil {
		t.Fatalf("拼出来的连接串解析不了：%v（%s）", err, dsn)
	}
	if cfg.Passwd != d.Password {
		t.Fatalf("密码被拆坏了：%q", cfg.Passwd)
	}
	if cfg.Addr != "10.0.0.8:3307" {
		t.Fatalf("地址不对：%q", cfg.Addr)
	}
	if cfg.DBName != "blog" {
		t.Fatalf("库名不对：%q", cfg.DBName)
	}
}

// 端口不填按 3306；填了照填。
func TestDbAddrOf(t *testing.T) {
	if got := dbAddrOf(Database{Host: "1.2.3.4"}); got != "1.2.3.4:3306" {
		t.Fatalf("默认端口应该是 3306，得到 %q", got)
	}
	if got := dbAddrOf(Database{Host: "1.2.3.4", Port: 3307}); got != "1.2.3.4:3307" {
		t.Fatalf("端口没生效：%q", got)
	}
}

// 报错要翻成人能照着做的动作，不是把驱动的英文原样丢给用户。
func TestFriendlyDBErr(t *testing.T) {
	cases := map[string]string{
		"dial tcp 1.2.3.4:3306: connect: connection refused": "端口没开门",
		"Error 1045: Access denied for user 'u'@'h'":         "账号或密码不对",
		"Error 1049: Unknown database 'blog'":                "没有这个库",
		"dial tcp: i/o timeout":                              "连不上，超时了",
		"no such host":                                       "地址解析不出来",
	}
	for in, want := range cases {
		if got := friendlyDBErr(errStr(in)); !strings.Contains(got, want) {
			t.Fatalf("「%s」该翻成含「%s」的话，实际是「%s」", in, want, got)
		}
	}
}

// 驱动给的错误码要认准：1045（密码错）和 1044（这个账号对这个库没权限）
// 在人看来是两回事。真机上就踩过——库名写错时报的是 1044，如果翻成
// "密码不对"，用户会一直在改密码。
func TestFriendlyDBErrByErrorCode(t *testing.T) {
	cases := []struct {
		num  uint16
		msg  string
		want string
	}{
		{1045, "Access denied for user 'u'@'h' (using password: YES)", "账号或密码不对"},
		{1044, "Access denied for user 'u'@'h' to database 'no_such_db'", "库名写错"},
		{1049, "Unknown database 'blog'", "没有这个库"},
		{1130, "Host '1.2.3.4' is not allowed to connect to this MariaDB server", "白名单"},
		{1040, "Too many connections", "连接数满了"},
	}
	for _, c := range cases {
		err := &mysql.MySQLError{Number: c.num, Message: c.msg}
		if got := friendlyDBErr(err); !strings.Contains(got, c.want) {
			t.Fatalf("错误码 %d 该翻成含「%s」的话，实际是「%s」", c.num, c.want, got)
		}
	}
}

// 连一个根本没人听的端口：必须快速失败，而且给的是人话。
func TestPingExternalDBRefusesFastWithHumanError(t *testing.T) {
	err := pingExternalDB(Database{Name: "x", Account: "u", Password: "p", Host: "127.0.0.1", Port: 1, External: true})
	if err == nil {
		t.Fatal("1 号端口上不该有数据库")
	}
	if strings.Contains(strings.ToLower(err.Error()), "connection refused") {
		t.Fatalf("把驱动的英文原样丢出来了：%v", err)
	}
}

// 删外部库 = 只忘掉这条记录。不进回收站、不导快照、不 DROP。
func TestDeleteExternalDBOnlyForgetsRecord(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = append(db.Dbs, Database{ID: 1, Name: "cloud", Account: "u", Host: "10.0.0.8",
			Port: 3306, External: true, SiteName: "blog"})
		mux := http.NewServeMux()
		mux.HandleFunc("DELETE /api/databases/{id}", apiDatabasesDelete)
		rec := httptest.NewRecorder()
		storeGuard(mux).ServeHTTP(rec, testReq("DELETE", "/api/databases/1", ""))

		if body := rec.Body.String(); !strings.Contains(body, "那台机器上的库还在") {
			t.Fatalf("提示没说清库还在，用户会以为被删了：%s", body)
		}
		if len(db.Dbs) != 0 {
			t.Fatalf("台账那条没删掉：%+v", db.Dbs)
		}
		if len(db.DbTrash) != 0 {
			t.Fatalf("外部库不该进「删掉的库」：%+v", db.DbTrash)
		}
	})
}

// 外部库改不了密码：密码在人家那台机器上，面板伸手就是越界。
func TestExternalDBPasswordRefused(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = append(db.Dbs, Database{ID: 3, Name: "cloud", Account: "u", Password: "old",
			Host: "10.0.0.8", Port: 3306, External: true})
		_, err := changeDatabasePassword(3, "New-Pass-1234")
		if err == nil {
			t.Fatal("外部库的密码不该改得动")
		}
		if !strings.Contains(err.Error(), "外部数据库") {
			t.Fatalf("提示得说清是外部库：%v", err)
		}
		if db.Dbs[0].Password != "old" {
			t.Fatal("台账里的密码被改了，那台机器上的却没改——从此两边对不上")
		}
	})
}

// 备份范围不能带外部库：本机根本没有这个库，打包时会炸。
func TestBackupOptionsSkipExternalDB(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = append(db.Sites, Site{ID: 1, Name: "blog", Domain: "blog.example.com", Status: 1})
		db.Dbs = append(db.Dbs,
			Database{ID: 1, Name: "sanyi_blog", Account: "sanyi_blog", SiteName: "blog"},
			Database{ID: 2, Name: "cloud", Account: "u", SiteName: "blog", External: true})
		rec := httptest.NewRecorder()
		apiBackupOptions(rec, httptest.NewRequest("GET", "/api/backup/options", nil))
		var out struct {
			Code int `json:"code"`
			Data struct {
				Dbs   []map[string]any `json:"dbs"`
				Sites []map[string]any `json:"sites"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("返回解析不了：%v", err)
		}
		for _, d := range out.Data.Dbs {
			if d["name"] == "cloud" {
				t.Fatal("外部库出现在备份勾选里了，勾了也备不了")
			}
		}
		if len(out.Data.Sites) != 1 {
			t.Fatalf("站点列表不对：%+v", out.Data.Sites)
		}
		if n, _ := out.Data.Sites[0]["db_count"].(float64); n != 1 {
			t.Fatalf("站点带的库数应该只算本机的 1 个，实际 %v", out.Data.Sites[0]["db_count"])
		}
	})
}

// 一个外部库只能伺候一个站：两个 WordPress 挤同一个库会把对方的数据冲掉。
func TestExternalDBCannotServeTwoSites(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = append(db.Sites,
			Site{ID: 1, Name: "a", Status: 1},
			Site{ID: 2, Name: "b", Status: 1})
		db.Dbs = append(db.Dbs, Database{ID: 9, Name: "cloud", Account: "u", Password: "p",
			Host: "10.0.0.8", Port: 3306, External: true, SiteName: "a"})

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/sites/{id}/wordpress", apiWordPressDeploy)
		req := testReq("POST", "/api/sites/2/wordpress", `{"db_id":9}`)
		rec := httptest.NewRecorder()
		storeGuard(mux).ServeHTTP(rec, req)

		if body := rec.Body.String(); !strings.Contains(body, "已经在给网站「a」用了") {
			t.Fatalf("没拦住共用同一个库：%s", body)
		}
		if wpJobGet(2).Running {
			t.Fatal("拦下了却把安装任务挂上去了")
		}
	})
}

// ---------- 小工具 ----------

// testReq 造一个"已登录管理员发来的"请求。生产上这一步由 apiAuth 中间件做，
// 单测里直接把 session 塞进 context，省得去拼签名 cookie。
func testReq(method, path, body string) *http.Request {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, rd)
	sn := &Session{UID: 1, Username: "admin", Role: "admin", Token: "t",
		Exp: time.Now().Add(time.Hour).Unix()}
	return r.WithContext(context.WithValue(r.Context(), sessKey, sn))
}

func errStr(s string) error { return errors.New(s) }

func mysqlParseDSNForTest(dsn string) (*mysql.Config, error) { return mysql.ParseDSN(dsn) }

// 一台机器只连云数据库时，不能因为"本机没库"就报"数据库服务没起来"；
// 反过来，外部库自己连不上必须报出来，不能只靠用户偶然点开某个站才发现。
func TestAlertsSplitLocalAndExternalDBs(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{
			{ID: 1, Name: "local_one", Account: "u", Host: "localhost"},
			// 1 号端口没人听：立刻拒绝，不用等超时
			{ID: 2, Name: "cloud_blog", Account: "u", Host: "127.0.0.1", Port: 1, External: true},
		}
		_, _, dbCount, exts, _, _ := alertSnapshot()
		if dbCount != 1 {
			t.Fatalf("本机库该只数出 1 个，实际 %d", dbCount)
		}
		if len(exts) != 1 || exts[0].Name != "cloud_blog" {
			t.Fatalf("外部库没挑出来：%v", exts)
		}

		got := alertExternalDBs(exts)
		if len(got) != 1 {
			t.Fatalf("外部库连不上该报 1 条，实际 %d 条", len(got))
		}
		a := got[0]
		if a.Level != stError || !strings.Contains(a.Title, "cloud_blog") {
			t.Fatalf("告警写错了：%+v", a)
		}
		if strings.Contains(strings.ToLower(a.Detail), "connection refused") {
			t.Fatalf("把英文原样丢给用户了：%s", a.Detail)
		}
		if a.Page != "/databases" {
			t.Fatalf("该带去数据库页，实际 %s", a.Page)
		}
	})
}

// 没有外部库时不能凭空冒出告警。
func TestAlertExternalDBsEmpty(t *testing.T) {
	if got := alertExternalDBs(nil); len(got) != 0 {
		t.Fatalf("没有外部库却报了 %d 条", len(got))
	}
}

// 库密码不能跟着清单往外走：列表接口和 MCP 都是只读钥匙就能调的，
// 密码一漏，等于把整台机器的库交出去。
func TestRedactDatabasesDropsPassword(t *testing.T) {
	in := []Database{
		{ID: 1, Name: "a", Account: "ua", Password: "secret1"},
		{ID: 2, Name: "b", Account: "ub", Password: "secret2", External: true, Host: "1.2.3.4"},
	}
	out := redactDatabases(in)
	for _, d := range out {
		if d.Password != "" {
			t.Fatalf("密码没抹掉：%s", d.Name)
		}
	}
	// 别把别的字段一起抹了，界面还要用
	if out[0].Name != "a" || out[0].Account != "ua" || out[1].Host != "1.2.3.4" {
		t.Fatalf("除了密码别的字段不该动：%+v", out)
	}
	// 原台账不能被改（这个函数给的是副本）
	if in[0].Password != "secret1" {
		t.Fatal("改到原台账了，服务端还得用它连库")
	}
}

// 走一遍真实接口，确认吐出去的 JSON 里没有 password 字段的明文
func TestDatabasesListHidesPassword(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{{ID: 1, Name: "blog", Account: "u1", Password: "VerySecret123"}}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/databases", apiDatabasesList)
		rec := httptest.NewRecorder()
		storeGuard(mux).ServeHTTP(rec, testReq("GET", "/api/databases", ""))

		if rec.Code != 200 {
			t.Fatalf("接口没通：%d %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, "VerySecret123") {
			t.Fatalf("列表把库密码吐出来了：%s", body)
		}
		if !strings.Contains(body, "blog") {
			t.Fatalf("该有的库名没了：%s", body)
		}
	})
}

// ===== 原 database_bind_test.go =====
func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mariadb-server.cnf")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// 发行版默认 0.0.0.0：必须换成只监听本机。
func TestHardenMariaDBBindReplacesWildcard(t *testing.T) {
	p := writeTemp(t, "[mysqld]\ndatadir=/var/lib/mysql\nbind-address=0.0.0.0\nport=3306\n")
	changed, err := hardenMariaDBBindAt(p)
	if err != nil || !changed {
		t.Fatalf("应该改掉，结果 changed=%v err=%v", changed, err)
	}
	got, _ := os.ReadFile(p)
	if strings.Contains(string(got), "0.0.0.0") {
		t.Fatalf("还留着 0.0.0.0：\n%s", got)
	}
	if !strings.Contains(string(got), "bind-address=127.0.0.1") {
		t.Fatalf("没写进 127.0.0.1：\n%s", got)
	}
	// 原件要留一份，用户能自己退回
	if _, err := os.Stat(p + ".sanyi.bak"); err != nil {
		t.Fatal("没留备份文件，改坏了退不回去")
	}
}

// 已经收口过的不要重复改（幂等：重复点"装环境"不能每次都重启数据库）。
func TestHardenMariaDBBindIdempotent(t *testing.T) {
	p := writeTemp(t, "[mysqld]\nbind-address = 127.0.0.1\n")
	changed, err := hardenMariaDBBindAt(p)
	if err != nil || changed {
		t.Fatalf("已经是本机监听，不该动：changed=%v err=%v", changed, err)
	}
}

// 配置里压根没写 bind-address：插到 [mysqld] 段里，不能插到文件末尾变成无主配置。
func TestHardenMariaDBBindInsertsIntoSocketSection(t *testing.T) {
	p := writeTemp(t, "[client]\nport=3306\n\n[mysqld]\nport=3306\ndatadir=/var/lib/mysql\n")
	changed, _ := hardenMariaDBBindAt(p)
	if !changed {
		t.Fatal("该插入一条 bind-address")
	}
	got, _ := os.ReadFile(p)
	text := string(got)
	iMy := strings.Index(text, "[mysqld]")
	iBind := strings.Index(text, "bind-address=127.0.0.1")
	iPort := strings.LastIndex(text, "port=3306")
	if iBind < 0 || iMy < 0 {
		t.Fatalf("没插进去：\n%s", text)
	}
	if !(iMy < iBind && iBind < iPort) {
		t.Fatalf("插错位置了，应该在 [mysqld] 之后、其它项之前：\n%s", text)
	}
}

// 连 [mysqld] 都没有（极少见）：补一个段，而不是扔一行裸配置（裸配置对所有程序生效，会误伤客户端）。
func TestHardenMariaDBBindAppendsSectionWhenMissing(t *testing.T) {
	p := writeTemp(t, "# 空的配置\n")
	changed, _ := hardenMariaDBBindAt(p)
	if !changed {
		t.Fatal("该补一段")
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "[mysqld]") || !strings.Contains(string(got), "bind-address=127.0.0.1") {
		t.Fatalf("没补对：\n%s", got)
	}
}

// ===== 原 database_manage_recreate_test.go =====
// 重建库这一步要把台账里的库名、账号名直接拼进 SQL，所以格式必须在拼之前就挡住。
// 这些名字正常都过 validDbIdent（建库时就校验过），能走到“不寻常”这条路上的，
// 只有台账被手改过、或者从别处搬来一份老台账两种情况。
func TestRecreateDatabaseFromRecordRejectsOddIdent(t *testing.T) {
	cases := []struct {
		name    string
		rec     Database
		wantWho string
	}{
		{
			name:    "库名带反引号",
			rec:     Database{Name: "shop`; DROP DATABASE x; --", Account: "shop"},
			wantWho: "库的名字",
		},
		{
			name:    "库名带中文",
			rec:     Database{Name: "商店", Account: "shop"},
			wantWho: "库的名字",
		},
		{
			name:    "账号带单引号",
			rec:     Database{Name: "shop", Account: "o'brien"},
			wantWho: "账号名",
		},
		{
			name:    "账号带空格",
			rec:     Database{Name: "shop", Account: "a b"},
			wantWho: "账号名",
		},
		{
			name:    "库名以数字开头",
			rec:     Database{Name: "1shop", Account: ""},
			wantWho: "库的名字",
		},
	}
	for _, c := range cases {
		err := recreateDatabaseFromRecord(c.rec)
		if err == nil {
			t.Fatalf("%s：本该拒绝，却放过去了", c.name)
		}
		if !strings.Contains(err.Error(), c.wantWho) {
			t.Fatalf("%s：报错没点明是哪个字段（%v）", c.name, err)
		}
		if strings.Contains(err.Error(), "数据库服务") {
			t.Fatalf("%s：名字都不合规了，不该还去碰数据库服务（%v）", c.name, err)
		}
	}
}

// 账号为空是合法情况（早期手工加的库没记账号），这种情况不该被名字校验拦下，
// 而应该继续往后走，直到发现服务不可用为止。
func TestRecreateDatabaseFromRecordEmptyAccountPassesIdentCheck(t *testing.T) {
	err := recreateDatabaseFromRecord(Database{Name: "shop_ok", Account: ""})
	if err != nil && strings.Contains(err.Error(), "不寻常") {
		t.Fatalf("空账号是允许的，不该被名字校验拦下：%v", err)
	}
}

// ===== 原 database_manage_test.go =====

func TestValidDbIdent(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"myshop", true},
		{"a_b_3", true},
		{"abcdefghijklmnopqrstuvwxyz012345", true}, // 32 位
		{"a", false},       // 太短
		{"ab", false},      // 不足 3 位
		{"1abc", false},    // 数字开头
		{"_abc", false},    // 下划线开头
		{"MyShop", false},  // 大写
		{"my-shop", false}, // 横线
		{"my shop", false}, // 空格
		{"my`shop", false}, // 反引号
		{"my'shop", false}, // 单引号
		{"my;drop", false}, // 分号
		{"", false},        // 空
		{"abcdefghijklmnopqrstuvwxyz0123456", false}, // 33 位超长
	}
	for _, c := range cases {
		if got := validDbIdent(c.in); got != c.want {
			t.Errorf("validDbIdent(%q) = %v, 想要 %v", c.in, got, c.want)
		}
	}
}

func TestSqlEscape(t *testing.T) {
	cases := map[string]string{
		"plain":     "plain",
		"a'b":       "a''b",
		"'":         "''",
		"a''b":      "a''''b",
		"no quote":  "no quote",
		`a\b`:       `a\\b`,
		`x\'; DROP`: `x\\''; DROP`,
		`\`:         `\\`,
	}
	for in, want := range cases {
		if got := sqlEscape(in); got != want {
			t.Errorf("sqlEscape(%q) = %q, 想要 %q", in, got, want)
		}
	}
}
