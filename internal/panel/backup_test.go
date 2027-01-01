package panel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===== 原 backup_mirror_s3_test.go =====
// ---------- 1. 签名：跟 AWS 官方实现对齐 ----------

func TestS3SigV4MatchesBotocore(t *testing.T) {
	c, err := newS3Client(mirrorCfg{
		Mode:        mirrorModeS3,
		S3Endpoint:  "https://s3.example.com",
		S3Bucket:    "testbucket",
		S3Region:    "us-east-1",
		S3AccessKey: "AKIDEXAMPLE",
		S3SecretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
		S3Prefix:    "sanyi-backup",
		S3Style:     "path",
	})
	if err != nil {
		t.Fatalf("正常配置不该报错：%v", err)
	}
	c.now = func() time.Time {
		return time.Date(2026, 1, 1, 1, 1, 1, 0, time.UTC)
	}
	key := "sanyi-backup/backup-20260101-010101.tar.gz"
	u, host := c.objectURL(key)
	req, _ := http.NewRequest(http.MethodPut, u.String(), nil)
	got := c.signV4(req, u, host, emptySHA256, "20260101T010101Z")

	// botocore 1.45.5 对同一个请求算出来的结果
	const wantSig = "178a59fdad7860c76c71dc14d12d60db11b573fcd1e537ae0590928567fd94e6"
	if !strings.HasSuffix(got, "Signature="+wantSig) {
		t.Fatalf("签名跟 AWS 官方实现对不上\n得到：%s\n期望结尾：Signature=%s", got, wantSig)
	}
	if !strings.Contains(got, "Credential=AKIDEXAMPLE/20260101/us-east-1/s3/aws4_request") {
		t.Fatalf("凭证范围不对：%s", got)
	}
	if !strings.Contains(got, "SignedHeaders=host;x-amz-content-sha256;x-amz-date") {
		t.Fatalf("参与签名的头清单不对：%s", got)
	}
}

func TestNewS3ClientChecks(t *testing.T) {
	base := func() mirrorCfg {
		return mirrorCfg{Mode: mirrorModeS3, S3Endpoint: "https://oss-cn-qingdao.aliyuncs.com",
			S3Bucket: "my-backup", S3AccessKey: "AK", S3SecretKey: "SK"}
	}
	if _, err := newS3Client(base()); err != nil {
		t.Fatalf("正常配置不该报错：%v", err)
	}
	// 区域不填就落到 us-east-1
	c, _ := newS3Client(base())
	if c.region != s3DefaultRegion {
		t.Fatalf("没填区域应当默认 %s，得到 %s", s3DefaultRegion, c.region)
	}
	// 云厂商域名（带点）默认桶在域名前
	if c.pathStyle {
		t.Fatal("oss-cn-qingdao.aliyuncs.com 这种应当走域名式")
	}
	ip := base()
	ip.S3Endpoint = "http://127.0.0.1:9000"
	c2, err := newS3Client(ip)
	if err != nil {
		t.Fatalf("IP 地址应当放行：%v", err)
	}
	if !c2.pathStyle {
		t.Fatal("IP 地址应当走路径式（MinIO 就这么用）")
	}
	host := base()
	host.S3Style = "host"
	c3, _ := newS3Client(host)
	if c3.pathStyle {
		t.Fatal("手动选域名式就该按域名式")
	}

	bad := []struct {
		name string
		f    func(c *mirrorCfg)
	}{
		{"地址空着", func(c *mirrorCfg) { c.S3Endpoint = "" }},
		{"地址协议不对", func(c *mirrorCfg) { c.S3Endpoint = "ftp://oss.example.com" }},
		{"桶名空着", func(c *mirrorCfg) { c.S3Bucket = "" }},
		{"桶名大写", func(c *mirrorCfg) { c.S3Bucket = "MyBucket" }},
		{"桶名像 IP", func(c *mirrorCfg) { c.S3Bucket = "10.0.0.1" }},
		{"桶名太短", func(c *mirrorCfg) { c.S3Bucket = "ab" }},
		{"密钥只填一半", func(c *mirrorCfg) { c.S3SecretKey = "" }},
	}
	for _, b := range bad {
		c := base()
		b.f(&c)
		if _, err := newS3Client(c); err == nil {
			t.Errorf("%s：应当拦住，结果放行了", b.name)
		}
	}
}

// ---------- 2. 假的对象存储 ----------
//
// 一个够用的 S3：PUT/GET/DELETE 对象、ListObjectsV2 列表、翻页。
// 每次请求都自己按 SigV4 复算一遍签名——签错了回 403，
// 这样"客户端签名真的能过服务端校验"才算是验过。

