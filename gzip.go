package main

import (
	"compress/gzip"
	"net/http"
	"strconv"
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

// gzipWriter 在真正开始写正文之前决定压不压。
//
// 判断放在 WriteHeader 那一刻，而不是一进中间件就决定：那时候 handler 已经
// 把 Content-Type 设好了，才能分清是页面还是下载。
type gzipWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	decided bool
}

// gzipMinBytes 小于这个长度的响应不压。
//
// 压一压是有固定开销的：gzip 头、尾各十几个字节。几十字节的小响应（重定向页、
// 一句 {"code":0}）压完往往比原文还大——省流量变成多花钱。
const gzipMinBytes = 1024

// decide 真正决定这一次压不压，并且只决定一次。
func (w *gzipWriter) decide(compress bool, code int) {
	if w.decided {
		return
	}
	w.decided = true
	h := w.Header()
	// 下载和流式响应一律不压：附件本来就要原样落盘，日志流压了还要等缓冲。
	if compress &&
		h.Get("Content-Encoding") == "" &&
		h.Get("Content-Disposition") == "" &&
		compressibleType(h.Get("Content-Type")) {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		w.gz = gzip.NewWriter(w.ResponseWriter)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipWriter) WriteHeader(code int) {
	// 走到这里还知道长度的（handler 自己设了 Content-Length），小了就不压。
	size := w.Header().Get("Content-Length")
	small := false
	if n, err := strconv.Atoi(size); err == nil && n < gzipMinBytes {
		small = true
	}
	w.decide(!small, code)
}

func (w *gzipWriter) Write(p []byte) (int, error) {
	if !w.decided {
		// handler 没显式设类型时按内容猜一个（Go 自己也会这么干，只是在那之前我们就得决定压不压）。
		if w.Header().Get("Content-Type") == "" && len(p) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.decide(len(p) >= gzipMinBytes, http.StatusOK)
	}
	if w.gz != nil {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// Flush 透传到底层：上传进度、长任务输出这类边跑边发的地方不能被这层壳卡住。
func (w *gzipWriter) Flush() {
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
		if gw.gz != nil {
			_ = gw.gz.Close()
		}
	})
}
