package panel

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ===== 原 upload_limits_test.go =====
func TestSniffUpKindByMagic(t *testing.T) {
	mp4 := append([]byte{0, 0, 0, 0x18}, []byte("ftypisom")...)
	mov := append([]byte{0, 0, 0, 0x14}, []byte("ftypqt  ")...)
	m4a := append([]byte{0, 0, 0, 0x18}, []byte("ftypM4A ")...)
	avif := append([]byte{0, 0, 0, 0x1C}, []byte("ftypavif")...)
	webp := append([]byte("RIFF"), append([]byte{0, 0, 0, 0}, []byte("WEBPVP8 ")...)...)
	wav := append([]byte("RIFF"), append([]byte{0, 0, 0, 0}, []byte("WAVEfmt ")...)...)
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	webm := []byte{0x1A, 0x45, 0xDF, 0xA3}
	mp3 := []byte("ID3\x04\x00\x00\x00\x00\x00\x00")
	gif := []byte("GIF89a")

	cases := []struct {
		name string
		head []byte
		ext  string
		want int
	}{
		{"改名的 mp4 冒充 jpg", mp4, ".jpg", kindVideo},
		{"MOV 也算视频", mov, ".jpg", kindVideo},
		{"WebM", webm, ".bin", kindVideo},
		{"AVI", append([]byte("RIFF"), append([]byte{0, 0, 0, 0}, []byte("AVI LIST")...)...), ".dat", kindVideo},
		{"真的 m4a", m4a, ".bin", kindAudio},
		{"AVIF 是图不是视频", avif, ".bin", kindImage},
		{"WebP 是图", webp, ".bin", kindImage},
		{"WAV 是音频", wav, ".bin", kindAudio},
		{"PNG", png, ".png", kindImage},
		{"JPEG", jpeg, ".jpg", kindImage},
		{"MP3", mp3, ".mp3", kindAudio},
		{"GIF", gif, ".gif", kindImage},
		{"头认不出就按后缀", []byte("hello world!"), ".pptx", kindOther},
		{"改名的图冒充 txt", png, ".txt", kindImage},
	}
	for _, c := range cases {
		if got := sniffUpKind(c.head, c.name+c.ext); got != c.want {
			t.Errorf("%s：判成 %d，应该是 %d", c.name, got, c.want)
		}
	}
}

func TestTierLimitValues(t *testing.T) {
	light := tierLimit(tierLight)
	if light.ImageMax != 2<<20 || light.AudioMax != 10<<20 || light.TotalMax != 200<<20 {
		t.Fatalf("省流量档数字不对：%+v", light)
	}
	normal := tierLimit(tierNormal)
	if normal.ImageMax != 3<<20 || normal.AudioMax != 50<<20 || normal.TotalMax != 1024<<20 {
		t.Fatalf("普通档数字不对：%+v", normal)
	}
	open := tierLimit(tierOpen)
	if open.ImageMax != 5<<20 || open.AudioMax != 500<<20 || open.TotalMax != 2048<<20 {
		t.Fatalf("放开档数字不对：%+v", open)
	}
	// 视频三档都不收，这条是产品决定，别哪天顺手放开
	for _, l := range []uploadLimit{light, normal, open} {
		if l.limitFor(kindVideo) != 0 {
			t.Fatalf("%s 档把视频放开了，不该发生", l.Tier)
		}
	}
}

