package panel

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func gzGet(t *testing.T, h http.Handler, method string, hdr map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, "/", nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func readBody(t *testing.T, r *http.Response) string {
	t.Helper()
	defer r.Body.Close()
	var rd io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Fatalf("说压缩了却解不开：%v", err)
		}
		defer zr.Close()
		rd = zr
	}
	b, err := io.ReadAll(rd)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// 页面和 JSON 要压，压完还得能解回原样。
func TestGzipCompressesText(t *testing.T) {
	body := strings.Repeat("三亿控云，压一压更省流量。", 200)
	for _, ct := range []string{"text/html; charset=utf-8", "application/json", "text/css"} {
		h := gzipText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ct)
			_, _ = w.Write([]byte(body))
		}))
		resp := gzGet(t, h, "GET", map[string]string{"Accept-Encoding": "gzip"})
		if !strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
			t.Fatalf("%s 没被压缩", ct)
		}
		if got := readBody(t, resp); got != body {
			t.Fatalf("%s 解开后内容不对", ct)
		}
	}
}

// 客户端没说要 gzip、带 Range、或者本来就是下载，一律不压：
// 压了下载包等于让用户多解一层，带 Range 的分片根本拼不回去。
func TestGzipSkips(t *testing.T) {
	body := strings.Repeat("x", 4000)
	cases := []struct {
		name string
		hdr  map[string]string
		ct   string
		cd   string
	}{
		{"客户端不支持", map[string]string{}, "text/html", ""},
		{"带 Range", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-99"}, "text/html", ""},
		{"附件下载", map[string]string{"Accept-Encoding": "gzip"}, "application/octet-stream", ""},
		{"附件头", map[string]string{"Accept-Encoding": "gzip"}, "text/plain", `attachment; filename="a.txt"`},
		{"图片", map[string]string{"Accept-Encoding": "gzip"}, "image/png", ""},
	}
	for _, c := range cases {
		h := gzipText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.ct)
			if c.cd != "" {
				w.Header().Set("Content-Disposition", c.cd)
			}
			_, _ = w.Write([]byte(body))
		}))
		resp := gzGet(t, h, "GET", c.hdr)
		if resp.Header.Get("Content-Encoding") == "gzip" {
			t.Fatalf("%s 不该被压缩", c.name)
		}
		if got := readBody(t, resp); got != body {
			t.Fatalf("%s 内容被改动了", c.name)
		}
	}
}

// handler 没显式设 Content-Type 时按内容猜：JSON 走 text/plain，仍要压。
func TestGzipSniffsType(t *testing.T) {
	body := `{"code":0,"data":"` + strings.Repeat("a", 3000) + `"}`
	h := gzipText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	resp := gzGet(t, h, "GET", map[string]string{"Accept-Encoding": "gzip"})
	if !strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		t.Fatal("没设类型的 JSON 响应也该被压缩")
	}
	if got := readBody(t, resp); got != body {
		t.Fatal("猜类型压完之后内容不对")
	}
}

// 全局压缩配置该有的几行不能少；级别别写成 9（2 核机器上白烧 CPU）。
func TestPerfConfBody(t *testing.T) {
	for _, want := range []string{"gzip on;", "gzip_vary on;", "gzip_proxied any;", "text/css", "application/javascript", "application/json"} {
		if !strings.Contains(perfConfBody, want) {
			t.Fatalf("压缩配置缺 %q", want)
		}
	}
	if strings.Contains(perfConfBody, "gzip_comp_level 9") {
		t.Fatal("压缩级别不该取 9")
	}
}

