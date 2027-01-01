package panel

import (
	"compress/gzip"
	"net/http"
	"strings"
)

// compressibleType 哪些响应正文值得压。
//
// 只列文本类。图片、字体、视频、安装包本身已经是压缩过的，再过一遍 gzip
// 体积不会变小，只是白烧 CPU——小机器上这个代价比省下的流量还贵。
func compressibleType(ct string) bool {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	switch strings.ToLower(strings.TrimSpace(ct)) {
	case "text/html", "text/css", "text/plain", "text/xml",
		"application/javascript", "text/javascript",
		"application/json", "application/xml", "image/svg+xml",
		"application/manifest+json", "application/rss+xml", "application/atom+xml":
		return true
	}
	return false
}

// gzipMinBytes 小于这个长度的响应不压。
//
// 压一压是有固定开销的：gzip 头、尾各十几个字节。几十字节的小响应（重定向页、
// 一句 {"code":0}）压完往往比原文还大——省流量变成多花钱。
const gzipMinBytes = 1024

// gzipWriter：先攒一点正文，攒够了再决定压不压。
//
// 为什么不能一进门就决定，也不能在 WriteHeader 那一刻决定：
//   - 模板渲染是大块、分多次 Write 出来的，第一块多大说不准；
//   - 302 跳转页、一句 {"code":0} 这类小响应常常不带 Content-Length，按头判就会把小东西也压了，
//     gzip 头尾一加反而比原文更大，省流量变成多花钱。
//
// 所以先按内容类型筛一遍，能压的先攒到 gzipMinBytes；攒够了开始压，攒不够就原样发。
type gzipWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	buf     []byte
	code    int
	decided bool // 响应头已经发出去了
}

// pushHeader 把攒着的头和体一次发出去（不压的路径）。
func (w *gzipWriter) pushHeader() {
	if w.decided {
		return
	}
	w.decided = true
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.code)
}

// uncompressible 按头判断这条响应是不是压根不用考虑压缩（下载、图片、已有编码）。
func (w *gzipWriter) uncompressible() bool {
	h := w.Header()
	return h.Get("Content-Encoding") != "" ||
		h.Get("Content-Disposition") != "" ||
		!compressibleType(h.Get("Content-Type"))
}

func (w *gzipWriter) WriteHeader(code int) {
	// 只记下状态码，等正文来了再一起发——中间还可能改头。
	if w.decided || w.code != 0 {
		return
	}
	w.code = code
}

func (w *gzipWriter) Write(p []byte) (int, error) {
	if w.decided {
		if w.gz != nil {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	if w.Header().Get("Content-Type") == "" && len(p) > 0 {
		w.Header().Set("Content-Type", http.DetectContentType(p))
	}
	if w.uncompressible() {
		w.pushHeader()
		return w.ResponseWriter.Write(p)
	}

	w.buf = append(w.buf, p...)
	if len(w.buf) < gzipMinBytes {
		// 还不够，先攒着。handler 认为写成功了（确实是暂存）。
		return len(p), nil
	}

	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	w.gz = gzip.NewWriter(w.ResponseWriter)
	w.pushHeader()
	if _, err := w.gz.Write(w.buf); err != nil {
		return 0, err
	}
	n := len(w.buf)
	w.buf = nil
	return n, nil
}

// finish 在 handler 返回后收尾：攒得不够就不压，原样吐出去。
func (w *gzipWriter) finish() {
	if !w.decided {
		if w.Header().Get("Content-Type") == "" && len(w.buf) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(w.buf))
		}
		w.pushHeader()
		if len(w.buf) > 0 {
			_, _ = w.ResponseWriter.Write(w.buf)
			w.buf = nil
		}
		return
	}
	if w.gz != nil {
		_ = w.gz.Close()
	}
}

// Flush 透传到底层：上传进度、长任务输出这类边跑边发的地方不能被这层壳卡住。
// 一旦有人要 Flush，说明这是流式输出，攒着的字节立刻原样发掉，不再考虑压缩。
func (w *gzipWriter) Flush() {
	if !w.decided {
		w.pushHeader()
		if len(w.buf) > 0 {
			_, _ = w.ResponseWriter.Write(w.buf)
			w.buf = nil
		}
	}
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能找到底下的真家伙。
func (w *gzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// gzipText 给面板自己的响应压缩。
//
// 面板页面加静态资源一共 800 多 K，一次全新打开就要全下来；压完常见只剩两三成。
// 轻量服务器的带宽和流量都是花钱买的，这一层几乎不占 CPU，最划算。
//
// 只对明确说"我能解压"的客户端压，并且带 Range 的请求（断点续传、视频拖动）
// 不碰——压过的分片没法按字节范围拼回去。
func gzipText(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") || r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		next.ServeHTTP(gw, r)
		gw.finish()
	})
}
