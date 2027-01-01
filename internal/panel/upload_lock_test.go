package panel

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// gatedReader 先吐 gateAt 个字节，然后卡在闸门上等着。
// 用它模拟"传一个几十兆的包，传了一半"的那个瞬间。
type gatedReader struct {
	data   []byte
	off    int
	gateAt int
	gate   chan struct{}
	sent   *int64
}

func (g *gatedReader) Read(p []byte) (int, error) {
	if g.off >= g.gateAt && g.gate != nil {
		<-g.gate
		g.gate = nil
	}
	if g.off >= len(g.data) {
		return 0, io.EOF
	}
	n := copy(p, g.data[g.off:])
	g.off += n
	if g.sent != nil {
		atomic.AddInt64(g.sent, int64(n))
	}
	return n, nil
}

func multipartBody(t *testing.T, site, fileName string, payload []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	boundary := "----sanyitest"
	w := func(s string) { buf.WriteString(s) }
	w("--" + boundary + "\r\n")
	w("Content-Disposition: form-data; name=\"path\"\r\n\r\n")
	w(site + "\r\n")
	w("--" + boundary + "\r\n")
	w(fmt.Sprintf("Content-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n", fileName))
	w("Content-Type: application/octet-stream\r\n\r\n")
	buf.Write(payload)
	w("\r\n--" + boundary + "--\r\n")
	return "multipart/form-data; boundary=" + boundary, buf.Bytes()
}

// 这条测试盯的是"传大文件不能再冻住全站"。
//
// 改造前：POST /api/files/upload 由 storeGuard 整段持全局写锁，
// 读几十兆请求体、写磁盘全在锁里，别的请求排队等着（实测传 30MB 时
// 一个普通页面等了 1837ms）。改造后：这条请求豁免全局锁，
// 台账只在最后记一条日志那一瞬间拿锁。
func TestUploadDoesNotHoldGlobalLock(t *testing.T) {
	web := testSite(t) // 里面有 mysite 这个站，db 也换成了干净的
	site := filepath.Join(web, "mysite")

	payload := make([]byte, 6<<20) // 6MB，足够撑出窗口
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	ctype, body := multipartBody(t, "mysite", "big.bin", payload)

	// 在文件内容中间设一道闸门：请求会卡在半路，正好用来观察锁的状态。
	gateAt := len(body) - len(payload)/2
	var sent int64
	gr := &gatedReader{data: body, gateAt: gateAt, gate: make(chan struct{}), sent: &sent}

	req := adminReq("POST", "/api/files/upload")
	req.Header.Set("Content-Type", ctype)
	req.Body = io.NopCloser(gr)

	done := make(chan struct{})
	rec := httptest.NewRecorder()
	go func() {
		h := storeGuard(http.HandlerFunc(apiFilesUpload))
		h.ServeHTTP(rec, req)
		close(done)
	}()

	// 等它真读到一半
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt64(&sent) >= int64(gateAt) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if atomic.LoadInt64(&sent) < int64(gateAt) {
		close(gr.gate)
		<-done
		t.Skip("请求体没读到闸门（这台机器太快/太慢），这次没量到窗口")
	}

	// 最硬的证据：传了一半的时候，全局写锁必须是空的
	if !storeMu.TryLock() {
		close(gr.gate)
		<-done
		t.Fatal("正在传文件，全局写锁却拿不到——说明读请求体还在锁里")
	}
	storeMu.Unlock()

	// 端到端再看一眼：这时候打开任意页面必须秒回
	page := storeGuard(http.HandlerFunc(func(w http.ResponseWriter, rr *http.Request) {}))
	start := time.Now()
	page.ServeHTTP(httptest.NewRecorder(), adminReq("GET", "/api/sites"))
	if cost := time.Since(start); cost > 800*time.Millisecond {
		close(gr.gate)
		<-done
		t.Fatalf("传文件时普通请求花了 %v，说明还被锁着", cost)
	}

	close(gr.gate)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("上传一直没结束")
	}

	// 传完得真落盘，操作日志也得记上（日志那一段是它自己拿锁的）
	if _, err := os.Stat(filepath.Join(site, "big.bin")); err != nil {
		t.Fatalf("文件没落盘：%v；响应=%s", err, rec.Body.String())
	}
	found := false
	for _, op := range db.Ops {
		if strings.Contains(op.Action, "上传") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("上传完了没记操作日志；响应=%s", rec.Body.String())
	}
}

// 覆盖上传时，旧文件要先挪进回收站——这一步会改台账。
// 这条请求既然不占全局锁，这里就必须自己拿锁，不然两个上传同时覆盖
// 就是往同一个 slice 里并发 append + save。
func TestUploadOverwriteStillGoesToTrash(t *testing.T) {
	web := testSite(t)
	site := filepath.Join(web, "mysite")

	upload := func(payload []byte) *httptest.ResponseRecorder {
		ctype, body := multipartBody(t, "mysite", "same.txt", payload)
		req := adminReq("POST", "/api/files/upload")
		req.Header.Set("Content-Type", ctype)
		req.Header.Set("X-Sanyi-Overwrite", "1")
		req.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		apiFilesUpload(rec, req)
		return rec
	}

	upload([]byte("第一版"))
	if n := len(db.Trash); n != 0 {
		t.Fatalf("第一次传不该有回收站记录，现在是 %d 条", n)
	}
	upload([]byte("第二版"))
	if n := len(db.Trash); n != 1 {
		t.Fatalf("覆盖上传后回收站应该有 1 条，现在是 %d 条", n)
	}
	got, err := os.ReadFile(filepath.Join(site, "same.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "第二版" {
		t.Fatalf("覆盖后内容不对：%q", got)
	}
}

// 上传、解压这两条必须在 pathSelfLocked 名单里，而且 apiAuth 拿到标记后
// 读台账要自己拿锁——不然豁免了全局锁就是裸奔读 map。
func TestUploadUnzipSelfLocked(t *testing.T) {
	for _, p := range []string{"/api/files/upload", "/api/files/unzip"} {
		if !pathSelfLocked(http.MethodPost, p) {
			t.Fatalf("%s 应该自己管锁（否则慢活在全局写锁里，全站陪着转圈）", p)
		}
	}
	if pathSelfLocked(http.MethodGet, "/api/files/upload") {
		t.Fatal("只豁免 POST，别把 GET 也放开")
	}
	// 标记在 context 里，apiAuth 靠它决定要不要自己加读锁
	r := markSelfLocked(httptest.NewRequest(http.MethodPost, "/api/files/upload", nil))
	if !storeLockSelfManaged(r) {
		t.Fatal("标记没写进 context，apiAuth 会裸读台账")
	}
}
