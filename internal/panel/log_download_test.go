package panel

// 日志轮转和下载的测试。
//
// 轮转守的是「盘不会被日志撑满」；下载守的是「只给尾巴、首行是完整的、
// 文件名是浏览器认得的」。

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogrotateConfText(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	txt := logrotateConfText()
	for _, want := range []string{
		dir + "/*.log",
		"daily",
		"maxsize 100M",
		"rotate 7",
		"compress",
		"delaycompress",
		"copytruncate", // 复制再清空：nginx 不用重启就接着写
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("轮转规则里少了 %q\n%s", want, txt)
		}
	}
	// 不 notify 空文件、目录不在也不报错，否则每天 cron 都会刷一封错误邮件
	if !strings.Contains(txt, "missingok") || !strings.Contains(txt, "notifempty") {
		t.Error("轮转规则应该带 missingok 和 notifempty")
	}
	// 隔离站的 PHP 报错日志也要轮转：它也是日志，一个死循环插件能写到几个 G，
	// 一样会把盘撑满。漏了这一条，等于前面白防。
	if !strings.Contains(txt, sisoLogRoot+"/*/php-error.log") {
		t.Errorf("轮转规则里少了隔离站的 PHP 报错日志\n%s", txt)
	}
	if !strings.Contains(txt, "maxsize 20M") {
		t.Errorf("PHP 报错日志的上限不对\n%s", txt)
	}
}

func TestEnsureLogrotateConfWritesFile(t *testing.T) {
	// 正常机器上 /etc/logrotate.d 可写；容器里可能不可写，不可写就只检查不崩。
	if err := ensureLogrotateConf(); err != nil {
		t.Skipf("这台机器写不了 /etc/logrotate.d（%v），跳过写盘检查", err)
	}
	b, err := os.ReadFile(logrotateConfPath())
	if err != nil {
		t.Fatalf("规则没写出来: %v", err)
	}
	if !strings.Contains(string(b), "rotate 7") {
		t.Fatalf("写出来的内容不对:\n%s", b)
	}
	// 再调一次不该改变内容（幂等）
	if err := ensureLogrotateConf(); err != nil {
		t.Fatalf("重复调用报错: %v", err)
	}
}

// 造一个比限额大的日志，确认只给尾巴、而且第一行是整行。
func TestAPILogDownloadOnlyTail(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	old := db
	db = &Store{Sites: []Site{{ID: 1, Name: "sanyi", Domain: "sanyi.test"}}}
	defer func() { db = old }()

	// 大约 3MB：每行约 120 字节
	var sb strings.Builder
	for i := 0; i < 26000; i++ {
		fmt.Fprintf(&sb, "10.0.0.1 - - [16/Dec/2026:10:00:00 +0800] \"GET /page/%06d HTTP/1.1\" 200 1234 \"-\" \"curl\"\n", i)
	}
	p := filepath.Join(dir, "sanyi.log")
	if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/api/logs/download?site=sanyi&type=access&mb=1", nil)
	rec := httptest.NewRecorder()
	apiLogDownload(rec, req)
	res := rec.Result()
	if res.StatusCode != 200 {
		t.Fatalf("下载失败，状态 %d，body=%s", res.StatusCode, rec.Body.String())
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.Contains(cd, "sanyi-access-") || !strings.HasSuffix(cd, ".log\"") {
		t.Fatalf("文件名不对：%q", cd)
	}
	body := rec.Body.String()
	if int64(len(body)) > 1<<20+4096 {
		t.Fatalf("mb=1 却给了 %d 字节", len(body))
	}
	// 首行必须是完整的一行（从半行切进去的要被扔掉）
	first := body[:strings.IndexByte(body, '\n')]
	if !strings.HasPrefix(first, "10.0.0.1 - - [") || !strings.HasSuffix(first, "curl\"") {
		t.Fatalf("第一行是半截的：%q", first)
	}
	// 尾巴要在：最后一行必须是第 25999 条
	if !strings.Contains(body, "/page/025999") {
		t.Fatal("下载内容里没有最后一行")
	}
	// 老内容不该被整份拖下来
	if strings.Contains(body, "/page/000000") {
		t.Fatal("只该给尾巴，怎么把开头的行也给了")
	}
}

func TestAPILogDownloadMissingFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	old := db
	db = &Store{Sites: []Site{{ID: 1, Name: "sanyi"}}}
	defer func() { db = old }()

	req := httptest.NewRequest("GET", "/api/logs/download?site=sanyi&type=access", nil)
	rec := httptest.NewRecorder()
	apiLogDownload(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, "还没生成") {
		t.Fatalf("文件不在时应该说清楚，实际 %s", body)
	}
	if strings.Contains(body, "Content-Disposition") {
		t.Fatal("文件不在还给了下载头")
	}
}

func TestAPILogDownloadRejectsUnknownSite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	old := db
	db = &Store{}
	defer func() { db = old }()

	req := httptest.NewRequest("GET", "/api/logs/download?site=ghost&type=access", nil)
	rec := httptest.NewRecorder()
	apiLogDownload(rec, req)
	if !strings.Contains(rec.Body.String(), "台账里没有这个站") {
		t.Fatalf("不存在的站要拦下，实际 %s", rec.Body.String())
	}
}

// 站点名带穿越的不许拼出路径
func TestAPILogDownloadRejectsBadName(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANYI_SITE_LOG_DIR", dir)
	resetSiteLogState()
	defer resetSiteLogState()

	req := httptest.NewRequest("GET", "/api/logs/download?site=../etc/passwd&type=access", nil)
	rec := httptest.NewRecorder()
	apiLogDownload(rec, req)
	if strings.Contains(rec.Body.String(), "root:") {
		t.Fatal("穿越路径居然读到了系统文件")
	}
}
