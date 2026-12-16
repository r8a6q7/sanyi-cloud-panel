package main

// 站点日志：给每台站的 nginx 配置里写一份独立的访问日志和错误日志，
// 再在面板上开一个页面直接看，不用再登服务器 tail -f。
//
// 为什么不读 nginx 的全局日志：那里面所有站混在一起，多用户开着的时候
// 等于把别人的流量摊给站长看。按站分开写，边界才是清的。
//
// 默认目录跟网站根目录并列：/www/wwwroot -> /www/wwwlogs（宝塔也是这个位置，
// 从宝塔搬过来的用户找得着）。可以用 SANYI_SITE_LOG_DIR 指到别处。
//
// 权限口径：nginx 主进程是 root，日志文件由它创建并打开，worker 继承句柄再写，
// 所以目录本身 0755、属主 root 就够用，不需要给 www 用户写权限。

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// 一次最多往后读这么多：10MB 的日志只读尾巴，别把整台机的内存吃掉
	logTailMaxBytes = 256 * 1024
	// 页面上最多给这么多行，再多也看不清
	logTailMaxLines = 2000
)

var (
	siteLogOnce   sync.Once
	siteLogUsable bool
)

// siteLogDirPath 站点日志目录。
func siteLogDirPath() string {
	if v := strings.TrimSpace(os.Getenv("SANYI_SITE_LOG_DIR")); v != "" {
		return v
	}
	return filepath.Join(filepath.Dir(NginxWebRoot), "wwwlogs")
}

// siteLogReady 目录能不能用。只算一次：能建出来才算数。
// 建不出来就不能往配置里写日志路径——路径不存在 nginx -t 可能过、
// reload 时却打不开文件，整台机器的站一起起不来。
func siteLogReady() bool {
	siteLogOnce.Do(func() {
		dir := siteLogDirPath()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			siteLogUsable = false
			return
		}
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			siteLogUsable = false
			return
		}
		siteLogUsable = true
	})
	return siteLogUsable
}

// siteLogFile 站点在某个类型下的日志文件路径。名字先过 safeToken，防穿越。
func siteLogFile(name, kind string) (string, error) {
	if !safeToken(name) {
		return "", fmt.Errorf("站点名不合法")
	}
	if kind != "access" && kind != "error" {
		return "", fmt.Errorf("只支持 access 和 error 两种日志")
	}
	base := name + ".log"
	if kind == "error" {
		base = name + ".error.log"
	}
	return filepath.Join(siteLogDirPath(), base), nil
}

// logDirective nginx 配置里那两行。目录不可用、站点名不对就返回空串，
// 配置退回原样——宁可不记日志，也不能让站起不来。
func logDirective(name string) string {
	if !siteLogReady() {
		return ""
	}
	ap, err := siteLogFile(name, "access")
	if err != nil {
		return ""
	}
	ep, err := siteLogFile(name, "error")
	if err != nil {
		return ""
	}
	return "    access_log " + ap + ";\n" +
		"    error_log " + ep + " warn;\n"
}

