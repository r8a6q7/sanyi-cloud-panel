package panel

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	mirrorModeS3 = "s3"

	s3DefaultRegion = "us-east-1"
	// 备份包几十上百兆、上行慢的机器几分钟很正常，给足时间；但绝不无限等。
	s3Timeout = 30 * time.Minute
	// 一次列 1000 个（S3 上限），够用；多了靠翻页
	s3ListPage = 1000
)

// s3Client 一个已经填好料的客户端。不落盘、不含全局状态，方便测试。
type s3Client struct {
	endpoint  *url.URL // 只有 scheme + host（+ 可能的端口），不带路径
	bucket    string
	region    string
	accessKey string
	secretKey string
	pathStyle bool   // true = 桶放在路径里（MinIO 这类），false = 桶放在域名前面
	basePath  string // 地址里带的子路径（自建反代挂 /s3 这类），一般是空
	http      *http.Client
	now       func() time.Time
}

type s3Object struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	Size         int64  `xml:"Size"`
}

type s3ListResult struct {
	Contents              []s3Object `xml:"Contents"`
	IsTruncated           bool       `xml:"IsTruncated"`
	NextContinuationToken string     `xml:"NextContinuationToken"`
}

// s3BucketRe 桶名规则（S3 通用）：3~63 位，小写字母数字和点横线，不能像 IP。
var s3HostLikeIP = func(h string) bool { return net.ParseIP(h) != nil }

// newS3Client 把配置变成客户端，顺手把明显不对的拦住。
func newS3Client(cfg mirrorCfg) (*s3Client, error) {
	raw := strings.TrimSpace(cfg.S3Endpoint)
	if raw == "" {
		return nil, errors.New("对象存储地址没填：比如 oss-cn-beijing.aliyuncs.com 或 http://127.0.0.1:9000")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("对象存储地址看不懂：%s（只要域名或 IP:端口，别带桶名和路径）", cfg.S3Endpoint)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("对象存储地址只支持 http:// 或 https:// 开头")
	}
	// 地址里带子路径是允许的：有人的对象存储挂在自己的域名下 /s3 这种子路径里
	// （反向代理转发）。桶名还是单独一格，不要塞进地址。
	basePath := "/" + strings.Trim(u.Path, "/")
	if basePath == "/" {
		basePath = ""
	}
	bucket := strings.Trim(strings.TrimSpace(cfg.S3Bucket), "/")
	if bucket == "" {
		return nil, errors.New("桶名没填：对象存储里先建一个桶，把桶名填进来")
	}
	if len(bucket) < 3 || len(bucket) > 63 || strings.HasPrefix(bucket, ".") || strings.HasSuffix(bucket, ".") ||
		strings.Contains(bucket, "..") || s3HostLikeIP(bucket) {
		return nil, fmt.Errorf("桶名看着不对：%s（3~63 位，小写字母、数字、点、横线，不能是 IP 的样子）", bucket)
	}
	for _, r := range bucket {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-'
		if !ok {
			return nil, fmt.Errorf("桶名里不能有 %q：只能用 3~63 位小写字母、数字、点、横线", r)
		}
	}
	ak := strings.TrimSpace(cfg.S3AccessKey)
	sk := strings.TrimSpace(cfg.S3SecretKey)
	if ak == "" || sk == "" {
		return nil, errors.New("Access Key / Secret Key 没填全：对象存储的密钥页上能看到这两个")
	}
	region := strings.TrimSpace(cfg.S3Region)
	if region == "" {
		region = s3DefaultRegion
	}
	// 寻址方式：默认 auto —— 域名带点的（云厂商）用"桶在域名前"，IP/localhost 用"桶在路径里"。
	// MinIO 装在 IP 上只有路径式能用，云厂商两种都认，所以按这个规则走最省事。
	pathStyle := false
	switch cfg.S3Style {
	case "path":
		pathStyle = true
	case "host":
		pathStyle = false
	default:
		h := u.Hostname()
		pathStyle = s3HostLikeIP(h) || h == "localhost" || !strings.Contains(h, ".")
	}
	return &s3Client{
		endpoint:  &url.URL{Scheme: u.Scheme, Host: u.Host},
		bucket:    bucket,
		region:    region,
		accessKey: ak,
		secretKey: sk,
		pathStyle: pathStyle,
		basePath:  basePath,
		http:      &http.Client{Timeout: s3Timeout},
		now:       time.Now,
	}, nil
}

