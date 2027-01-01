package panel

// 站点日志：给每台站的 nginx 配置里写一份独立的访问日志和错误日志，
// 再在面板上开一个页面直接看，不用再登服务器 tail -f。
//
// 为什么不读 nginx 的全局日志：那里面所有站混在一起，多用户开着的时候
// 等于把别人的流量摊给站长看。按站分开写，边界才是清的。
//
// 默认目录跟网站根目录并列：/www/wwwroot -> /www/wwwlogs（旧面板也是这个位置，
// 从其他面板搬过来的用户找得着）。可以用 SANYI_SITE_LOG_DIR 指到别处。
//
// 权限口径：nginx 主进程是 root，日志文件由它创建并打开，worker 继承句柄再写，
// 所以目录本身 0755、属主 root 就够用，不需要给 www 用户写权限。

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	// 一次最多往后读这么多：10MB 的日志只读尾巴，别把整台机的内存吃掉
	logTailMaxBytes = 256 * 1024
	// 页面上最多给这么多行，再多也看不清
	logTailMaxLines = 2000
	// 下载默认给最近这么多 MB，最多给到 logDownloadMaxMB
	logDownloadMB    = 20
	logDownloadMaxMB = 100
	// 一个站最多留几份轮转文件、每份多大：改这里要同步改 logrotate 配置文本
	logrotateKeep  = 7
	logrotateSizeM = 100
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
	if kind != "access" && kind != "error" && kind != "php" {
		return "", fmt.Errorf("只支持 access、error、php 三种日志")
	}
	// PHP 自己的报错：只有独立运行身份的站才有单独一份。共用身份的站，
	// PHP 报错写进 php-fpm 的全局文件，那里面混着别人的站，不能摊给站长看。
	if kind == "php" {
		if !sisoInstalled(name) {
			return "", fmt.Errorf("这个站跟别的站共用一个运行身份，它的 PHP 报错写在服务器全局日志里，面板不拿出来看（那里面混着别人的站）。想让每个站的报错各记各的，建站时勾上「独立运行身份」")
		}
		return sisoSitePHPErrorLog(name), nil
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

// logTail 读日志尾巴（不带状态码筛选），内部转给 logTailFilter。
func logTail(path string, n int, keyword string) (lines []string, truncated bool, size int64, err error) {
	return logTailFilter(path, n, keyword, "")
}

// logTailFilter 读日志尾巴。
//   - n：最多返回几行（1..logTailMaxLines）
//   - keyword：按子串过滤，空串不过滤（大小写不敏感）
//   - status：按响应状态码过滤，空串不过滤；可选 "2xx"/"3xx"/"4xx"/"5xx"，
//     以及 "bad"（4xx+5xx，页面上叫「只看有问题的」）。
//     非访问日志（错误日志、PHP 报错）没有状态码字段，那里 status 一律当空串。
//
// 返回的 truncated 表示"文件比我们读的那段更长"，页面上要提示只看到尾巴。
func logTailFilter(path string, n int, keyword, status string) (lines []string, truncated bool, size int64, err error) {
	f, err := os.Open(path) // #nosec G304,G703 -- path 由 siteLogFile 用校验过的站点名拼出，只在日志目录里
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
	stWant := normalizeLogStatus(status)
	out := make([]string, 0, n)
	for _, ln := range raw {
		if ln == "" {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(ln), kw) {
			continue
		}
		if stWant != "" && !logStatusMatch(ln, stWant) {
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

// ---------- 按状态码筛 ----------
//
// nginx 的访问日志一行长这样（combined 格式）：
//
//	1.2.3.4 - - [31/Dec/2026:14:00:00 +0800] "GET /a HTTP/1.1" 200 123 "-" "UA"
//
// 状态码在"请求行"那个引号之后的第一段。用正则认，别按空格切：
// 请求行里的 URL 可能带空格（编码过的不算，但 UA 里空格一大堆）。

var reLogStatus = regexp.MustCompile(`"\s+([1-5][0-9]{2})\s+[0-9-]+`)

// normalizeLogStatus 把页面传来的值收成白名单，认不出来的一律当"不过滤"。
func normalizeLogStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "2xx", "3xx", "4xx", "5xx":
		return strings.ToLower(strings.TrimSpace(s))
	case "bad", "err", "error":
		return "bad"
	}
	return ""
}

// logStatusMatch 这一行是不是要的状态码段。
func logStatusMatch(line, want string) bool {
	m := reLogStatus.FindStringSubmatch(line)
	if len(m) < 2 {
		// 认不出状态码（不是访问日志，或者格式被改过）：要筛选时就不算命中，
		// 免得混进一堆不知道是什么的行。
		return false
	}
	code := m[1]
	switch want {
	case "bad":
		return code[0] == '4' || code[0] == '5'
	default:
		return want == code[:1]+"xx"
	}
}

// logStatusCount 统计一串日志里各状态码段的行数，给页面提示"这段里有什么"。
func logStatusCount(lines []string) map[string]int {
	got := map[string]int{"2xx": 0, "3xx": 0, "4xx": 0, "5xx": 0}
	for _, ln := range lines {
		if m := reLogStatus.FindStringSubmatch(ln); len(m) >= 2 {
			got[m[1][:1]+"xx"]++
		}
	}
	return got
}

// 站点日志相关的接口。都是只读，页面和接口都只给管理员：
// 日志里有访客 IP、请求地址，多用户场景下先不给站长开。

func apiLogFiles(w http.ResponseWriter, r *http.Request) {
	type item struct {
		Name       string `json:"name"`
		Domain     string `json:"domain"`
		AccessSize string `json:"access_size"`
		ErrorSize  string `json:"error_size"`
		PHPSize    string `json:"php_size"`
		HasAccess  bool   `json:"has_access"`
		HasError   bool   `json:"has_error"`
		HasPHP     bool   `json:"has_php"`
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
		if pp, err := siteLogFile(s.Name, "php"); err == nil {
			if st, err := os.Stat(pp); err == nil && !st.IsDir() {
				it.HasPHP = true
				it.PHPSize = humanSize(st.Size())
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
	// 状态码只有访问日志有；错误日志、PHP 报错里没有这个字段，传了也当没传。
	status := ""
	if kind == "access" {
		status = normalizeLogStatus(r.URL.Query().Get("status"))
	}
	rows, truncated, size, err := logTailFilter(path, lines, r.URL.Query().Get("q"), status)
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
	resp := map[string]any{
		"ok":        true,
		"lines":     rows,
		"size":      humanSize(size),
		"truncated": truncated,
		"status":    status,
	}
	// 筛完一行都没有的时候，最想知道的是"到底有没有问题"。
	// 这里再读一遍（还是只读尾巴 256KB）给个分布，省得人自己一项项去点。
	if len(rows) == 0 && kind == "access" {
		if all, _, _, err2 := logTailFilter(path, logTailMaxLines, "", ""); err2 == nil && len(all) > 0 {
			c := logStatusCount(all)
			resp["count"] = c
			resp["hint"] = fmt.Sprintf("这段日志里：正常打开 %d 行、跳转 %d 行、打不开 %d 行、程序出错 %d 行。",
				c["2xx"], c["3xx"], c["4xx"], c["5xx"])
		}
	}
	okJSON(w, resp, "")
}

// handleLogs 网站日志页。只给管理员看：日志里有访客 IP 和请求地址。
func handleLogs(w http.ResponseWriter, r *http.Request) {
	renderPage(w, "logs", pageBase(r, "logs"))
}

// siteTokenExists 台账里有没有这个站（日志接口只认台账里的站名）。
func siteTokenExists(name string) bool {
	if db == nil {
		return false
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return true
		}
	}
	return false
}

// ---------- 日志轮转 ----------
//
// 不轮转的日志是会咬人的：nginx 一天写几百 MB，半年后把磁盘撑满，
// 数据库写不进、证书续不了、网站全挂，而且最难查——凶手就是日志自己。
// 这里写一份系统 logrotate 规则，交给机器每天自己转，面板不用常驻盯着。

const logrotateMarker = "# 三亿控云自动生成：站点日志轮转（改了会被覆盖）"

func logrotateConfPath() string { return "/etc/logrotate.d/sanyi-panel-sites" }

// logrotateConfText 生成轮转规则。目录跟着 SANYI_SITE_LOG_DIR 走。
func logrotateConfText() string {
	return logrotateMarker + "\n" +
		siteLogDirPath() + "/*.log {\n" +
		"    daily\n" +
		// maxsize 而不是 size：size 会让 daily 失效（不满就永不轮转），
		// 日志能攒成一个巨无霸；maxsize 是"到点也转、超限也转"。
		"    maxsize " + itoa(logrotateSizeM) + "M\n" +
		"    rotate " + itoa(logrotateKeep) + "\n" +
		"    missingok\n" +
		"    notifempty\n" +
		"    compress\n" +
		"    delaycompress\n" +
		"    copytruncate\n" +
		"}\n" +
		// 隔离站的 PHP 报错也是日志，也会长。一个死循环的插件能把 php-error.log
		// 写到几个 G——同样是日志把盘撑满、数据库写不进、站全挂，凶手是自己。
		// 单独一段：上限小一些（PHP 报错本来就不该多，多了是病），
		// copytruncate 照旧：PHP 是 append 打开的，不能靠重启 php-fpm 换文件。
		sisoLogRoot + "/*/php-error.log {\n" +
		"    daily\n" +
		"    maxsize 20M\n" +
		"    rotate " + itoa(logrotateKeep) + "\n" +
		"    missingok\n" +
		"    notifempty\n" +
		"    compress\n" +
		"    delaycompress\n" +
		"    copytruncate\n" +
		"}\n"
}

// ensureLogrotateConf 把规则摆到位。写不进去不算错（非 root、只读系统目录
// 都可能失败），只记一笔日志，站点该开还开。
func ensureLogrotateConf() error {
	p := logrotateConfPath()
	want := logrotateConfText()
	if b, err := os.ReadFile(p); err == nil && string(b) == want { // #nosec G304 -- 固定系统路径
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(want), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ---------- 下载 ----------

// apiLogDownload 把日志下下来。只给最近这么多 MB，不让人一不小心拖一个
// 几个 G 的文件。不用打成压缩包：传输本身是压缩的，浏览器拿到手还是
// .log，双击就能看、能发给别人，少一道解压的麻烦。
func apiLogDownload(w http.ResponseWriter, r *http.Request) {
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
	path, err := siteLogFile(name, kind)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	f, err := os.Open(path) // #nosec G304,G703 -- 路径由 siteLogFile 拼出，只在日志目录里
	if err != nil {
		if os.IsNotExist(err) {
			failJSON(w, "这个站的日志文件还没生成，等有访问进来了再下", 1)
			return
		}
		failJSON(w, "日志打不开："+err.Error(), 1)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		failJSON(w, "这个路径不是日志文件", 1)
		return
	}
	mb := atoiSafe(r.URL.Query().Get("mb"), logDownloadMB)
	if mb < 1 {
		mb = 1
	}
	if mb > logDownloadMaxMB {
		mb = logDownloadMaxMB
	}
	limit := int64(mb) << 20
	start := st.Size() - limit
	if start < 0 {
		start = 0
	}
	var reader io.Reader = f
	if start > 0 {
		if _, err := f.Seek(start, 0); err != nil {
			failJSON(w, "日志读不动："+err.Error(), 1)
			return
		}
		// 从半行切进来的那段扔掉，别让文件第一行是个残句
		br := bufio.NewReaderSize(f, 64<<10)
		if _, err := br.ReadString('\n'); err != nil && err != io.EOF {
			failJSON(w, "日志读不动："+err.Error(), 1)
			return
		}
		reader = br
	}
	// 文件名只用英文：HTTP 头里放中文会乱码，浏览器认不出扩展名。
	// 站名本身已经过 safeToken，是纯 ASCII。
	fname := name + "-" + kind + "-" + strings.ReplaceAll(now()[:10], "-", "") + ".log"
	fname = strings.ReplaceAll(fname, " ", "")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+fname+"\"")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, reader)
}
