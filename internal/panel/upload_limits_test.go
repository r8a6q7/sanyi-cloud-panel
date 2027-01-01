package panel

// 网站里能放多大的文件：认类型、按档卡、视频一律不收。
//
// 这一组测试守的是三件容易出事的地方：
//   1) 把 .mp4 改成 .jpg 也不能进——判断看文件头，不看名字
//   2) 图片超了当年的上限，必须当场拒，不能先写满再删
//   3) 档位算出来不能自相矛盾（合计比单个还小，等于什么都传不上去）

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