// 站点配置要有静态缓存头和版本行；图片/样式/脚本要能被缓存，php 不能被当成静态文件发出去。
func TestSiteConfHasStaticCache(t *testing.T) {
	conf, err := renderNginxConf("a.com", "a.com", "/www/wwwroot/a.com", 80, 1, "8.3", false, nginxOpts{Sock: "/run/php-fpm/www.sock"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(conf, siteConfVerMark) {
		t.Fatal("站点配置第一行应该是版本标记")
	}
	if !strings.Contains(conf, "expires 7d;") {
		t.Fatal("缺图片/字体的长缓存")
	}
	// 样式和脚本必须短缓存：站长改完样式刷不出来会当成面板坏了。
	if !strings.Contains(conf, "expires 1h;") {
		t.Fatal("样式和脚本该只存 1 小时，改完要能立刻看到变化")
	}
	if strings.Contains(conf, "\\.(css|js|woff") {
		t.Fatal("css/js 不该跟图片混在同一条长缓存规则里")
	}
	for _, ext := range []string{"jpg", "png", "css", "js", "woff2"} {
		if !strings.Contains(conf, ext) {
			t.Fatalf("静态缓存段没覆盖 %s", ext)
		}
	}
	// 静态段的 location 不能把 .php 吃进去
	i := strings.Index(conf, "location ~* \\.(jpg")
	j := strings.Index(conf, "location ~* [^/]\\.(php")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("静态缓存段应该排在 php 段之前：i=%d j=%d", i, j)
	}
	if confStaleConf([]byte(conf)) {
		t.Fatal("刚生成的新配置不该被判成旧版本")
	}
	if !confStaleConf([]byte("# 三亿控云生成 - 站点 a.com\nserver{}\n")) {
		t.Fatal("没有版本行的老配置应该被判成旧版本")
	}
}

// 小的响应（重定向页、一句 JSON）压完反而更大，不该压。
func TestGzipSkipsTinyBody(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	h := gzipText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte("请先登录"))
	}))
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") == "gzip" {
		t.Fatalf("11 字节的响应不该压：%s", rec.Header().Get("Content-Encoding"))
	}
}

// 显式给了 Content-Length 且很小的，也不压。
func TestGzipSkipsTinyWithLength(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	body := []byte("{\"code\":0}")
	h := gzipText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") == "gzip" {
		t.Fatal("10 字节且带 Content-Length 的响应不该压")
	}
}

// 模板是分多次写出来的，每块只有几百字节。总量够大就还得压——
// 只看单次 Write 的大小会把整页放过去（真机上就踩到了：92K 的页面一点没压）。
func TestGzipManySmallWrites(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/sites", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	chunk := []byte(strings.Repeat("站点列表 ", 40)) // 每块 400 字节左右
	h := gzipText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		for i := 0; i < 40; i++ {
			if _, err := w.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
	}))
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("16K 的页面分块写出来也必须压，实际头：%v", rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(zr)
	if want := len(chunk) * 40; len(got) != want {
		t.Fatalf("解压后长度不对：%d，应为 %d", len(got), want)
	}
}

// 全机压缩配置叫 sanyi-perf.conf，名字跟站点配置一个前缀。孤儿扫描必须跳过它，
// 否则页面会把它当"上一版留下的挡路配置"报出来，用户点一下清理就改名停用了——
// 省流量的活干完，被面板自己一键关掉。
func TestOrphanScanSkipsPerfConf(t *testing.T) {
	testSite(t)
	dir := t.TempDir()
	oldDir := systemNginxConfDir
	systemNginxConfDir = dir
	defer func() { systemNginxConfDir = oldDir }()

	for _, n := range []string{
		"sanyi-perf.conf",    // 全机压缩：不是站
		"sanyi-default.conf", // 兜底站：不是台账里的站，但必须留着
		"sanyi-真没这个站.conf",   // 这个才是真孤儿
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("server { listen 80; }"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := findOrphanConfs()
	names := map[string]bool{}
	for _, o := range got {
		names[o.File] = true
	}
	if names["sanyi-perf.conf"] {
		t.Fatal("压缩配置被当成孤儿了，清理一下就把全机压缩关掉")
	}
	if names["sanyi-default.conf"] {
		t.Fatal("兜底站被当成孤儿了")
	}
	if !names["sanyi-真没这个站.conf"] {
		t.Fatalf("真孤儿反而没扫出来：%v", names)
	}
}
