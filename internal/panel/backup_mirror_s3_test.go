package panel

// 对象存储这条路：签名对不对、传/列/拉/删跑不跑得通、清理会不会删错别人的东西。
//
// 这里有个独立对照：TestS3SigV4MatchesBotocore 里那串签名是用 Python 的
// botocore（AWS 官方实现）算出来的，不是自己跟自己对。算法一旦被改坏，
// 这条测试会红——而不是等真机上传时收到 AccessDenied 才发现。

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
