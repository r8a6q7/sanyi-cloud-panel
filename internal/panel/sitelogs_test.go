package panel

// 站点日志的测试：路径不许穿越、尾巴读得对、目录不可用时配置里不许写日志。

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSiteLogFileRejectsBadNames(t *testing.T) {
	bad := []string{"", "..", ".", "../etc/passwd", "a/b", "my wp", "中文", strings.Repeat("x", 129)}
	for _, name := range bad {
		if _, err := siteLogFile(name, "access"); err == nil {
			t.Fatalf("%q 这种站名不该拼出日志路径", name)
		}
	}
	if _, err := siteLogFile("sanyi", "socket"); err == nil {
		t.Fatal("只认 access 和 error 两种日志")
	}
	p, err := siteLogFile("sanyi", "error")
	if err != nil {
		t.Fatalf("正常站名不该报错: %v", err)
	}
	if filepath.Base(p) != "sanyi.error.log" {
		t.Fatalf("错误日志文件名不对: %s", filepath.Base(p))
	}
}

func TestLogTailReadsLastLines(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.log")
	var sb strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&sb, "第 %d 行\n", i)
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, truncated, size, err := logTail(p, 5, "")
	if err != nil {
		t.Fatalf("读尾巴报错: %v", err)
	}
	if size == 0 {
		t.Fatal("文件大小不该是 0")
	}
	if !truncated {
		t.Fatal("只要 5 行的时应该标成只看到尾巴")
	}
	if len(lines) != 5 {
		t.Fatalf("要 5 行，给了 %d 行", len(lines))
	}
	if lines[4] != "第 300 行" {
		t.Fatalf("最后一行应该是 300，实际 %q", lines[4])
	}
	if lines[0] != "第 296 行" {
		t.Fatalf("第一行应该是 296，实际 %q", lines[0])
	}
}

func TestLogTailKeywordFilter(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.log")
	content := "GET /index 200\nGET /wp-admin 302\nGET /missing 404\nPOST /api 500\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, _, _, err := logTail(p, 100, "404")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "404") {
		t.Fatalf("按 404 过滤应该只剩一行，实际 %v", lines)
	}
	// 大小写不敏感：小写的 post 也要能筛到大写的 POST
	lines, _, _, _ = logTail(p, 100, "post")
	if len(lines) != 1 {
		t.Fatalf("关键字应该不分大小写，实际 %v", lines)
	}
}

func TestLogTailEmptyFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.log")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	lines, truncated, size, err := logTail(p, 10, "")
	if err != nil {
		t.Fatalf("空文件不该报错: %v", err)
	}
	if len(lines) != 0 || truncated || size != 0 {
		t.Fatalf("空文件应该什么都没有，实际 lines=%v truncated=%v size=%d", lines, truncated, size)
	}
}

func TestLogDirectiveWithUsableDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	d := logDirective("sanyi")
	if !strings.Contains(d, "access_log") || !strings.Contains(d, "error_log") {
		t.Fatalf("目录能用时应该写出两条日志指令，实际 %q", d)
	}
	if !strings.Contains(d, filepath.Join(dir, "sanyi.log")) {
		t.Fatalf("访问日志路径不对: %q", d)
	}
}

func TestLogDirectiveSkipsWhenDirUnusable(t *testing.T) {
	// 拿一个普通文件当目录，肯定建不出来
	f := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(f, "logs"))
	resetSiteLogState()
	defer resetSiteLogState()

	if d := logDirective("sanyi"); d != "" {
		t.Fatalf("日志目录建不出来时必须什么都不写，否则 nginx 起不来。实际 %q", d)
	}
}