func TestCurrentUploadLimitCustomAndFallback(t *testing.T) {
	old := db
	defer func() { db = old }()

	db = &Store{Settings: map[string]string{}}
	// 没设置过：按普通档，宁严不松
	if got := currentUploadLimit(); got.Tier != tierNormal {
		t.Fatalf("没设置时应落普通档，实际 %s", got.Tier)
	}

	// 自定义填了三个数
	db = &Store{Settings: map[string]string{
		setUploadTier:    tierCustom,
		setUploadImageMB: "4",
		setUploadAudioMB: "40",
		setUploadTotalMB: "400",
	}}
	got := currentUploadLimit()
	if got.ImageMax != 4<<20 || got.AudioMax != 40<<20 || got.TotalMax != 400<<20 {
		t.Fatalf("自定义没生效：%+v", got)
	}

	// 自定义填了狗屁：退回预设，不能留一个 0 把上传全堵死
	db = &Store{Settings: map[string]string{
		setUploadTier:    tierCustom,
		setUploadImageMB: "0",
		setUploadAudioMB: "abc",
		setUploadTotalMB: "-5",
	}}
	got = currentUploadLimit()
	if got.ImageMax <= 0 || got.AudioMax <= 0 || got.TotalMax <= 0 {
		t.Fatalf("填错之后不该出现 0 上限：%+v", got)
	}
	if got.TotalMax < got.ImageMax {
		t.Fatalf("合计比单个图片还小，传什么都过不去：%+v", got)
	}

	// 管理员临时放开：大小放到硬顶，视频照样不收
	db = &Store{Settings: map[string]string{
		setUploadTier:  tierLight,
		setUploadBigOK: "1",
	}}
	got = currentUploadLimit()
	if !got.BigOK || got.ImageMax != uploadPartMax {
		t.Fatalf("临时放开没生效：%+v", got)
	}
	if got.VideoMax != 0 {
		t.Fatal("临时放开把视频也放了，不该发生")
	}

	db = &Store{Settings: map[string]string{
		setUploadTier:  tierLight,
		setUploadBigOK: "",
	}}
	if currentUploadLimit().BigOK {
		t.Fatal("关掉之后还说自己放开着")
	}
}

func TestRecommendTier(t *testing.T) {
	cases := []struct {
		cores, mem, flow int
		want             string
	}{
		{1, 1024, -1, tierLight},  // 1 核 1G 的小机器
		{2, 2048, 400, tierLight}, // 2 核 2G，但月流量只有 400G —— 用户那台就是这种
		{2, 2048, 1024, tierNormal},
		{4, 8192, 3072, tierOpen},
		{2, 2048, 0, tierOpen},    // 不限流量
		{2, 2048, -1, tierNormal}, // 流量不知道、机器够用
	}
	for _, c := range cases {
		got, _ := recommendTier(c.cores, c.mem, c.flow)
		if got != c.want {
			t.Errorf("%d 核 %dMB %dG 流量：推荐 %s，应该是 %s", c.cores, c.mem, c.flow, got, c.want)
		}
	}
}

// ---------- 真上传：视频要拒，超大的图要拒，都不能落盘 ----------

func upTestSetup(t *testing.T, tier string) string {
	t.Helper()
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	t.Cleanup(func() { NginxWebRoot = oldRoot })

	oldData := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldData })

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	t.Cleanup(func() { DBPath = oldDBPath })

	old := db
	db = &Store{Settings: map[string]string{setUploadTier: tier}, Seq: map[string]int{}}
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	t.Cleanup(func() { db = old })

	siteDir := filepath.Join(NginxWebRoot, "mysite")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return siteDir
}

func doUpload(t *testing.T, siteName, fileName string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	r := uploadReq(t, siteName, fileName, string(content))
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w := httptest.NewRecorder()
	apiFilesUpload(w, r)
	return w
}

func TestUploadRejectsVideo(t *testing.T) {
	siteDir := upTestSetup(t, tierLight)
	mp4 := append([]byte{0, 0, 0, 0x18}, []byte("ftypisom")...)
	mp4 = append(mp4, bytes.Repeat([]byte{0}, 2048)...)

	w := doUpload(t, "mysite", "promo.mp4", mp4)
	body := w.Body.String()
	if !strings.Contains(body, `"code":1`) {
		t.Fatalf("视频该被拒，实际：%s", body)
	}
	if !strings.Contains(body, "视频咱们不收") || !strings.Contains(body, "B 站") {
		t.Fatalf("拒绝时没说清怎么办：%s", body)
	}
	if _, err := os.Stat(filepath.Join(siteDir, "promo.mp4")); err == nil {
		t.Fatal("视频被拒了却落盘了——拒收必须一个字节都不写")
	}
}