// objectURL 拼出这个对象的地址（桶在域名前，或桶在路径里）。
func (c *s3Client) objectURL(key string) (*url.URL, string) {
	u := &url.URL{Scheme: c.endpoint.Scheme, Host: c.endpoint.Host}
	host := c.endpoint.Host
	// Path 里放原样的键，转义交给 url.URL 自己做（EscapedPath 就是规范请求里的那串）。
	// 千万别在这里先转义一遍再塞进 Path：url 会把 % 再转成 %25，
	// 中文库名这类键就会传到 "wp-%25E5..." 这种错名字下，之后列不出、删不掉、拉不回。
	if c.pathStyle {
		u.Path = c.basePath + "/" + c.bucket
		if key != "" {
			u.Path += "/" + key
		}
	} else {
		host = c.bucket + "." + host
		u.Host = host
		u.Path = c.basePath + "/"
		if key != "" {
			u.Path += key
		}
	}
	return u, host
}

// do 发一个签好名的请求。payloadHash 是请求体的 sha256（空体就是 e3b0c4...）。
func (c *s3Client) do(method, key string, q url.Values, body io.Reader, size int64, payloadHash string) (*http.Response, error) {
	u, host := c.objectURL(key)
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequest(method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil || method == http.MethodPut {
		req.ContentLength = size
	}
	t := c.now().UTC()
	amzDate := t.Format("20060102T150405Z")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if body != nil || method == http.MethodPut {
		// 有些服务（MinIO 老版本）不加这个会拒 PUT；签名里不算它
		req.Header.Set("Content-Length", fmt.Sprintf("%d", size))
	}
	sig := c.signV4(req, u, host, payloadHash, amzDate)
	req.Header.Set("Authorization", sig)
	return c.http.Do(req) // #nosec G107 -- 地址由管理员在面板里填，只允许 http/https 的桶地址
}

// signV4 算 Authorization。公式全在这几行里，没有别的分支。
func (c *s3Client) signV4(req *http.Request, u *url.URL, host, payloadHash, amzDate string) string {
	day := amzDate[:8]
	scope := day + "/" + c.region + "/s3/aws4_request"

	// 规范请求：方法 / 路径 / 查询 / 头 / 签名头清单 / 请求体哈希
	canonicalURI := u.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := u.Query().Encode()
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalHeaders := "host:" + host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	canonical := req.Method + "\n" + canonicalURI + "\n" + canonicalQuery + "\n" +
		canonicalHeaders + "\n" + signedHeaders + "\n" + payloadHash

	hashed := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(hashed[:])

	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), day)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, toSign))

	return "AWS4-HMAC-SHA256 Credential=" + c.accessKey + "/" + scope +
		", SignedHeaders=" + signedHeaders + ", Signature=" + sig
}

