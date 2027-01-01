package panel

// 备份送到对象存储（S3 协议）。
//
// 为什么加这一种：目录和另一台服务器解决的是"盘坏了、机器重装了"，
// 但机器被欠费回收、整台连同机房一起没了，就得靠外面的存储。
// 阿里云 OSS、腾讯云 COS、七牛、Backblaze、Cloudflare R2、自建 MinIO
// 说的都是同一套 S3 协议，所以只写一份客户端，填地址+桶+密钥就能用。
//
// 自己写签名不引 SDK：面板本来就是"不装一堆依赖"的路子，
// 而 S3 的 SigV4 只有一屏公式。签名对不对，用假 S3 服务端按同一套规则验一遍，
// 再拿 botocore（AWS 官方 Python 库）对一遍——两份独立实现算出同一个签名才算数。

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