func TestUploadRejectsDisguisedVideo(t *testing.T) {
	siteDir := upTestSetup(t, tierOpen) // 就算放到最松的档，改名的视频也进不来
	mp4 := append([]byte{0, 0, 0, 0x18}, []byte("ftypisom")...)
	mp4 = append(mp4, bytes.Repeat([]byte{0}, 4096)...)

	w := doUpload(t, "mysite", "cat.jpg", mp4)
	if !strings.Contains(w.Body.String(), `"code":1`) {
		t.Fatalf("改名成 .jpg 的视频该被拒：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(siteDir, "cat.jpg")); err == nil {
		t.Fatal("改名的视频落盘了")
	}
}

func TestUploadRejectsOversizeImage(t *testing.T) {
	siteDir := upTestSetup(t, tierLight) // 图片上限 2MB
	big := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	big = append(big, bytes.Repeat([]byte{0}, 3<<20)...) // 3MB

	w := doUpload(t, "mysite", "bg.png", big)
	body := w.Body.String()
	if !strings.Contains(body, `"code":1`) {
		t.Fatalf("超限的图该被拒：%s", body)
	}
	if !strings.Contains(body, "超过这一档图片的上限") {
		t.Fatalf("拒绝理由不是人话：%s", body)
	}
	if _, err := os.Stat(filepath.Join(siteDir, "bg.png")); err == nil {
		t.Fatal("超限的图落盘了")
	}
}

func TestUploadAcceptsNormalImage(t *testing.T) {
	siteDir := upTestSetup(t, tierLight)
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	png = append(png, bytes.Repeat([]byte{7}, 300<<10)...) // 300KB，正常网页图

	w := doUpload(t, "mysite", "logo.png", png)
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("正常图被拒了：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(siteDir, "logo.png")); err != nil {
		t.Fatalf("正常图没落盘：%v", err)
	}
}

// 音频按档卡，别把 mp3 当视频误杀
func TestUploadAcceptsSmallAudio(t *testing.T) {
	siteDir := upTestSetup(t, tierLight)
	mp3 := []byte("ID3\x04\x00\x00\x00\x00\x00\x00")
	mp3 = append(mp3, make([]byte, 1024)...)

	w := doUpload(t, "mysite", "bgm.mp3", mp3)
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("小音频被拒了：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(siteDir, "bgm.mp3")); err != nil {
		t.Fatalf("音频没落盘：%v", err)
	}
}

// 二进制文件头里带 ftyp 但其实是普通文件的边界：别把 .zip 之类误判
func TestSniffDoesNotPanicOnShortHead(t *testing.T) {
	for _, h := range [][]byte{nil, {1}, {0, 0}, {0, 0, 0, 0}} {
		_ = sniffUpKind(h, "a.jpg")
	}
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], 0x18)
	_ = sniffUpKind(buf[:], "x")
}