type fakeS3 struct {
	t      *testing.T
	bucket string
	mu     sync.Mutex
	objs   map[string][]byte
	at     map[string]time.Time
	badsig []string
	page   int // 每页几条（测翻页时调小）
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	f := &fakeS3{t: t, bucket: "testbucket", objs: map[string][]byte{}, at: map[string]time.Time{}, page: 1000}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

// signLikeServer 独立复算一遍 SigV4（跟客户端那套各写一遍，互相印证）。
func (f *fakeS3) signLikeServer(r *http.Request, secret, region string) string {
	amzDate := r.Header.Get("x-amz-date")
	payloadHash := r.Header.Get("x-amz-content-sha256")
	day := amzDate[:8]
	scope := day + "/" + region + "/s3/aws4_request"
	canonical := r.Method + "\n" + r.URL.EscapedPath() + "\n" + r.URL.Query().Encode() + "\n" +
		"host:" + r.Host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n" + "\n" +
		"host;x-amz-content-sha256;x-amz-date" + "\n" + payloadHash
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSum([]byte("AWS4"+secret), day)
	k = hmacSum(k, region)
	k = hmacSum(k, "s3")
	k = hmacSum(k, "aws4_request")
	return "AWS4-HMAC-SHA256 Credential=" + strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="), "/")[0] +
		"/" + scope + ", SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + hex.EncodeToString(hmacSum(k, toSign))
}

func hmacSum(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

func (f *fakeS3) errXML(w http.ResponseWriter, code, msg string, status int) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// 校验签名（用配置里的真密钥；这里固定用测试密钥）
	auth := r.Header.Get("Authorization")
	if auth == "" || r.Header.Get("x-amz-date") == "" || r.Header.Get("x-amz-content-sha256") == "" {
		f.badsig = append(f.badsig, "缺签名头")
		f.errXML(w, "AccessDenied", "缺签名头", http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("x-amz-content-sha256") != sha256Hex(body) {
		f.badsig = append(f.badsig, "请求体哈希不对")
		f.errXML(w, "XAmzContentSHA256Mismatch", "哈希不对", http.StatusBadRequest)
		return
	}
	if want := f.signLikeServer(r, "testsecret", s3DefaultRegion); auth != want {
		f.badsig = append(f.badsig, auth)
		f.errXML(w, "SignatureDoesNotMatch", "签名不对", http.StatusForbidden)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	if !strings.HasPrefix(path, f.bucket) {
		f.errXML(w, "NoSuchBucket", "桶不存在", http.StatusNotFound)
		return
	}
	key := strings.TrimPrefix(strings.TrimPrefix(path, f.bucket), "/")

	if key == "" && r.Method == http.MethodGet {
		f.listXML(w, r)
		return
	}
	switch r.Method {
	case http.MethodPut:
		f.objs[key] = body
		f.at[key] = time.Now().UTC()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		b, ok := f.objs[key]
		if !ok {
			f.errXML(w, "NoSuchKey", "没有这个对象", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	case http.MethodDelete:
		delete(f.objs, key)
		delete(f.at, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.errXML(w, "MethodNotAllowed", "不支持", http.StatusMethodNotAllowed)
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (f *fakeS3) listXML(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	after := q.Get("continuation-token")
	var keys []string
	for k := range f.objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	start := 0
	if after != "" {
		for i, k := range keys {
			if k > after {
				start = i
				break
			}
			start = i + 1
		}
	}
	end := start + f.page
	if end > len(keys) {
		end = len(keys)
	}
	type content struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	}
	out := struct {
		XMLName     xml.Name  `xml:"ListBucketResult"`
		IsTruncated bool      `xml:"IsTruncated"`
		Next        string    `xml:"NextContinuationToken,omitempty"`
		Contents    []content `xml:"Contents"`
	}{}
	for _, k := range keys[start:end] {
		out.Contents = append(out.Contents, content{
			Key:          k,
			LastModified: f.at[k].Format("2006-01-02T15:04:05Z"),
			Size:         int64(len(f.objs[k])),
		})
	}
	if end < len(keys) {
		out.IsTruncated = true
		out.Next = keys[end-1]
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(out)
}

func s3TestCfg(endpoint string) mirrorCfg {
	return mirrorCfg{Mode: mirrorModeS3, S3Endpoint: endpoint, S3Bucket: "testbucket",
		S3Region: s3DefaultRegion, S3AccessKey: "testkey", S3SecretKey: "testsecret",
		S3Prefix: "sanyi-backup", Keep: 3, S3Style: "path"}
}

// ---------- 3. 传、列、拉、删 ----------

func TestS3PutListGetDelete(t *testing.T) {
	fake, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)
	c, err := newS3Client(cfg)
	if err != nil {
		t.Fatal(err)
	}

	local := filepath.Join(t.TempDir(), "backup-20260101-010101.tar.gz")
	payload := []byte("整站包的假内容")
	if err := os.WriteFile(local, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	key := s3KeyForPackage(cfg, local)
	if err := c.putFile(local, key); err != nil {
		t.Fatalf("传不上去：%v", err)
	}
	if string(fake.objs[key]) != string(payload) {
		t.Fatalf("服务端收到的内容不一样：%q", fake.objs[key])
	}

	objs, err := c.list("sanyi-backup")
	if err != nil {
		t.Fatalf("列不出来：%v", err)
	}
	if len(objs) != 1 || objs[0].Key != key || objs[0].Size != int64(len(payload)) {
		t.Fatalf("列表不对：%+v", objs)
	}

	back := filepath.Join(t.TempDir(), "拉回来的.tar.gz")
	if err := c.getTo(key, back); err != nil {
		t.Fatalf("拉不回来：%v", err)
	}
	got, _ := os.ReadFile(back)
	if string(got) != string(payload) {
		t.Fatalf("拉回来的内容不一样：%q", got)
	}

	if err := c.deleteKey(key); err != nil {
		t.Fatalf("删不掉：%v", err)
	}
	if _, ok := fake.objs[key]; ok {
		t.Fatal("删了但服务端还在")
	}
	if len(fake.badsig) != 0 {
		t.Fatalf("有请求没过签名校验：%v", fake.badsig)
	}
}

func TestS3WrongSecretFails(t *testing.T) {
	_, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)
	cfg.S3SecretKey = "错的密钥"
	c, err := newS3Client(cfg)
	if err != nil {
		t.Fatal(err)
	}
	err = c.putBytes("sanyi-backup/x.txt", []byte("hi"))
	if err == nil {
		t.Fatal("密钥不对应当失败，结果成功了")
	}
	if !strings.Contains(err.Error(), "403") && !strings.Contains(err.Error(), "签名") {
		t.Fatalf("报错没提签名/403，用户看不懂：%v", err)
	}
}

func TestS3ListPaging(t *testing.T) {
	fake, srv := newFakeS3(t)
	fake.page = 2 // 逼它翻页
	cfg := s3TestCfg(srv.URL)
	c, _ := newS3Client(cfg)
	for i := 0; i < 5; i++ {
		if err := c.putBytes(fmt.Sprintf("sanyi-backup/backup-2026010%d-000000.tar.gz", i+1), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	objs, err := c.list("sanyi-backup")
	if err != nil {
		t.Fatalf("翻页列不出来：%v", err)
	}
	if len(objs) != 5 {
		t.Fatalf("应当列到 5 个，得到 %d 个：%+v", len(objs), objs)
	}
}

// ---------- 4. 按份数清理：只删自己的，别的一律不碰 ----------

func TestS3PruneOnlyOurs(t *testing.T) {
	fake, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)
	c, _ := newS3Client(cfg)
	// 我们自己 5 份整站包
	for i := 1; i <= 5; i++ {
		_ = c.putBytes(fmt.Sprintf("sanyi-backup/backup-2026010%d-000000.tar.gz", i), []byte("x"))
	}
	// 同一个前缀下别人放的东西，一份都不许动
	others := []string{
		"sanyi-backup/重要-别删.docx",
		"sanyi-backup/upload.php",
		"sanyi-backup/2026报表.tar.gz",                              // 名字不是 backup- 开头
		"sanyi-backup/databases/wordpress/wp-20260101-000000.sql", // 子目录，归库那条线管
	}
	for _, k := range others {
		_ = c.putBytes(k, []byte("别人的东西"))
	}

	if err := s3PrunePrefix(c, "sanyi-backup", 3, ""); err != nil {
		t.Fatalf("清理报错：%v", err)
	}
	var left []string
	for k := range fake.objs {
		left = append(left, k)
	}
	sort.Strings(left)

	var mine []string
	for _, k := range left {
		if strings.HasPrefix(k, "sanyi-backup/backup-") {
			mine = append(mine, k)
		}
	}
	if len(mine) != 3 {
		t.Fatalf("应当留 3 份整站包，实际 %d：%v", len(mine), mine)
	}
	// 留的必须是最新的三份（01/02 该被删）
	want := []string{
		"sanyi-backup/backup-20260103-000000.tar.gz",
		"sanyi-backup/backup-20260104-000000.tar.gz",
		"sanyi-backup/backup-20260105-000000.tar.gz",
	}
	for i, w := range want {
		if mine[i] != w {
			t.Fatalf("留下的应当是最近三份，得到 %v", mine)
		}
	}
	for _, k := range others {
		if _, ok := fake.objs[k]; !ok {
			t.Fatalf("把别人的东西删了：%s", k)
		}
	}
}

// ---------- 5. 接口：看清单、拉回来 ----------

func TestAPIMirrorS3FilesAndPull(t *testing.T) {
	fake, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)

	withTestDB(t, func() {
		// 设成对象存储模式
		for k, v := range map[string]string{
			"mirror_mode":          mirrorModeS3,
			"mirror_s3_endpoint":   cfg.S3Endpoint,
			"mirror_s3_bucket":     cfg.S3Bucket,
			"mirror_s3_region":     cfg.S3Region,
			"mirror_s3_access_key": cfg.S3AccessKey,
			"mirror_s3_secret_key": cfg.S3SecretKey,
			"mirror_s3_prefix":     cfg.S3Prefix,
			"mirror_s3_style":      cfg.S3Style,
			"mirror_keep":          "3",
		} {
			db.Settings[k] = v
		}
		c, err := newS3Client(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.putBytes("sanyi-backup/backup-20260101-010101.tar.gz", []byte("整站"))
		_ = c.putBytes("sanyi-backup/databases/wordpress/wp-20260101-010101.sql", []byte("-- 库"))
		_ = c.putBytes("sanyi-backup/别人的.txt", []byte("别动"))

		// 看清单
		w := httptest.NewRecorder()
		apiMirrorS3Files(w, testReq("GET", "/api/backup/mirror/s3/files", ""))
		body := w.Body.String()
		if !strings.Contains(body, `"code":0`) {
			t.Fatalf("列清单失败：%s", body)
		}
		if !strings.Contains(body, "backup-20260101-010101.tar.gz") {
			t.Fatalf("清单里没有整站包：%s", body)
		}
		if !strings.Contains(body, `"db":"wordpress"`) {
			t.Fatalf("清单里没认出库名：%s", body)
		}
		if strings.Contains(body, "别人的.txt") {
			t.Fatalf("把不是备份的东西也列出来了：%s", body)
		}

		// 拉回来：落到备份目录 + 登记进台账
		oldDir := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = oldDir }()
		w2 := httptest.NewRecorder()
		apiMirrorS3Pull(w2, testReq("POST", "/api/backup/mirror/s3/pull", `{"key":"sanyi-backup/backup-20260101-010101.tar.gz"}`))
		if !strings.Contains(w2.Body.String(), `"code":0`) {
			t.Fatalf("拉回来失败：%s", w2.Body.String())
		}
		p := filepath.Join(backupsDir(), "backup-20260101-010101.tar.gz")
		got, err := os.ReadFile(p)
		if err != nil || string(got) != "整站" {
			t.Fatalf("拉回来的文件不对：%v %q", err, got)
		}
		if len(db.Backups) != 1 || db.Backups[0].Kind != "pulled" {
			t.Fatalf("拉回来没登记进备份列表：%+v", db.Backups)
		}

		// 同名再拉一次要被拦住（别把已有备份覆盖掉）
		w3 := httptest.NewRecorder()
		apiMirrorS3Pull(w3, testReq("POST", "/api/backup/mirror/s3/pull", `{"key":"sanyi-backup/backup-20260101-010101.tar.gz"}`))
		if !strings.Contains(w3.Body.String(), `"code":1`) {
			t.Fatalf("同名文件应当拦住，结果又拉了一遍：%s", w3.Body.String())
		}
		_ = fake
	})
}

func TestAPIMirrorS3PullRejects(t *testing.T) {
	_, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)
	withTestDB(t, func() {
		for k, v := range map[string]string{
			"mirror_mode": mirrorModeS3, "mirror_s3_endpoint": cfg.S3Endpoint,
			"mirror_s3_bucket": cfg.S3Bucket, "mirror_s3_region": cfg.S3Region,
			"mirror_s3_access_key": cfg.S3AccessKey, "mirror_s3_secret_key": cfg.S3SecretKey,
			"mirror_s3_prefix": cfg.S3Prefix, "mirror_s3_style": cfg.S3Style,
		} {
			db.Settings[k] = v
		}
		oldDir := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = oldDir }()
		cases := []struct{ name, body string }{
			{"key 空着", `{}`},
			{"前缀之外的对象", `{"key":"别人的桶/backup-20260101-010101.tar.gz"}`},
			{"名字不像备份", `{"key":"sanyi-backup/别人的.txt"}`},
			{"想跳目录", `{"key":"sanyi-backup/../../etc/backup-20260101-010101.tar.gz"}`},
		}
		for _, c := range cases {
			w := httptest.NewRecorder()
			apiMirrorS3Pull(w, testReq("POST", "/api/backup/mirror/s3/pull", c.body))
			if !strings.Contains(w.Body.String(), `"code":1`) {
				t.Errorf("%s：应当拒绝，结果放行：%s", c.name, w.Body.String())
			}
		}
		if len(db.Backups) != 0 {
			t.Fatalf("被拒绝的请求不该往台账里塞东西：%+v", db.Backups)
		}
	})
}

// 没开对象存储模式时，两个接口要明确说"现在没选"，不是报奇怪的错。
func TestAPIMirrorS3NeedsMode(t *testing.T) {
	withTestDB(t, func() {
		w := httptest.NewRecorder()
		apiMirrorS3Files(w, testReq("GET", "/api/backup/mirror/s3/files", ""))
		if !strings.Contains(w.Body.String(), "没选") {
			t.Fatalf("没选对象存储时提示不清：%s", w.Body.String())
		}
		w2 := httptest.NewRecorder()
		apiMirrorS3Pull(w2, testReq("POST", "/api/backup/mirror/s3/pull", `{"key":"sanyi-backup/backup-20260101-010101.tar.gz"}`))
		if !strings.Contains(w2.Body.String(), "没选") {
			t.Fatalf("没选对象存储时提示不清：%s", w2.Body.String())
		}
	})
}

// 保存配置：Secret Key 留空 = 沿用旧值，不能一保存就把钥匙清空。
func TestMirrorSaveKeepsBlankS3Secret(t *testing.T) {
	withTestDB(t, func() {
		db.Settings["mirror_s3_secret_key"] = "旧钥匙"
		body := `{"mode":"s3","s3_endpoint":"https://oss-cn-qingdao.aliyuncs.com","s3_bucket":"my-backup",` +
			`"s3_region":"oss-cn-qingdao","s3_access_key":"AK","s3_secret_key":"","s3_prefix":"sanyi-backup","keep":5}`
		w := httptest.NewRecorder()
		apiBackupMirrorSave(w, testReq("POST", "/api/backup/mirror", body))
		if !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("保存失败：%s", w.Body.String())
		}
		if got := settingGet("mirror_s3_secret_key"); got != "旧钥匙" {
			t.Fatalf("留空应当沿用旧钥匙，结果变成 %q", got)
		}
		// 读配置时不能把钥匙明文吐出来
		w2 := httptest.NewRecorder()
		apiBackupMirrorGet(w2, testReq("GET", "/api/backup/mirror", ""))
		if strings.Contains(w2.Body.String(), "旧钥匙") {
			t.Fatal("GET 把 Secret Key 明文回给前端了")
		}
		if !strings.Contains(w2.Body.String(), `"s3_secret_set":true`) {
			t.Fatalf("应当告诉前端钥匙填过：%s", w2.Body.String())
		}
	})
}

// 中文库名这类键必须原样落到服务端。以前 Path 里先转义一遍、url 又转一遍，
// 键会变成 "...%25E5%25AE%259D..."，传上去了但列不出、拉不回、也删不掉。
func TestS3NonASCIIKeyRoundTrip(t *testing.T) {
	fake, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)
	c, err := newS3Client(cfg)
	if err != nil {
		t.Fatal(err)
	}
	key := "sanyi-backup/databases/测试 库/wp-20260101-010101.sql"
	if err := c.putBytes(key, []byte("-- sql")); err != nil {
		t.Fatalf("传中文键失败：%v", err)
	}
	if _, ok := fake.objs[key]; !ok {
		var got []string
		for k := range fake.objs {
			got = append(got, k)
		}
		t.Fatalf("中文键存成了别的名字：%v", got)
	}
	objs, err := c.list("sanyi-backup")
	if err != nil {
		t.Fatalf("列不出来：%v", err)
	}
	if len(objs) != 1 || objs[0].Key != key {
		t.Fatalf("列出来的键不对：%+v", objs)
	}
	dst := filepath.Join(t.TempDir(), "拉回.sql")
	if err := c.getTo(key, dst); err != nil {
		t.Fatalf("拉不回来：%v", err)
	}
	if err := c.deleteKey(key); err != nil {
		t.Fatalf("删不掉：%v", err)
	}
	if _, ok := fake.objs[key]; ok {
		t.Fatal("删了但服务端还在")
	}
}

// 占位，避免 net/url 未使用（签名对照里用到 URL 拼装）
var _ = url.URL{}

// 台账里已有同名记录、但本地文件没了（被人删了/恢复后对不上），
// 从桶里拉回来要更新那条，不能再添一条——列表里出现两行同一个文件，
// 删一行另一行还留着，用户只会更糊涂。
func TestAPIMirrorS3PullReusesExistingRecord(t *testing.T) {
	_, srv := newFakeS3(t)
	cfg := s3TestCfg(srv.URL)
	withTestDB(t, func() {
		for k, v := range map[string]string{
			"mirror_mode": mirrorModeS3, "mirror_s3_endpoint": cfg.S3Endpoint,
			"mirror_s3_bucket": cfg.S3Bucket, "mirror_s3_region": cfg.S3Region,
			"mirror_s3_access_key": cfg.S3AccessKey, "mirror_s3_secret_key": cfg.S3SecretKey,
			"mirror_s3_prefix": cfg.S3Prefix, "mirror_s3_style": cfg.S3Style,
		} {
			db.Settings[k] = v
		}
		oldDir := DataDir
		DataDir = t.TempDir()
		defer func() { DataDir = oldDir }()

		c, err := newS3Client(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.putBytes("sanyi-backup/backup-20260102-020202.tar.gz", []byte("包"))

		db.Seq["backups"] = 7
		db.Backups = []BackupItem{{ID: 7, Filename: "backup-20260102-020202.tar.gz",
			Kind: "full", Scope: "全量", Note: "本地文件已丢", Size: 0, CreatedAt: "2026-01-02 02:02:02"}}

		w := httptest.NewRecorder()
		apiMirrorS3Pull(w, testReq("POST", "/api/backup/mirror/s3/pull", `{"key":"sanyi-backup/backup-20260102-020202.tar.gz"}`))
		if !strings.Contains(w.Body.String(), `"code":0`) {
			t.Fatalf("拉回来失败：%s", w.Body.String())
		}
		if len(db.Backups) != 1 {
			t.Fatalf("应当更新原记录，结果变成 %d 条：%+v", len(db.Backups), db.Backups)
		}
		b := db.Backups[0]
		if b.ID != 7 || b.Kind != "pulled" || b.Size == 0 {
			t.Fatalf("原记录没更新对：%+v", b)
		}
	})
}

// 地址后面带子路径（自建反代挂在 /s3 下）要能认，而且签名里的路径也得带上。
func TestS3EndpointSubPath(t *testing.T) {
	c, err := newS3Client(mirrorCfg{Mode: mirrorModeS3, S3Endpoint: "https://s3.example.com/gateway/s3",
		S3Bucket: "my-bucket", S3AccessKey: "AK", S3SecretKey: "SK", S3Prefix: "bak/sanyi", S3Style: "path"})
	if err != nil {
		t.Fatalf("带子路径的地址应当放行：%v", err)
	}
	u, _ := c.objectURL("bak/sanyi/backup-20260101-000000.tar.gz")
	if u.Path != "/gateway/s3/my-bucket/bak/sanyi/backup-20260101-000000.tar.gz" {
		t.Fatalf("拼出来的地址不对：%s", u.Path)
	}
	if u.EscapedPath() != "/gateway/s3/my-bucket/bak/sanyi/backup-20260101-000000.tar.gz" {
		t.Fatalf("签名用的路径不对：%s", u.EscapedPath())
	}
	// 多级前缀也要能拼（前缀现在允许写 bak/sanyi 这种）
	if got := s3KeyForPackage(mirrorCfg{S3Prefix: "bak/sanyi"}, "/tmp/backup-20260101-000000.tar.gz"); got != "bak/sanyi/backup-20260101-000000.tar.gz" {
		t.Fatalf("多级前缀拼出来的键不对：%s", got)
	}
}

// ===== 原 backup_crypt_test.go =====
// newCryptTestDir 造一个干净的数据目录，顺手把 db 也摆好（settings 读它）。
func newCryptTestDir(t *testing.T) string {
	t.Helper()
	oldData, oldDB := DataDir, db
	dir := t.TempDir()
	DataDir = dir
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { DataDir, db = oldData, oldDB })
	return dir
}

// 钥匙：第一次生成、第二次拿到同一把、文件权限是 0600、指纹稳定。
func TestBackupKeyEnsureStable(t *testing.T) {
	dir := newCryptTestDir(t)
	key1, err := backupKeyEnsure()
	if err != nil {
		t.Fatalf("生钥匙失败：%v", err)
	}
	if len(key1) != backupKeyBytes {
		t.Fatalf("钥匙该是 %d 字节，实际 %d", backupKeyBytes, len(key1))
	}
	key2, err := backupKeyEnsure()
	if err != nil {
		t.Fatalf("第二次拿钥匙失败：%v", err)
	}
	if !bytes.Equal(key1, key2) {
		t.Fatal("两次拿到的钥匙不一样，备份会被分成两把钥匙，灾难")
	}
	info, err := os.Stat(filepath.Join(dir, "backups.key"))
	if err != nil {
		t.Fatalf("钥匙文件不在：%v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("钥匙权限该是 0600，实际 %v", info.Mode().Perm())
	}
	if backupKeyFingerprint(key1) == backupKeyFingerprint(key2) {
		// 同钥匙同指纹是对的，这里只是确认指纹算法不会返回空
	}
	if fp := backupKeyFingerprint(key1); len(fp) != 16 {
		t.Fatalf("指纹该是 16 位十六进制，实际 %q", fp)
	}
	if short := backupKeyShort(backupKeyFingerprint(key1)); len(short) != 8 {
		t.Fatalf("短指纹该是 8 位，实际 %q", short)
	}
}

// 钥匙文件被写坏：要报人话，不能当成"没钥匙"再默默生一把新的
// （那样旧包全废，而且用户永远不知道发生了什么）。
func TestBackupKeyBrokenFile(t *testing.T) {
	dir := newCryptTestDir(t)
	if err := os.WriteFile(filepath.Join(dir, "backups.key"), []byte("这不是base64"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backupKeyRead(); err == nil {
		t.Fatal("坏钥匙文件该报错")
	} else if !strings.Contains(err.Error(), "钥匙文件坏了") {
		t.Fatalf("报错要能看懂，实际：%v", err)
	}
	if _, err := backupKeyEnsure(); err == nil {
		t.Fatal("钥匙文件坏了不能默默重生一把")
	}
}

// 加密写 → 解密读，内容必须一模一样，包括跨块边界。
func TestBackupEncRoundTrip(t *testing.T) {
	newCryptTestDir(t)
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	// 故意用跨块的长度：正好一块、一块多一点、两整块、零字节
	for _, size := range []int{0, 1, 1024, backupEncChunk - 1, backupEncChunk, backupEncChunk + 1, backupEncChunk * 2} {
		plain := make([]byte, size)
		for i := range plain {
			plain[i] = byte(i * 7 % 251)
		}
		var buf bytes.Buffer
		w, err := newBackupEncWriter(&buf, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(buf.Bytes(), plain) && size > 64 {
			t.Fatalf("%d 字节：密文里能直接看到明文，等于没加密", size)
		}
		r, err := newBackupEncReader(bytes.NewReader(buf.Bytes()), key)
		if err != nil {
			t.Fatalf("%d 字节：读不出来 %v", size, err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("%d 字节：解不开 %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("%d 字节：解出来的跟原文不一样（%d vs %d）", size, len(got), len(plain))
		}
	}
}

// 钥匙不对：必须在包头就拒绝，并说清是钥匙的事。
func TestBackupEncWrongKey(t *testing.T) {
	newCryptTestDir(t)
	key, _ := backupKeyEnsure()
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write([]byte("hello"))
	_ = w.Close()

	other := make([]byte, backupKeyBytes)
	for i := range other {
		other[i] = 9
	}
	_, err := newBackupEncReader(bytes.NewReader(buf.Bytes()), other)
	if err == nil {
		t.Fatal("拿错钥匙应该打不开")
	}
	if !strings.Contains(err.Error(), "这把钥匙打不开这个包") {
		t.Fatalf("错误里要说清是钥匙不对，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "迁移码") {
		t.Fatalf("要告诉他去哪儿导迁移码，实际：%v", err)
	}
}

// 密文被改过一个字节：要报"校验不过"，不能吐半截明文给上层。
func TestBackupEncTamper(t *testing.T) {
	newCryptTestDir(t)
	key, _ := backupKeyEnsure()
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write(make([]byte, 5000))
	_ = w.Close()

	data := buf.Bytes()
	data[len(data)-10] ^= 0xff // 动最后一块的密文（结尾 4 字节是结束标记，不能碰）
	r, err := newBackupEncReader(bytes.NewReader(data), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("改过的包应该校验不过")
	} else if !strings.Contains(err.Error(), "解不开") {
		t.Fatalf("报错要能看懂，实际：%v", err)
	}
}

// 没有钥匙时读加密包：给"去导迁移码"的指引，不是一句"包坏了"。
func TestBackupOpenWithoutKey(t *testing.T) {
	dir := newCryptTestDir(t)
	// 先造一把钥匙加密一个文件
	key, _ := backupKeyEnsure()
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write([]byte("data"))
	_ = w.Close()
	p := filepath.Join(dir, "pkg.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// 再把钥匙删掉，模拟"包拿过来了但机器上没钥匙"
	if err := os.Remove(filepath.Join(dir, "backups.key")); err != nil {
		t.Fatal(err)
	}
	if !backupFileEncrypted(p) {
		t.Fatal("该认出这是加密包")
	}
	if _, err := openBackupPlain(p); err == nil {
		t.Fatal("没钥匙不该能打开")
	} else if !strings.Contains(err.Error(), "迁移码") {
		t.Fatalf("要指路去导迁移码，实际：%v", err)
	}
}

// 迁移码：编出来能解回去；少抄一段、抄错字符、抄空，三种错都要说清。
func TestMigrationCode(t *testing.T) {
	newCryptTestDir(t)
	key, _ := backupKeyEnsure()
	code := migrationCode(key)
	if !strings.HasPrefix(code, "SYBK1-") {
		t.Fatalf("迁移码开头不对：%s", code)
	}
	back, err := parseMigrationCode(code)
	if err != nil {
		t.Fatalf("自己编的码解不回去：%v", err)
	}
	if !bytes.Equal(back, key) {
		t.Fatal("解回来的钥匙跟原钥匙不一样")
	}
	// 大小写、空格、换行、中文破折号都该容忍（用户是从微信里抄的）
	messy := " " + strings.ToLower(code) + "\n"
	if _, err := parseMigrationCode(messy); err != nil {
		t.Fatalf("小写+换行该能认：%v", err)
	}
	if _, err := parseMigrationCode(code[:len(code)-6]); err == nil {
		t.Fatal("少抄一段应该报错")
	} else if !strings.Contains(err.Error(), "长度不对") && !strings.Contains(err.Error(), "不认识的字符") {
		t.Fatalf("报错要能看懂：%v", err)
	}
	if _, err := parseMigrationCode("SYBK1-!!!!"); err == nil {
		t.Fatal("乱字符应该报错")
	} else if !strings.Contains(err.Error(), "不认识的字符") {
		t.Fatalf("报错要能看懂：%v", err)
	}
	if _, err := parseMigrationCode("   "); err == nil {
		t.Fatal("空串应该报错")
	}
}

// 老明文包必须继续能读：升级后第一件事就是恢复旧备份，这条断了就是致命。
func TestPlainPackageStillReadable(t *testing.T) {
	dir := newCryptTestDir(t)
	p := filepath.Join(dir, "old.tar.gz")
	// 手工造一个明文 tar.gz（跟升级前做出来的包一样）
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("hello old package")
	if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if backupFileEncrypted(p) {
		t.Fatal("明文包被误判成加密包")
	}
	rc, err := openBackupPlain(p)
	if err != nil {
		t.Fatalf("明文包该能直接读：%v", err)
	}
	defer rc.Close()
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatalf("读明文包出错：%v", err)
	}
	// 真解包一遍，确认 extractTarGz 这条老路没被破坏
	dst := filepath.Join(dir, "out")
	if _, err := extractTarGz(p, dst, false); err != nil {
		t.Fatalf("明文包解不开：%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "a.txt")); err != nil || string(b) != "hello old package" {
		t.Fatalf("解出来的内容不对：%q %v", string(b), err)
	}
}

// 整条链路：createTarGzOpt 加密写 → extractTarGz 自动解开。
// 这是"备份能落盘、能恢复"的主干，断了上面所有功能都白搭。
func TestCreateEncryptedAndExtract(t *testing.T) {
	dir := newCryptTestDir(t)
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("站点文件内容 ", 5000) // 约 100KB，跨块没问题
	if err := os.WriteFile(filepath.Join(srcDir, "index.html"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "backup.tar.gz")
	if err := createTarGzOpt(pkg, []archiveEntry{{src: srcDir, name: "site"}}, true); err != nil {
		t.Fatalf("加密打包失败：%v", err)
	}
	if !backupFileEncrypted(pkg) {
		t.Fatal("打出来的包不是加密的")
	}
	// 密文里不该能看到网站内容
	raw, _ := os.ReadFile(pkg)
	if bytes.Contains(raw, []byte("站点文件内容")) {
		t.Fatal("密文里能直接搜到网站内容")
	}
	info, _ := os.Stat(pkg)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("备份包该是 0600，实际 %v", info.Mode().Perm())
	}
	// 也不能留 .part 垃圾
	if _, err := os.Stat(pkg + ".part"); err == nil {
		t.Fatal("临时文件没清掉")
	}
	dst := filepath.Join(dir, "restore")
	if _, err := extractTarGz(pkg, dst, false); err != nil {
		t.Fatalf("加密包解不开（这条断了等于备份白做）：%v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "site", "index.html"))
	if err != nil {
		t.Fatalf("恢复出来的文件不在：%v", err)
	}
	if string(got) != content {
		t.Fatal("恢复出来的内容跟原文不一样")
	}
}

// 关掉加密开关：以后做的包是明文，但读的时候照样兼容两种。
func TestEncryptionToggleOff(t *testing.T) {
	newCryptTestDir(t)
	db.Settings["backup_encrypt"] = "0"
	if backupEncryptEnabled() {
		t.Fatal("设置关掉以后不该还加密")
	}
	db.Settings["backup_encrypt"] = "1"
	if !backupEncryptEnabled() {
		t.Fatal("设置打开以后该加密")
	}
	delete(db.Settings, "backup_encrypt")
	if !backupEncryptEnabled() {
		t.Fatal("默认应该加密")
	}
}

// 界面接口：要迁移码必须输对密码；导入时换钥匙必须确认。
func TestBackupEncryptionAPIGuard(t *testing.T) {
	newCryptTestDir(t)
	// 造一个 admin 用户，密码已知，并伪造他的登录态
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, Password: hashPassword("GoodPass-2026")}}
	sess := &Session{UID: 1, Username: "admin", Role: RoleAdmin}

	call := func(path string, body map[string]any) string {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r = withSession(r, sess)
		w := httptest.NewRecorder()
		switch path {
		case "/api/backups/encryption/code":
			apiBackupEncryptionCode(w, r)
		case "/api/backups/encryption/import":
			apiBackupEncryptionImport(w, r)
		case "/api/backups/encryption/toggle":
			apiBackupEncryptionToggle(w, r)
		default:
			t.Fatalf("没这个接口：%s", path)
		}
		return w.Body.String()
	}

	if body := call("/api/backups/encryption/code", map[string]any{"password": "wrong"}); !strings.Contains(body, "密码不对") {
		t.Fatalf("密码错该被拦：%s", body)
	}
	body := call("/api/backups/encryption/code", map[string]any{"password": "GoodPass-2026"})
	if !strings.Contains(body, "SYBK1-") {
		t.Fatalf("密码对应该给迁移码：%s", body)
	}

	// 导入一把不同的钥匙，不确认该被拒，并说清旧包会打不开
	other := make([]byte, backupKeyBytes)
	for i := range other {
		other[i] = byte(i + 1)
	}
	if body := call("/api/backups/encryption/import", map[string]any{
		"code": migrationCode(other), "password": "GoodPass-2026"}); !strings.Contains(body, "打不开") {
		t.Fatalf("换钥匙不确认该被拦：%s", body)
	}

	// 确认以后换成功
	if body := call("/api/backups/encryption/import", map[string]any{
		"code": migrationCode(other), "password": "GoodPass-2026", "confirm": "1"}); !strings.Contains(body, "钥匙换好了") {
		t.Fatalf("确认后该换成功：%s", body)
	}
	key, err := backupKeyRead()
	if err != nil || !bytes.Equal(key, other) {
		t.Fatalf("换完钥匙文件里不是新钥匙：%v", err)
	}

	// 同一把钥匙再导一次：不报错，告诉他"就是这一把"
	if body := call("/api/backups/encryption/import", map[string]any{
		"code": migrationCode(other), "password": "GoodPass-2026"}); !strings.Contains(body, "一模一样") {
		t.Fatalf("同一把钥匙该认出是同一把：%s", body)
	}

	// 关掉加密：设置里落 0
	if body := call("/api/backups/encryption/toggle", map[string]any{"enabled": "0", "password": "GoodPass-2026"}); !strings.Contains(body, "明文") {
		t.Fatalf("关掉加密该有回话：%s", body)
	}
	if backupEncryptEnabled() {
		t.Fatal("关掉以后 backupEncryptEnabled 该是 false")
	}
}

// 真机踩过的坑：这四个接口挂在 apiAuth 下面，外层 storeGuard 进门前
// 已经把 storeMu 拿住了（POST 写锁）。处理函数里要是再锁一次，
// 就是自己等自己，页面永久转圈——单测直接调 handler 是看不出来的。
// 这条测试就按真实入口那样先拿写锁，再调，超时没回话即失败。
func TestBackupEncryptionNoSelfDeadlock(t *testing.T) {
	newCryptTestDir(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, Password: hashPassword("GoodPass-2026")}}
	r := httptest.NewRequest("POST", "/api/backups/encryption/code",
		bytes.NewReader([]byte(`{"password":"GoodPass-2026"}`)))
	r.Header.Set("Content-Type", "application/json")
	r = withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	storeMu.Lock() // 模拟 storeGuard：POST 请求进来时写锁已经在手上
	done := make(chan struct{})
	go func() {
		defer close(done)
		apiBackupEncryptionCode(w, r)
	}()
	select {
	case <-done:
		storeMu.Unlock()
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("接口卡住了：处理函数里又加了一次 storeMu 锁，真机上页面会一直转圈")
	}
	if !strings.Contains(w.Body.String(), "SYBK1-") {
		t.Fatalf("该给出迁移码，实际：%s", w.Body.String())
	}
}
