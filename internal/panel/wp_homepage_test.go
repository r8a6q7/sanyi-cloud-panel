package panel

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 建站时面板自己写的那份占位首页（"站点 X 已就绪 / 三亿控云"）不是用户的网页，
// 装 WordPress 顶掉它没问题，不能因此拦下用户。
func TestSiteOwnHomepageIgnoresPlaceholder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(defaultIndex("demo", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "" {
		t.Fatalf("面板自己写的占位首页被当成用户的网页了，返回 %q", got)
	}
}

func TestSiteOwnHomepageDetectsIndexHTML(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><title>泗水亿晨</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "index.html" {
		t.Fatalf("根目录里明明有首页，却没认出来，返回 %q", got)
	}
}

func TestSiteOwnHomepageDetectsIndexHTM(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.htm"), []byte("<h1>老站</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "index.htm" {
		t.Fatalf("index.htm 也是首页，返回 %q", got)
	}
}

func TestSiteOwnHomepageDetectsIndexPhp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.php"), []byte("<?php echo 'hi';"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteOwnHomepage(dir); got != "index.php" {
		t.Fatalf("根目录里有 index.php（别的 PHP 程序），返回 %q", got)
	}
}

func TestSiteOwnHomepageEmptyDirIsClean(t *testing.T) {
	if got := siteOwnHomepage(t.TempDir()); got != "" {
		t.Fatalf("空目录不该报有首页，返回 %q", got)
	}
}

// 接口层：站里已经有自己的首页时，装 WordPress 必须当场拦下——
// 不许建库、不许开 PHP、不许把任务挂上去。用户看到的应该是那句人话。
func TestWPDeployRefusedWhenSiteHasOwnHomepage(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>我的官网</h1>"), 0o644); err != nil {
			t.Fatal(err)
		}
		db.Sites = append(db.Sites, Site{ID: 1, Name: "own", Domain: "own.example.com",
			RootPath: dir, Port: 80, Status: 1})

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/sites/{id}/wordpress", apiWordPressDeploy)
		rec := httptest.NewRecorder()
		storeGuard(mux).ServeHTTP(rec, httptest.NewRequest("POST", "/api/sites/1/wordpress", nil))

		if body := rec.Body.String(); !strings.Contains(body, "已经有一份自己的首页") {
			t.Fatalf("站里有自己的首页却没拦下，返回：%s", body)
		}
		if wpJobGet(1).Running {
			t.Fatal("拦下了，却把安装任务挂上去了")
		}
		if len(db.Dbs) != 0 {
			t.Fatalf("拦下了，却已经建了库：%+v", db.Dbs)
		}
	})
}

// 无域名、靠端口区分的站，WordPress 必须记住带端口的地址。
// 记成 http://IP 的话，访客一进 8081 就被 WP 甩到 80，而 80 上是别人的站。
func TestWPSiteAddrKeepsNonStandardPort(t *testing.T) {
	addr, mail := wpSiteAddr("", 8081)
	if !strings.HasSuffix(addr, ":8081") {
		t.Fatalf("端口 8081 的站，地址里却没带端口：%q", addr)
	}
	if strings.Contains(mail, ":") {
		t.Fatalf("邮箱用的主机名不能带端口：%q", mail)
	}
	addr, _ = wpSiteAddr("", 80)
	if strings.Contains(addr, ":") {
		t.Fatalf("80 端口不该带端口号：%q", addr)
	}
	addr, _ = wpSiteAddr("demo.example.com", 8081)
	if addr != "demo.example.com:8081" {
		t.Fatalf("域名 + 8081 端口时，地址也得带端口，返回 %q", addr)
	}
	addr, mail = wpSiteAddr("demo.example.com", 80)
	if addr != "demo.example.com" || mail != "demo.example.com" {
		t.Fatalf("域名 + 80 端口时不该带端口，返回 %q / %q", addr, mail)
	}
	addr, _ = wpSiteAddr("demo.example.com:9090", 8081)
	if addr != "demo.example.com:9090" {
		t.Fatalf("域名自带端口时不该叠第二层，返回 %q", addr)
	}
}

// 端口站的 Host 头必须带端口。少了端口 WordPress 会 301 跳回带端口的地址，
// 体检就把"301 + 空页面"说成"返回 200，但页面是空的"，把人往查 PHP 日志上带。
// 这个假警报在真机上真出现过：用外部库装的 WP 站，其实好好的。
func TestProbeHomeKeepsPortInHost(t *testing.T) {
	var gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.Write([]byte("<html>wp-content</html>"))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	portNum, _ := strconv.Atoi(u.Port())
	if portNum == 80 {
		t.Skip("端口刚好是 80，测不到这件事")
	}

	it := probeHome(Site{ID: 1, Name: "extwp", Port: portNum, Status: 1})
	if it.Status != healthOK {
		t.Fatalf("站是好的，体检却说「%s」", it.Detail)
	}
	if !strings.Contains(gotHost, ":") {
		t.Fatalf("Host 头没带端口：%q", gotHost)
	}
}

// 3xx 不许再说成"返回 200"，必须报真实状态码。
func TestJudgeHomeReportsRealCode(t *testing.T) {
	it := judgeHome(301, "", nil, "127.0.0.1:8081")
	if it.Status != healthWarn {
		t.Fatalf("301 该给提醒，实际 %s", it.Status)
	}
	if strings.Contains(it.Detail, "200") {
		t.Fatalf("301 却写成「%s」", it.Detail)
	}
	it = judgeHome(500, "", nil, "x")
	if it.Status != healthBad || !strings.Contains(it.Detail, "500") {
		t.Fatalf("500 该说 500，实际「%s」", it.Detail)
	}
}