// AI 发布侧也要守同一套规矩：别人让 AI 生成页面顺手塞个视频，不能从这条路进来
func TestAIScanRejectsVideoAndOversizeImage(t *testing.T) {
	_ = aiTestEnv(t)
	oldDB := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = oldDB })
	site := aiTestSite(t, 1, "s1")

	// 1) mp4 一律拒，且要告诉 AI 怎么办
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<!doctype html><h1>hi</h1>"},
		{name: "clip.mp4", body: "\x00\x00\x00\x18ftypisom" + strings.Repeat("\x00", 4000)},
	})
	res, err := aiScanPackage(pkg, t.TempDir(), site.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range res.Violations {
		if v.Error == "VIDEO_NOT_ALLOWED" {
			found = true
			if !strings.Contains(v.Action, "B 站") {
				t.Fatalf("拒了视频却没指路：%q", v.Action)
			}
		}
	}
	if !found {
		t.Fatalf("包里的 mp4 没被拦：%+v", res.Violations)
	}

	// 2) 省流量档下 3MB 的图也拒（别人拿 8K 原图当网页背景就是这种）
	db.Settings[setUploadTier] = tierLight
	pkg2 := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<!doctype html><h1>hi</h1>"},
		{name: "bg.png", body: aiTinyPNG + strings.Repeat("\x00", 3<<20)},
	})
	res2, err := aiScanPackage(pkg2, t.TempDir(), site.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	hit := false
	for _, v := range res2.Violations {
		if v.Error == "FILE_TOO_LARGE" {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("3MB 的图在省流量档没被拦：%+v", res2.Violations)
	}

	// 3) 同一张放在放开档（5MB）就该放行
	db.Settings[setUploadTier] = tierOpen
	res3, err := aiScanPackage(pkg2, t.TempDir(), site.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range res3.Violations {
		if v.Error == "FILE_TOO_LARGE" {
			t.Fatalf("放开档还拦 3MB 的图：%+v", res3.Violations)
		}
	}
}

// ===== 原 upload_test.go =====
// 上传写到一半失败，原来那个文件必须原封不动。
// 直接往目标写的话，磁盘一满就把人家首页毁成半截 —— 而提示只说"写入失败"，
// 用户以为没改动，回头一看网站白了。

func uploadReq(t *testing.T, siteName, fileName, content string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", siteName)
	fw, err := mw.CreateFormFile("file", fileName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/api/files/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestUploadFailureKeepsOldFile(t *testing.T) {
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = oldRoot }()

	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldDBPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	defer func() { db = old }()

	siteDir := filepath.Join(NginxWebRoot, "mysite")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(siteDir, "index.html")
	if err := os.WriteFile(index, []byte("<h1>原来的首页</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 模拟写到一半磁盘满了
	oldCopy := fileCopy
	fileCopy = func(dst io.Writer, src io.Reader) (int64, error) {
		_, _ = src.Read(make([]byte, 4)) // 假装写了几个字节
		return 0, errors.New("no space left on device")
	}
	defer func() { fileCopy = oldCopy }()

	// 目标同名，带上"确认覆盖"，让流程真的走到写入那一步
	r := uploadReq(t, "mysite", "index.html", "<h1>新首页</h1>")
	r.Header.Set("X-Sanyi-Overwrite", "1")
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w := httptest.NewRecorder()
	apiFilesUpload(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("接口应正常返回业务错误，实际 HTTP %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"code":1`) {
		t.Fatalf("写入失败却没报错：%s", w.Body.String())
	}

	// 关键：原文件一个字节都不能变
	got, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("原文件没了：%v", err)
	}
	if string(got) != "<h1>原来的首页</h1>" {
		t.Fatalf("上传失败却把原文件改掉了：%q", string(got))
	}

	// 临时文件也不能留在站点目录里
	entries, _ := os.ReadDir(siteDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".sanyi-upload-") {
			t.Fatalf("失败后临时文件没清理：%s，站目录里会越堆越多", e.Name())
		}
	}
}

// 同名文件不能再默默顶掉：先问一句；确认覆盖后旧文件进回收站，能捞回来。
func TestUploadSameNameAsksFirst(t *testing.T) {
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = oldRoot }()

	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()

	oldDBPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldDBPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	// 测试里的会话常常不带 UID（等于 0），所以 0 和 1 两个 id 都种上管理员，这两条只在测试里存在
	db.Users = []User{{ID: 0, Username: "admin", Role: RoleAdmin, Status: 1}, {ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	defer func() { db = old }()

	siteDir := filepath.Join(NginxWebRoot, "mysite")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(siteDir, "index.html")
	if err := os.WriteFile(index, []byte("旧"), 0o640); err != nil {
		t.Fatal(err)
	}

	// 第一次：撞同名，只问一句，一个字节都不能动
	r := uploadReq(t, "mysite", "index.html", "新内容")
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w := httptest.NewRecorder()
	apiFilesUpload(w, r)
	if !strings.Contains(w.Body.String(), `"code":2`) {
		t.Fatalf("同名时应该先问一句，实际：%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "同名文件") {
		t.Fatalf("提示得说清是同名文件：%s", w.Body.String())
	}
	if got, _ := os.ReadFile(index); string(got) != "旧" {
		t.Fatalf("没确认就把原文件顶掉了：%q", string(got))
	}

	// 第二次：确认覆盖，才真替换；旧文件进回收站
	r2 := uploadReq(t, "mysite", "index.html", "新内容")
	r2.Header.Set("X-Sanyi-Overwrite", "1")
	r2 = r2.WithContext(context.WithValue(r2.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	w2 := httptest.NewRecorder()
	apiFilesUpload(w2, r2)
	if !strings.Contains(w2.Body.String(), `"code":0`) {
		t.Fatalf("确认覆盖后仍然失败：%s", w2.Body.String())
	}
	got, _ := os.ReadFile(index)
	if string(got) != "新内容" {
		t.Fatalf("内容没换成新的：%q", string(got))
	}
	// 权限要沿用原来的，不能变成 0600 —— 那样 nginx 就读不到了
	fi, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("覆盖后权限被改成了 %v，nginx 可能读不到", fi.Mode().Perm())
	}
	if len(db.Trash) != 1 {
		t.Fatalf("旧文件应该进回收站，实际回收站有 %d 条", len(db.Trash))
	}
	bak, rerr := os.ReadFile(trashItemPath(db.Trash[0].ID))
	if rerr != nil {
		t.Fatalf("回收站里的文件读不到：%v", rerr)
	}
	if string(bak) != "旧" {
		t.Fatalf("回收站里不是旧内容：%q", string(bak))
	}
}

// ===== 原 upload_lock_test.go =====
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