// logTail 读日志尾巴。
//   - n：最多返回几行（1..logTailMaxLines）
//   - keyword：按子串过滤，空串不过滤（大小写不敏感）
//
// 返回的 truncated 表示"文件比我们读的那段更长"，页面上要提示只看到尾巴。
func logTail(path string, n int, keyword string) (lines []string, truncated bool, size int64, err error) {
	f, err := os.Open(path) // #nosec G304 -- path 由 siteLogFile 用校验过的站点名拼出，只在日志目录里
	if err != nil {
		return nil, false, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}
	if st.IsDir() {
		return nil, false, 0, fmt.Errorf("这是个目录，不是日志文件")
	}
	size = st.Size()
	if st.Size() == 0 {
		return []string{}, false, 0, nil
	}
	var start int64
	if st.Size() > logTailMaxBytes {
		start = st.Size() - logTailMaxBytes
		truncated = true
	}
	if _, err := f.Seek(start, 0); err != nil {
		return nil, false, size, err
	}
	buf := make([]byte, st.Size()-start)
	if _, err := io.ReadFull(f, buf); err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, false, size, err
	}
	if start > 0 {
		// 从半行开始读的：把第一行（可能是半截的）扔掉
		if i := strings.IndexByte(string(buf), '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	raw := strings.Split(strings.TrimRight(string(buf), "\r\n"), "\n")
	kw := strings.ToLower(strings.TrimSpace(keyword))
	out := make([]string, 0, n)
	for _, ln := range raw {
		if ln == "" {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(ln), kw) {
			continue
		}
		out = append(out, ln)
	}
	if len(out) > n {
		out = out[len(out)-n:]
		truncated = true
	}
	if out == nil {
		out = []string{}
	}
	return out, truncated, size, nil
}

// 站点日志相关的接口。都是只读，页面和接口都只给管理员：
// 日志里有访客 IP、请求地址，多用户场景下先不给站长开。

func apiLogFiles(w http.ResponseWriter, r *http.Request) {
	type item struct {
		Name       string `json:"name"`
		Domain     string `json:"domain"`
		AccessSize string `json:"access_size"`
		ErrorSize  string `json:"error_size"`
		HasAccess  bool   `json:"has_access"`
		HasError   bool   `json:"has_error"`
	}
	dir := siteLogDirPath()
	items := make([]item, 0, len(db.Sites))
	for _, s := range db.Sites {
		it := item{Name: s.Name, Domain: s.Domain}
		if ap, err := siteLogFile(s.Name, "access"); err == nil {
			if st, err := os.Stat(ap); err == nil && !st.IsDir() {
				it.HasAccess = true
				it.AccessSize = humanSize(st.Size())
			}
		}
		if ep, err := siteLogFile(s.Name, "error"); err == nil {
			if st, err := os.Stat(ep); err == nil && !st.IsDir() {
				it.HasError = true
				it.ErrorSize = humanSize(st.Size())
			}
		}
		items = append(items, it)
	}
	okJSON(w, map[string]any{
		"dir":   dir,
		"ready": siteLogReady(),
		"sites": items,
	}, "")
}

func apiLogRead(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("site"))
	kind := strings.TrimSpace(r.URL.Query().Get("type"))
	if kind == "" {
		kind = "access"
	}
	if name == "" {
		failJSON(w, "先选一个网站", 1)
		return
	}
	if !siteTokenExists(name) {
		failJSON(w, "台账里没有这个站", 1)
		return
	}
	lines := atoiSafe(r.URL.Query().Get("lines"), 200)
	if lines < 1 {
		lines = 200
	}
	if lines > logTailMaxLines {
		lines = logTailMaxLines
	}
	path, err := siteLogFile(name, kind)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	rows, truncated, size, err := logTail(path, lines, r.URL.Query().Get("q"))
	if err != nil {
		if os.IsNotExist(err) {
			okJSON(w, map[string]any{
				"ok": true, "lines": []string{}, "size": "", "truncated": false,
				"note": "这个站的日志文件还没生成。配置改过之后，等有访问进来了才会有内容。",
			}, "")
			return
		}
		failJSON(w, "日志读不出来："+err.Error(), 1)
		return
	}
	okJSON(w, map[string]any{
		"ok":        true,
		"lines":     rows,
		"size":      humanSize(size),
		"truncated": truncated,
	}, "")
}

// handleLogs 网站日志页。只给管理员看：日志里有访客 IP 和请求地址。
func handleLogs(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "logs", pageBase(r, "logs"))
}

// siteTokenExists 台账里有没有这个站（日志接口只认台账里的站名）。
func siteTokenExists(name string) bool {
	for _, s := range db.Sites {
		if s.Name == name {
			return true
		}
	}
	return false
}