func TestAPILogFilesSendsEmptyList(t *testing.T) {
	old := db
	db = &Store{}
	defer func() { db = old }()
	t.Setenv("SANYI_SITE_LOG_DIR", t.TempDir())
	resetSiteLogState()
	defer resetSiteLogState()

	rec := httptest.NewRecorder()
	apiLogFiles(rec, httptest.NewRequest("GET", "/api/logs", nil))

	var out struct {
		Code int `json:"code"`
		Data struct {
			Dir   string           `json:"dir"`
			Ready bool             `json:"ready"`
			Sites []map[string]any `json:"sites"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON: %v，body=%s", err, rec.Body.String())
	}
	if out.Code != 0 {
		t.Fatalf("code 应该是 0，实际 %d", out.Code)
	}
	if out.Data.Sites == nil {
		t.Fatal("没有站的时候要发 []，不能发 null，前端会当场抛错")
	}
	if !out.Data.Ready {
		t.Fatal("临时目录能建，ready 应该是 true")
	}
}

func TestAPILogReadRejectsUnknownSite(t *testing.T) {
	old := db
	db = &Store{}
	defer func() { db = old }()

	rec := httptest.NewRecorder()
	apiLogRead(rec, httptest.NewRequest("GET", "/api/logs/read?site=ghost&type=access", nil))

	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回的不是 JSON: %v", err)
	}
	if out.Code == 0 {
		t.Fatal("台账里没有的站必须拒绝")
	}
	if !strings.Contains(out.Msg, "没有这个站") {
		t.Fatalf("提示要说人话，实际 %q", out.Msg)
	}
}

// resetSiteLogState 把"目录能不能用"的缓存清掉，让每个用例重新判一次。
func resetSiteLogState() {
	siteLogOnce = sync.Once{}
	siteLogUsable = false
}

func TestRenderNginxConfIncludesSiteLog(t *testing.T) {
	old := db
	db = &Store{}
	defer func() { db = old }()

	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	out, err := renderNginxConf("t1", "t1.com", "/www/wwwroot/t1", 8080, 0, "", false)
	if err != nil {
		t.Fatalf("生成配置失败: %v", err)
	}
	ap := filepath.Join(dir, "t1.log")
	ep := filepath.Join(dir, "t1.error.log")
	if !strings.Contains(out, "access_log "+ap) {
		t.Fatalf("配置里没写访问日志:\n%s", out)
	}
	if !strings.Contains(out, "error_log "+ep) {
		t.Fatalf("配置里没写错误日志:\n%s", out)
	}
	// 必须落在 server 块里面：写在块外面 nginx 直接不认
	serverAt := strings.Index(out, "server {")
	logAt := strings.Index(out, "access_log "+ap)
	if serverAt < 0 || logAt < serverAt {
		t.Fatalf("日志指令没落在 server 块里:\n%s", out)
	}
	// 生成完得能被 nginx 认：大括号要配对
	if strings.Count(out, "{") != strings.Count(out, "}") {
		t.Fatalf("大括号不配对:\n%s", out)
	}
}

// 真正的 nginx combined 行，用来钉状态码解析。
const logLineSample = `1.2.3.4 - - [31/Dec/2026:14:00:00 +0800] "GET /a HTTP/1.1" 200 123 "-" "Mozilla/5.0 (X11; Linux x86_64)"` + "\n" +
	`5.6.7.8 - - [31/Dec/2026:14:00:01 +0800] "GET /old HTTP/1.1" 301 0 "-" "curl/8.0"` + "\n" +
	`9.9.9.9 - - [31/Dec/2026:14:00:02 +0800] "GET /missing HTTP/1.1" 404 153 "-" "curl/8.0"` + "\n" +
	`9.9.9.9 - - [31/Dec/2026:14:00:03 +0800] "POST /api/x HTTP/1.1" 500 12 "-" "curl/8.0"` + "\n" +
	`9.9.9.9 - - [31/Dec/2026:14:00:04 +0800] "GET /w HTTP/1.1" 403 1 "-" "curl/8.0"` + "\n"

func TestLogTailStatusFilter(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.log")
	if err := os.WriteFile(p, []byte(logLineSample), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		want  string
		codes []string
	}{
		{"2xx", []string{" 200 "}},
		{"3xx", []string{" 301 "}},
		{"4xx", []string{" 404 ", " 403 "}},
		{"5xx", []string{" 500 "}},
		{"bad", []string{" 404 ", " 500 ", " 403 "}},
	}
	for _, c := range cases {
		lines, _, _, err := logTailFilter(p, 100, "", c.want)
		if err != nil {
			t.Fatalf("%s 过滤报错: %v", c.want, err)
		}
		if len(lines) != len(c.codes) {
			t.Fatalf("%s 应该剩 %d 行，实际 %d 行：%v", c.want, len(c.codes), len(lines), lines)
		}
		for _, ln := range lines {
			hit := false
			for _, code := range c.codes {
				if strings.Contains(ln, code) {
					hit = true
				}
			}
			if !hit {
				t.Fatalf("%s 里混进了状态码不对的行：%q", c.want, ln)
			}
		}
	}
	// 关键词和状态码要能一起用：4xx 里含 missing 的只有一行
	lines, _, _, _ := logTailFilter(p, 100, "missing", "4xx")
	if len(lines) != 1 || !strings.Contains(lines[0], "missing") {
		t.Fatalf("关键词 + 状态码应该只剩 1 行，实际 %v", lines)
	}
	// 不传就是全部，跟老行为一致
	all, _, _, _ := logTailFilter(p, 100, "", "")
	if len(all) != 5 {
		t.Fatalf("不筛应该给 5 行，实际 %d", len(all))
	}
}

func TestNormalizeLogStatus(t *testing.T) {
	good := map[string]string{"2xx": "2xx", "3XX": "3xx", " 4xx ": "4xx", "5xx": "5xx", "bad": "bad", "err": "bad", "error": "bad"}
	for in, want := range good {
		if got := normalizeLogStatus(in); got != want {
			t.Fatalf("%q 应该收成 %q，实际 %q", in, want, got)
		}
	}
	// 认不出来的必须当"不过滤"，不能猜
	for _, in := range []string{"", "1xx", "6xx", "200", "abc", "4", "x4x"} {
		if got := normalizeLogStatus(in); got != "" {
			t.Fatalf("%q 应该当不过滤，实际 %q", in, got)
		}
	}
}

func TestLogStatusMatchIgnoresUnknownFormat(t *testing.T) {
	// 错误日志那种格式没有状态码字段：要筛选时不算命中，别把无关行塞进结果
	bad := `2026/12/31 14:00:00 [error] 123#0: *1 open() "/x" failed`
	if logStatusMatch(bad, "bad") {
		t.Fatal("认不出状态码的行不该算命中")
	}
	if logStatusMatch("", "2xx") {
		t.Fatal("空行不该算命中")
	}
}

func TestLogStatusCount(t *testing.T) {
	c := logStatusCount(strings.Split(strings.TrimRight(logLineSample, "\n"), "\n"))
	if c["2xx"] != 1 || c["3xx"] != 1 || c["4xx"] != 2 || c["5xx"] != 1 {
		t.Fatalf("分布算错了：%v", c)
	}
}
