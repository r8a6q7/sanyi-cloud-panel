package panel

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readAll(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读不到 %s：%v", p, err)
	}
	return string(b)
}

// 日志超过上限要换新文件，且旧内容不能丢。
func TestRotatingWriterRotates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "panel.log")
	w := newRotatingFileWriter(p, 100, 2)
	if w == nil {
		t.Fatal("本该能建出来")
	}
	defer func() { _ = w.f.Close() }()

	first := strings.Repeat("A", 60)
	if _, err := w.Write([]byte(first)); err != nil {
		t.Fatalf("第一次写失败：%v", err)
	}
	// 第二笔 60 字节：60+60 > 100，应该先轮转
	second := strings.Repeat("B", 60)
	if _, err := w.Write([]byte(second)); err != nil {
		t.Fatalf("第二次写失败：%v", err)
	}
	if got := readAll(t, p); got != second {
		t.Fatalf("当前日志内容不对：%q", got)
	}
	if got := readAll(t, p+".1"); got != first {
		t.Fatalf("轮转出来的 .1 内容不对：%q", got)
	}
}

// keep=2 时只留两份，第三份必须被删掉，不能越滚越多。
func TestRotatingWriterKeepsOnlyTwo(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "panel.log")
	w := newRotatingFileWriter(p, 50, 2)
	if w == nil {
		t.Fatal("本该能建出来")
	}
	defer func() { _ = w.f.Close() }()

	for i := 0; i < 5; i++ {
		if _, err := w.Write([]byte(strings.Repeat(string(rune('A'+i)), 40))); err != nil {
			t.Fatalf("第 %d 次写失败：%v", i, err)
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 2 {
		names := []string{}
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("写过 5 轮后应该只剩 2 个文件，实际 %d 个：%v", len(ents), names)
	}
}

// keep=3 时多留一份，轮转后 .2 也要出现。
func TestRotatingWriterKeepThree(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "panel.log")
	w := newRotatingFileWriter(p, 30, 3)
	if w == nil {
		t.Fatal("本该能建出来")
	}
	defer func() { _ = w.f.Close() }()

	for i := 0; i < 4; i++ {
		if _, err := w.Write([]byte(strings.Repeat(string(rune('1'+i)), 25))); err != nil {
			t.Fatalf("第 %d 次写失败：%v", i, err)
		}
	}
	for _, name := range []string{"panel.log", "panel.log.1", "panel.log.2"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("应该存在 %s：%v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "panel.log.3")); err == nil {
		t.Fatal("keep=3 不该出现 panel.log.3")
	}
}

// 目录建不出来时返回 nil，调用方好退回去只写标准错误。
func TestRotatingWriterBadPath(t *testing.T) {
	// 拿一个确定不是目录的东西当父目录
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := newRotatingFileWriter(filepath.Join(f, "panel.log"), 100, 2); w != nil {
		t.Fatal("父路径是文件时不该建出写入器")
	}
}

// 崩了也要让用户有东西可复制：接口请求回 JSON 带错误码，页面请求回带按钮的 HTML。
func TestRecoverPanicHTTPEndToEnd(t *testing.T) {
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	feedbackMu.Lock()
	feedbackEvents = nil
	feedbackMu.Unlock()

	boom := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic("测试崩溃") })
	h := recordErrors(recoverPanic(boom))

	// 1) 接口请求
	req := httptest.NewRequest("GET", "/api/sites/1/info", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("接口崩溃该回 500，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "code") || !strings.Contains(body, "错误码") {
		t.Fatalf("接口崩溃的回复里没带错误码：%s", body)
	}

	// 2) 页面请求
	req2 := httptest.NewRequest("GET", "/sites/1", nil)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("页面崩溃该回 500，实际 %d", rec2.Code)
	}
	page := rec2.Body.String()
	if !strings.Contains(page, "复制反馈信息") || !strings.Contains(page, "这串码") {
		t.Fatalf("崩溃页里该有错误码和复制按钮：%s", page)
	}

	// 3) 崩过就该记一笔，且带堆栈
	evs := feedbackSnapshot()
	if len(evs) == 0 || !evs[0].Panic || evs[0].Stack == "" {
		t.Fatalf("崩溃没记进台账或没留堆栈：%+v", evs)
	}
}