func hmacSHA256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// putFile 把一个本地文件传上去。先算哈希（S3 签名要），再流式发，不整包读进内存。
func (c *s3Client) putFile(localPath, key string) error {
	f, err := os.Open(localPath) // #nosec G304,G703 -- 本面板自己刚做好的备份文件
	if err != nil {
		return fmt.Errorf("读不到刚做好的备份：%v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("读不到刚做好的备份：%v", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("备份文件读不全：%v", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("备份文件重新读一遍失败：%v", err)
	}
	resp, err := c.do(http.MethodPut, key, nil, f, st.Size(), hex.EncodeToString(h.Sum(nil)))
	if err != nil {
		return fmt.Errorf("传不上去（连不上对象存储）：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("传不上去（对象存储回了 %d）：%s", resp.StatusCode, s3ErrText(resp))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// putBytes 传一小段内容——只用于"测试通不通"那一下。
func (c *s3Client) putBytes(key string, data []byte) error {
	sum := sha256.Sum256(data)
	resp, err := c.do(http.MethodPut, key, nil, bytes.NewReader(data), int64(len(data)), hex.EncodeToString(sum[:]))
	if err != nil {
		return fmt.Errorf("连不上对象存储：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("对象存储回了 %d：%s", resp.StatusCode, s3ErrText(resp))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// s3StyleOf 给页面回显寻址方式：没设过就是 auto。
func s3StyleOf(cfg mirrorCfg) string {
	if cfg.S3Style == "path" || cfg.S3Style == "host" {
		return cfg.S3Style
	}
	return "auto"
}

// getTo 从对象存储拉一份回来，落到本地文件（先写 .part 再改名）。
func (c *s3Client) getTo(key, localPath string) error {
	resp, err := c.do(http.MethodGet, key, nil, nil, 0, emptySHA256)
	if err != nil {
		return fmt.Errorf("拉不下来（连不上对象存储）：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("拉不下来（对象存储回了 %d）：%s", resp.StatusCode, s3ErrText(resp))
	}
	tmp := localPath + ".part"
	out, err := os.Create(tmp) // #nosec G304 -- 落到本机备份目录，文件名来自对象键的末段
	if err != nil {
		return fmt.Errorf("本地备份目录写不进去：%v", err)
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("下到一半断了：%v", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("下载完落盘失败：%v", err)
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, localPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("落到本地备份目录时出错：%v", err)
	}
	return nil
}

// list 列出这个前缀下的对象（自动翻页）。
func (c *s3Client) list(prefix string) ([]s3Object, error) {
	var out []s3Object
	token := ""
	for i := 0; i < 50; i++ { // 5 万个对象封顶，再多也不是备份目录该有的样子
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", prefix)
		q.Set("max-keys", fmt.Sprint(s3ListPage))
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.do(http.MethodGet, "", q, nil, 0, emptySHA256)
		if err != nil {
			return nil, fmt.Errorf("列不出对象存储里的文件：%v", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("列不出对象存储里的文件（回了 %d）：%s", resp.StatusCode, s3ErrTextBody(resp.StatusCode, raw))
		}
		var lr s3ListResult
		if err := xml.Unmarshal(raw, &lr); err != nil {
			return nil, fmt.Errorf("对象存储回的清单看不懂：%v", err)
		}
		out = append(out, lr.Contents...)
		if !lr.IsTruncated || lr.NextContinuationToken == "" {
			break
		}
		token = lr.NextContinuationToken
	}
	return out, nil
}

// deleteKey 删一个对象。
func (c *s3Client) deleteKey(key string) error {
	resp, err := c.do(http.MethodDelete, key, nil, nil, 0, emptySHA256)
	if err != nil {
		return fmt.Errorf("删不掉（连不上对象存储）：%v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("删不掉（对象存储回了 %d）", resp.StatusCode)
	}
	return nil
}

// s3ErrText 把对象存储回的错翻译成一句能看的话（S3 的错都是 XML，里面 <Message> 有用）。
func s3ErrText(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return s3ErrTextBody(resp.StatusCode, raw)
}

func s3ErrTextBody(code int, raw []byte) string {
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := xml.Unmarshal(raw, &e); err == nil && e.Code != "" {
		hint := s3ErrHint(e.Code)
		if hint != "" {
			return e.Code + "：" + hint
		}
		return e.Code + "：" + e.Message
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200]
	}
	if s == "" {
		s = http.StatusText(code)
	}
	return s
}

// s3ErrHint 高频错误的成因直接说白，省得用户去搜错误码。
func s3ErrHint(code string) string {
	switch code {
	case "SignatureDoesNotMatch":
		return "密钥不对（或者 Secret Key 复制多了空格/换行）。去对象存储的密钥页重新对一遍"
	case "InvalidAccessKeyId":
		return "Access Key 不存在，可能被删了或者填错了"
	case "AccessDenied":
		return "这对密钥没有这个桶的读写权限。到对象存储的控制台给这个账号（或这个桶的策略）开读写"
	case "NoSuchBucket":
		return "桶不存在，桶名或地域找错了"
	case "AuthorizationHeaderMalformed":
		return "地域（Region）填得跟桶实际所在地域不一致"
	case "RequestTimeTooSkewed":
		return "本机时间跟对象存储差太多（超过 15 分钟），先把服务器时间校准"
	case "PermanentRedirect":
		return "这个桶不在你填的地域，或者该用另一种寻址方式（换「寻址方式」再试）"
	}
	return ""
}

// ---------- 与备份流程对接 ----------

// s3PrefixOf 归一前缀：去掉两头斜杠，空的不加。
func s3PrefixOf(cfg mirrorCfg) string {
	return strings.Trim(strings.TrimSpace(cfg.S3Prefix), "/")
}

func s3Join(parts ...string) string {
	var out []string
	for _, p := range parts {
		p = strings.Trim(p, "/")
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

// s3KeyForPackage 整站备份包的键：<前缀>/<备份文件名>
func s3KeyForPackage(cfg mirrorCfg, localPath string) string {
	return s3Join(s3PrefixOf(cfg), filepath.Base(localPath))
}

// s3KeyForDB 数据库导出的键：<前缀>/databases/<库名>/<文件名>，跟另外两种去处保持一个层级
func s3KeyForDB(cfg mirrorCfg, dbName, localPath string) string {
	return s3Join(s3PrefixOf(cfg), "databases", dbName, filepath.Base(localPath))
}

// mirrorPushS3 传一份整站备份，并按份数删最老的。
func mirrorPushS3(cfg mirrorCfg, localPath string) error {
	c, err := newS3Client(cfg)
	if err != nil {
		return err
	}
	key := s3KeyForPackage(cfg, localPath)
	if err := c.putFile(localPath, key); err != nil {
		return err
	}
	// 清理失败不算这次备份失败：东西已经上去了，多留几份顶多占点空间
	_ = s3PrunePrefix(c, s3Join(s3PrefixOf(cfg), ""), cfg.Keep, "")
	return nil
}

// dbMirrorPushS3 传一份数据库导出，并按份数删最老的。
func dbMirrorPushS3(cfg mirrorCfg, localPath, dbName string, keep int) error {
	c, err := newS3Client(cfg)
	if err != nil {
		return err
	}
	if keep < 1 {
		keep = 1
	}
	key := s3KeyForDB(cfg, dbName, localPath)
	if err := c.putFile(localPath, key); err != nil {
		return err
	}
	_ = s3PrunePrefix(c, s3Join(s3PrefixOf(cfg), "databases", dbName), keep, "")
	return nil
}

// s3PrunePrefix 只留最近 keep 份。只删名字符合自己规则的对象——
// 桶里别人放的东西（哪怕在同一个前缀下）一律不碰，这是底线。
func s3PrunePrefix(c *s3Client, prefix string, keep int, onlySuffix string) error {
	if keep <= 0 {
		return nil
	}
	prefix = strings.Trim(prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	objs, err := c.list(prefix)
	if err != nil {
		return err
	}
	var mine []s3Object
	for _, o := range objs {
		name := strings.TrimPrefix(o.Key, prefix)
		if strings.Contains(name, "/") {
			continue // 子目录里的不归这一层管
		}
		if onlySuffix != "" && !strings.HasSuffix(name, onlySuffix) {
			continue
		}
		if !s3LooksLikeOurs(name) {
			continue
		}
		mine = append(mine, o)
	}
	if len(mine) <= keep {
		return nil
	}
	// 名字里带时间戳，按名字倒序就是按时间倒序
	sort.Slice(mine, func(i, j int) bool { return mine[i].Key > mine[j].Key })
	for _, o := range mine[keep:] {
		if err := c.deleteKey(o.Key); err != nil {
			return err
		}
	}
	return nil
}

// s3LooksLikeOurs 认得出哪些是我们自己放上去的：
// 整站包 backup-20060102-150405.tar.gz、数据库导出 <库名>-20060102-150405.sql。
func s3LooksLikeOurs(name string) bool {
	if strings.HasPrefix(name, "backup-") && strings.HasSuffix(name, ".tar.gz") {
		return true
	}
	if strings.HasSuffix(name, ".sql") && strings.Contains(name, "-") {
		return true
	}
	return false
}

// 导入备份包：把「备份」变成「搬家」。
// 这里做三件事：先预检（不通过就一步都不动）、再逐项落地、最后逐项报结果。
// 回退策略是「不回退」：已经成功的项保留，失败的逐条列出来。
// 原因很实在——中途整体回滚会把用户新机上原本好好的东西也卷进去，比留下半成品更糟。

// importIssue 预检结论。block 必须解决才能导，warn 是能导但要知道的坑。
type importIssue struct {
	Level string `json:"level"` // block / warn
	Text  string `json:"text"`
}

// importStep 执行结果，一项一行
type importStep struct {
	Kind string `json:"kind"` // site / db / cron
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Msg  string `json:"msg"`
}

func importDir(token string) string {
	return filepath.Join(DataDir, "import", safeFileBase(token))
}

// sweepImportDirs 清掉 24 小时前没走完的导入临时目录。
// 用户传了包、看完预检的冲突提示就走了，或者干脆关掉了页面，
// 这些目录会一直留在盘上（一个包可能几百 MB），不清就等着磁盘满。
func sweepImportDirs() {
	root := filepath.Join(DataDir, "import")
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cut := time.Now().Add(-24 * time.Hour)
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil || !info.ModTime().Before(cut) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, e.Name()))
	}
}

// apiBackupImportUpload 收包 → 解开 → 读清单 → 预检，一步不动真实环境。
func apiBackupImportUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<30)
	// 大包解析时标准库会在临时目录留副本，收完必须自己删
	defer multipartTempCleaner(r)
	file, hdr, err := r.FormFile("file")
	if err != nil || hdr == nil {
		failJSON(w, "没收到文件。选一个 .tar.gz 备份包再传", 1)
		return
	}
	defer file.Close()
	if hdr.Size > 1<<30 {
		failJSON(w, "包太大了（上限 1GB）", 1)
		return
	}

	sweepImportDirs()

	token := randomToken()
	dir := importDir(token)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		failJSON(w, "临时目录建不起来，看磁盘", 1)
		return
	}
	pkg := filepath.Join(dir, "pkg.tar.gz")
	out, err := os.Create(pkg) // #nosec G304 -- 备份包落点由数据目录 + 随机名组成，不含外部输入
	if err != nil {
		failJSON(w, "存包失败", 1)
		return
	}
	if _, err := io.Copy(out, file); err != nil {
		out.Close()
		_ = os.RemoveAll(dir)
		failJSON(w, "传一半断了，重传一次", 1)
		return
	}
	out.Close()

	xdir := filepath.Join(dir, "x")
	if _, err := extractTarGz(pkg, xdir, false); err != nil {
		_ = os.RemoveAll(dir)
		// 不要一律说成"包坏了"：空间不够、文件太多，这些原因用户能自己处理，
		// 糊成一句"解不开"等于让人白折腾。
		failJSON(w, "这个包没法解开："+err.Error(), 1)
		return
	}
	// 解开就把包删掉：留着它等于同一份数据占两倍磁盘
	_ = os.Remove(pkg)
	man, err := readManifest(xdir)
	if err != nil {
		_ = os.RemoveAll(dir)
		failJSON(w, err.Error(), 1)
		return
	}
	issues := precheckImport(man, xdir)
	canRun := true
	for _, it := range issues {
		if it.Level == "block" {
			canRun = false
		}
	}
	okJSON(w, map[string]any{
		"token": token, "manifest": man, "issues": issues, "can_run": canRun,
	}, "")
}

// readManifest 清单读不出来就不许往下走：没有清单，包里到底有什么全靠猜。
func readManifest(xdir string) (*backupManifest, error) {
	p := filepath.Join(xdir, "manifest.json")
	raw, err := os.ReadFile(p) // #nosec G304 -- 读取的是刚由本程序写出的备份包
	if err != nil {
		return nil, fmt.Errorf("包里没有 manifest.json。这可能是旧版本做的包，或者不是备份包")
	}
	var man backupManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return nil, fmt.Errorf("manifest.json 读不出来，包可能坏了")
	}
	if man.Kind != "full" && man.Kind != "selective" {
		return nil, fmt.Errorf("清单格式不认识（kind=%s）", man.Kind)
	}
	return &man, nil
}

// precheckImport 预检：能不能导、导了要注意什么。只读，不动任何东西。
func precheckImport(man *backupManifest, xdir string) []importIssue {
	out := []importIssue{}

	// 站点：重名、域名撞车
	for _, s := range man.Sites {
		for _, ex := range db.Sites {
			if ex.Name == s.Name {
				out = append(out, importIssue{"block",
					fmt.Sprintf("网站名「%s」这台机器上已经有了，先改名或删掉再导", s.Name)})
			} else if s.Domain != "" && sameDomain(ex.Domain, s.Domain) {
				out = append(out, importIssue{"block",
					fmt.Sprintf("域名 %s 已经被本机的「%s」占用，两个站用同一个域名会互相抢请求", s.Domain, ex.Name)})
			}
		}
		if _, err := os.Stat(filepath.Join(xdir, "files", s.Name)); err != nil {
			out = append(out, importIssue{"block",
				fmt.Sprintf("包里没有「%s」的网站文件，导过去是个空站", s.Name)})
		}
		// PHP 版本：包里记了哪个版本，就要求新机有那个版本。
		// 只判断「有没有任意一个 PHP-FPM」是不够的——老站跑 7.4、新机只有 8.3，
		// socket 明明在，导过去照样白屏。
		if s.PHP == 1 {
			have := []string{}
			for _, v := range scanPHPVersions() {
				if v.Socket != "" {
					have = append(have, v.Version)
				}
			}
			if s.PHPVersion == "" {
				out = append(out, importIssue{"warn",
					fmt.Sprintf("「%s」的备份包里没记 PHP 版本（旧格式）。导入时会用本机版本，程序对不上可能白屏", s.Name)})
			} else if phpSocketFor(s.PHPVersion) == "" {
				out = append(out, importIssue{"warn",
					fmt.Sprintf("「%s」原来跑 PHP %s，这台机器没有这个版本的 FPM（本机只有：%s）。这一个站会导入失败，其他项照常",
						s.Name, s.PHPVersion, strings.Join(have, "、"))})
			}
		}
	}

	// 库：同名库已存在
	for _, d := range man.Databases {
		if findDatabaseByName(d.Name) != nil {
			out = append(out, importIssue{"block",
				fmt.Sprintf("数据库「%s」这台机器上已经有了，先改名再导", d.Name)})
		}
		if _, err := os.Stat(filepath.Join(xdir, "sql", d.Name+".sql")); err != nil {
			out = append(out, importIssue{"warn",
				fmt.Sprintf("清单里有库「%s」但包里没有它的数据文件，只能建个空库", d.Name)})
		}
	}

	// 计划任务：表达式不合法就跳过（照抄一条坏表达式会把系统 cron 搞坏）
	for _, j := range man.Crons {
		if !cronTimingValid(j.Timing) {
			out = append(out, importIssue{"warn",
				fmt.Sprintf("任务「%s」的时间格式不对（%s），会被跳过", j.Name, j.Timing)})
		}
	}

	// 磁盘：解出来的东西大概占多少，留三倍余量
	if size := dirSize(xdir); size > 0 {
		if free := freeBytes(); free > 0 && free < size*3 {
			out = append(out, importIssue{"block",
				fmt.Sprintf("磁盘不够：包解开约 %s，这台机器只剩 %s", humanSize(size), humanSize(free))})
		}
	}

	// 证书
	if len(man.Certs) > 0 {
		out = append(out, importIssue{"warn",
			fmt.Sprintf("包里带了 %d 张证书。证书和域名绑死，换了机器建议去「网站加密锁」重新申请，这里不会自动装", len(man.Certs))})
	}

	// 应用：名字、域名、端口、文件带没带
	out = append(out, appPrecheck(man, false)...)

	// 台账
	if man.Kind == "full" {
		out = append(out, importIssue{"warn",
			"这是全量包，含面板台账。导入不会覆盖本机现在的台账，只按清单补建网站和库"})
	}
	return out
}

// apiBackupImportRun 真导。只导清单里的站点和库，逐项报结果。
func apiBackupImportRun(w http.ResponseWriter, r *http.Request) {
	// 导入会往网站目录里放文件，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()
	m := jsonBody(r)
	token := strVal(m, "token")
	if token == "" {
		failJSON(w, "缺少导入令牌，重新上传一次", 1)
		return
	}
	dir := importDir(token)
	xdir := filepath.Join(dir, "x")
	man, err := readManifest(xdir)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 执行前再预检一次：上传到点确认之间，可能有人刚建了同名站
	for _, it := range precheckImport(man, xdir) {
		if it.Level == "block" {
			failJSON(w, it.Text, 1)
			return
		}
	}

	steps := runImportSteps(r, xdir, man)
	_ = os.RemoveAll(dir)
	good, bad := 0, 0
	for _, s := range steps {
		if s.OK {
			good++
		} else {
			bad++
		}
	}
	db.logOp(sessionOf(r).Username, "导入备份包", fmt.Sprintf("成功 %d 项，失败 %d 项", good, bad))
	msg := fmt.Sprintf("导入完成：成功 %d 项", good)
	if bad > 0 {
		msg = fmt.Sprintf("导入完成：成功 %d 项，失败 %d 项，看下面每一条的原因", good, bad)
	}
	okJSON(w, map[string]any{"steps": steps}, msg)
}

// runImportSteps 按清单一项一项建。导入和"恢复自选备份"共用这一套：
// 自选包里没有台账，只能照清单补，不能假装恢复成功。
func runImportSteps(r *http.Request, xdir string, man *backupManifest) []importStep {
	steps := []importStep{}
	// 站点名 -> 新建出来的 Site，供库归属用
	newSites := map[string]Site{}

	for _, s := range man.Sites {
		st, msg := importOneSite(r, s, xdir)
		steps = append(steps, importStep{"site", s.Name, st != nil, msg})
		if st != nil {
			newSites[s.Name] = *st
		}
	}

	for _, d := range man.Databases {
		ok, msg := importOneDB(d, xdir, newSites)
		steps = append(steps, importStep{"db", d.Name, ok, msg})
	}

	for _, j := range man.Crons {
		ok, msg := importOneCron(j)
		steps = append(steps, importStep{"cron", j.Name, ok, msg})
	}

	// 应用放最后：它不依赖站点和库，但反代配置发布时会跑一次 nginx -t，
	// 等前面都落定了再验，一次就能验全。
	for _, a := range man.Apps {
		if appManifestContainer(a) {
			st, msg := importOneAppContainer(a, sessionOf(r).Username)
			steps = append(steps, importStep{"app", a.Name, st != nil, msg})
			continue
		}
		st, msg := importOneApp(a, xdir)
		steps = append(steps, importStep{"app", a.Name, st != nil, msg})
	}
	return steps
}

// importSitePort 定这个从包里恢复出来的站用哪个端口，顺手给一句白话说明。
//
// 包里没域名就按"用 IP 打开"装。IP 直达位（80）已经让别的站占了时只能单独给个端口，
// 不然两份 default_server 打架、后发的这份被 nginx 忽略。以前这里闷着头换端口不说，
// 用户按"用 IP 打开"的习惯试，打不开就以为恢复失败——其实站好好的，只是不在 80 上。
//
// 拆成纯函数是为了单测：造一个真包、真发 nginx 配置、真改属主，代价大得多。
func importSitePort(name, domain string, want int) (int, string) {
	if want < 1 || want > 65535 {
		want = 80
	}
	if domain == "" && want == 80 && !shouldBeDefault80(name) {
		p := pickFreeSitePort()
		return p, "这台机器的 80 端口已经给另一个没域名的网站用了，这个站改到 IP:" + itoa(p) +
			" 打开（云服务器的安全组要放行 " + itoa(p) + " 端口）"
	}
	return want, ""
}

// importOneSite 建目录 → 写配置 → 发布 → 文件覆盖 → 台账。
// 顺序不能乱：配置必须先能用（nginx -t 过），再往里灌文件。
func importOneSite(r *http.Request, s manifestSite, xdir string) (*Site, string) {
	name := s.Name
	if !safeToken(name) {
		return nil, "站点名不合法，跳过"
	}
	root := filepath.Join(NginxWebRoot, name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, "建目录失败：" + err.Error()
	}

	// 包里没域名：就按"用 IP 打开"来装。编个 name.example.com 的话，
	// 导入完用 IP 一开还是提示"要用自己的域名访问"，人家以为备份白导了。
	port, portNote := importSitePort(name, s.Domain, s.Port)
	domain := s.Domain
	willDefault := domain == "" && port == 80
	if willDefault {
		if err := yieldDefaultServer(); err != nil {
			return nil, "准备站点默认位失败：" + err.Error()
		}
	}
	phpVer := s.PHPVersion
	if s.PHP == 1 && phpVer == "" {
		phpVer = firstRunningPHPVersion()
	}
	// 框架站的根在子目录里，清单里存的是相对段，拼到这次新建的目录上。
	docRoot := ""
	if sub := strings.TrimSpace(s.DocSub); sub != "" && docSubSafe(sub) {
		docRoot = filepath.Join(root, sub)
	} else if sub != "" {
		return nil, "包里的网站根目录写得不对（" + sub + "），不敢照它配，这个站跳过"
	}
	nginxRoot := root
	if docRoot != "" {
		nginxRoot = docRoot
	}
	conf, cerr := renderNginxConf(name, domain, nginxRoot, port, s.PHP, phpVer, s.ForceHTTPS == 1,
		nginxOpts{PreferWWW: s.PreferWWW, Adv: s.Adv})
	if cerr != nil {
		return nil, cerr.Error()
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	localConf := filepath.Join(nginxConfDir(), name+".conf")
	if err := os.WriteFile(localConf, []byte(conf), 0o644); err != nil {
		if willDefault {
			_, _ = ensureDefaultServer()
		}
		return nil, "写站点配置失败"
	}
	if err := publishNginxFn(name, localConf); err != nil {
		if willDefault {
			_, _ = ensureDefaultServer()
		}
		return nil, err.Error()
	}

	// 文件覆盖进去（保留包里的目录结构）
	src := filepath.Join(xdir, "files", name)
	if err := copyTree(src, root); err != nil {
		return nil, "网站配置好了，但文件没拷完：" + err.Error()
	}
	// 拷过来的文件属主是跑面板的那个账号（root）。不改的话站能打开，
	// 但后台传图、插件写缓存、缓存目录全没权限——用户过两天才发现"图传不上去"。
	chownNote := ""
	if err := chownSiteTree(name, root); err != nil {
		chownNote = "，但文件属主没改过来（" + err.Error() + "），后台传图、写缓存可能会失败"
	}

	owner := 0
	if u := currentUser(r); u != nil {
		owner = u.ID
	}
	id := db.next("sites")
	site := Site{
		ID: id, Name: name, Domain: domain, RootPath: root, DocRoot: docRoot,
		Port: port, PHPEnabled: s.PHP, PHPVersion: phpVer, Status: 1, Remark: s.Remark,
		ForceHTTPS: s.ForceHTTPS, PreferWWW: s.PreferWWW, Adv: s.Adv,
		OwnerID: owner, CreatedAt: now(),
	}
	db.Sites = append(db.Sites, site)
	db.save()
	// 不在这儿对 WordPress 地址：这一步只建站，库要等下面 importOneDB 才导回来，
	// 现在去读 siteurl 必然读到"表不存在"。地址同步统一放在 runRestoreSteps 末尾，
	// 等站和库都落定了再对一遍。
	msg := "网站已建好，文件已就位" + chownNote
	if portNote != "" {
		msg += "。" + portNote
	}
	return &site, msg
}

// importOneDB 建库建用户 → 灌数据 → 台账。账号密码沿用清单里的，
// 这样站点配置文件里写的库密码不用改。
func importOneDB(d manifestDB, xdir string, newSites map[string]Site) (bool, string) {
	pw := d.Password
	if strings.TrimSpace(pw) == "" {
		pw = randomPassword(24)
	}
	rec, err := createDatabaseManual(createDatabaseInput{
		Name: d.Name, Account: d.Account, Password: pw, SiteName: d.SiteName,
	})
	if err != nil {
		return false, err.Error()
	}
	sqlFile := filepath.Join(xdir, "sql", d.Name+".sql")
	if _, err := os.Stat(sqlFile); err == nil {
		if err := importDatabase(*rec, sqlFile); err != nil {
			return false, "库建好了，数据没灌进去：" + err.Error()
		}
		return true, "库和数据都导进来了"
	}
	return true, "库建好了（包里没有数据文件，是个空库）"
}

// importOneCron 重建计划任务：台账 + 系统 crontab。
func importOneCron(j manifestCron) (bool, string) {
	if !cronTimingValid(j.Timing) {
		return false, "时间格式不对，跳过"
	}
	if !cronCommandValid(j.Command) {
		return false, "命令不合法（含换行或过长），跳过"
	}
	id := db.next("crons")
	job := CronJob{
		ID: id, Name: j.Name, Type: "shell", Timing: j.Timing,
		Command: j.Command, Status: j.Status, CreatedAt: now(),
	}
	if job.Status != 1 {
		job.Status = 0
	}
	db.Crons = append(db.Crons, job)
	if err := applyCron(job); err != nil {
		return false, "记下来了，但没写进系统定时任务：" + err.Error()
	}
	db.save()
	if job.Status == 1 {
		return true, "计划任务已重建并生效"
	}
	return true, "计划任务已重建（原状态是停用）"
}

// freeBytes 目标盘剩余空间。取站点根目录所在分区，因为文件是往那儿解。
func freeBytes() int64 { return freeBytesOf(NginxWebRoot) }

// freeBytesAt 抽成变量，测试才能伪造"磁盘只剩一点点"的现场。
var freeBytesAt = freeBytesOf

// freeBytesOf 指定目录所在分区还剩多少。查不出来返回 0，调用方据此跳过预判。
func freeBytesOf(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// docSubSafe 清单里的相对段能不能用：不许绝对路径、不许 .. 跳出去。
// 清单是外来文件，跟备份包里的其他东西一样不能直接信。
func docSubSafe(sub string) bool {
	if sub == "" || filepath.IsAbs(sub) || strings.HasPrefix(sub, "/") {
		return false
	}
	clean := filepath.Clean(sub)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return false
	}
	return !strings.Contains(clean, ".."+string(filepath.Separator))
}
