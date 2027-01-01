// 自更新的三处关键逻辑：版本比较、下载校验、升级脚本。
// 脚本部分是重点——它不是"生成一段字符串"就完了，而是真的跑起来验：
// 成功一次、失败回滚一次，两种结局都要看到实际文件变化。
package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareVer(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.3.0", "1.4.0", -1},
		{"1.4.0", "1.3.0", 1},
		{"1.3.0", "1.3.0", 0},
		{"v1.4.0", "1.4.0", 0},
		{"1.4", "1.4.0", 0},
		{"1.4.0-beta1", "1.4.0", 0},
		{"1.10.0", "1.9.9", 1}, // 不能按字符串比：10 比 9 大
		{"2.0.0", "1.99.99", 1},
		{"乱七八糟", "1.0.0", -2},
		{"", "1.0.0", -2},
	}
	for _, c := range cases {
		if got := compareVer(c.a, c.b); got != c.want {
			t.Errorf("compareVer(%q,%q)=%d，应该是 %d", c.a, c.b, got, c.want)
		}
	}
}

func TestParseChecksums(t *testing.T) {
	raw := []byte(`# 三亿控云 v9.9.9
` + strings.Repeat("a", 64) + `  sanyi-panel-linux-amd64
` + strings.Repeat("b", 64) + ` *sanyi-panel-web.tar.gz

不是校验行的东西
` + strings.Repeat("c", 10) + `  太短了不算
`)
	m := parseChecksums(raw)
	if got := m["sanyi-panel-linux-amd64"]; got != strings.Repeat("a", 64) {
		t.Errorf("amd64 校验值没取对：%q", got)
	}
	if got := m["sanyi-panel-web.tar.gz"]; got != strings.Repeat("b", 64) {
		t.Errorf("带 * 前缀的没处理：%q", got)
	}
	if len(m) != 2 {
		t.Errorf("只该收下两条，实际 %d 条：%v", len(m), m)
	}
}

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fakeAssets 起一个本地"发布页"，把资产换成 updateAssetURLs 的返回。
func fakeAssets(t *testing.T, files map[string][]byte) *updateRelease {
	t.Helper()
	mux := http.NewServeMux()
	for name, data := range files {
		d := data
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(d)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	old := updateAssetURLs
	updateAssetURLs = func(_ *updateRelease, asset string) []string { return []string{srv.URL + "/" + asset} }
	t.Cleanup(func() { updateAssetURLs = old })
	return &updateRelease{Tag: "v9.9.9", Source: "test"}
}

func makeChecksums(files map[string][]byte, extra map[string]string) []byte {
	var b strings.Builder
	for name, data := range files {
		fmt.Fprintf(&b, "%s  %s\n", shaHex(data), name)
	}
	for name, sum := range extra {
		fmt.Fprintf(&b, "%s  %s\n", sum, name)
	}
	return []byte(b.String())
}

var (
	fakeELF = append([]byte{0x7f, 'E', 'L', 'F'}, []byte("假装是新程序")...)
	fakeGz  = append([]byte{0x1f, 0x8b}, []byte("假装是网页包")...)
)

func TestStageUpdateOK(t *testing.T) {
	files := map[string][]byte{
		"sanyi-panel-linux-amd64": fakeELF,
		"sanyi-panel-web.tar.gz":  fakeGz,
	}
	files["checksums.txt"] = makeChecksums(files, nil)
	rel := fakeAssets(t, files)

	got, err := stageUpdate(rel, "amd64", t.TempDir())
	if err != nil {
		t.Fatalf("该成功却失败了：%v", err)
	}
	if !looksLikeELF(got.Bin) || !looksLikeGzip(got.Web) {
		t.Fatalf("下载回来的文件不对：bin=%s web=%s", got.Bin, got.Web)
	}
}

func TestStageUpdateRejectsWrongHash(t *testing.T) {
	files := map[string][]byte{
		"sanyi-panel-linux-amd64": fakeELF,
		"sanyi-panel-web.tar.gz":  fakeGz,
	}
	// 校验值故意写成别的：模拟半路被替换
	files["checksums.txt"] = makeChecksums(files, map[string]string{
		"sanyi-panel-linux-amd64": strings.Repeat("0", 64),
	})
	rel := fakeAssets(t, files)

	_, err := stageUpdate(rel, "amd64", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "校验不通过") {
		t.Fatalf("校验值不对就该拒绝，实际：%v", err)
	}
}

func TestStageUpdateRejectsNonELF(t *testing.T) {
	files := map[string][]byte{
		"sanyi-panel-linux-amd64": []byte("<html>这里是登录页</html>"), // 被代理换成网页
		"sanyi-panel-web.tar.gz":  fakeGz,
	}
	files["checksums.txt"] = makeChecksums(files, nil)
	rel := fakeAssets(t, files)

	_, err := stageUpdate(rel, "amd64", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "不是可执行程序") {
		t.Fatalf("内容不是程序就该拒绝，实际：%v", err)
	}
}

func TestStageUpdateRejectsMissingChecksums(t *testing.T) {
	files := map[string][]byte{
		"sanyi-panel-linux-amd64": fakeELF,
		"sanyi-panel-web.tar.gz":  fakeGz,
	}
	rel := fakeAssets(t, files) // 没放 checksums.txt

	_, err := stageUpdate(rel, "amd64", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "没带校验文件") {
		t.Fatalf("没有校验文件就该拒绝，实际：%v", err)
	}
}

func TestStageUpdateRejectsMissingWebPackage(t *testing.T) {
	files := map[string][]byte{
		"sanyi-panel-linux-amd64": fakeELF,
	}
	files["checksums.txt"] = makeChecksums(files, nil) // 只登记了程序
	rel := fakeAssets(t, files)

	_, err := stageUpdate(rel, "amd64", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "没带网页包") {
		t.Fatalf("缺网页包就该拒绝，实际：%v", err)
	}
}

// ---------- 升级脚本：真跑 ----------

type sandbox struct {
	root string
	bin  string
	web  string
	res  string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	root := t.TempDir()
	sb := &sandbox{
		root: root,
		bin:  filepath.Join(root, "sanyi-panel"),
		web:  filepath.Join(root, "web"),
		res:  filepath.Join(root, "result.txt"),
	}
	if err := os.WriteFile(sb.bin, []byte("OLD-BIN"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sb.web, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb.web, "index.html"), []byte("旧页面"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb.web, "VERSION"), []byte("1.3.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return sb
}

// fakeCommands 造一套假命令：systemctl 只记账，curl 由 healthy 决定回不回。
func (sb *sandbox) fakeCommands(t *testing.T, healthy bool) string {
	t.Helper()
	dir := filepath.Join(sb.root, "fakebin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho \"$@\" >> " + filepath.Join(sb.root, "systemctl.log") + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	curl := "#!/bin/sh\nexit 7\n"
	if healthy {
		curl = "#!/bin/sh\necho \"ok " + "9.9.9" + "\"\nexit 0\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// planFor 组一个指向沙箱的升级计划：新程序/新网页包都是真的文件。
func (sb *sandbox) planFor(t *testing.T) upgradePlan {
	t.Helper()
	newBin := filepath.Join(sb.root, "newbin")
	if err := os.WriteFile(newBin, []byte("NEW-BIN"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 造一个真的 tar.gz，里面带页面和 VERSION
	src := filepath.Join(sb.root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("新页面"), 0o644); err != nil {
		t.Fatal(err)
	}
	newWeb := filepath.Join(sb.root, "web.tar.gz")
	if err := exec.Command("tar", "czf", newWeb, "-C", src, ".").Run(); err != nil {
		t.Fatalf("造测试网页包失败：%v", err)
	}
	return upgradePlan{
		Bin: sb.bin, NewBin: newBin,
		WebDir: sb.web, NewWeb: newWeb,
		Service: "sanyi-panel", Port: 8888,
		Result: sb.res, From: "1.3.0", To: "9.9.9",
		Stage: filepath.Join(sb.root, "stage"),
		Log:   filepath.Join(sb.root, "upgrade.log"),
		// 测试里不等待：3 次 × 0 秒
		Attempts: 3, SleepSec: 1,
	}
}

func (sb *sandbox) run(t *testing.T, p upgradePlan, healthy bool) {
	t.Helper()
	fakeDir := sb.fakeCommands(t, healthy)
	script := filepath.Join(sb.root, "upgrade.sh")
	if err := os.WriteFile(script, []byte(p.script()), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", script)
	cmd.Env = []string{"PATH=" + fakeDir + ":/usr/bin:/bin", "HOME=" + sb.root}
	out, _ := cmd.CombinedOutput()
	t.Logf("脚本输出：%s", strings.TrimSpace(string(out)))
}

func (sb *sandbox) result() string {
	b, _ := os.ReadFile(sb.res)
	return strings.TrimSpace(string(b))
}

func TestUpgradeScriptSucceeds(t *testing.T) {
	sb := newSandbox(t)
	p := sb.planFor(t)
	sb.run(t, p, true)

	if got, _ := os.ReadFile(sb.bin); string(got) != "NEW-BIN" {
		t.Fatalf("程序没换成功，现在是：%q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(sb.web, "VERSION")); strings.TrimSpace(string(got)) != "9.9.9" {
		t.Fatalf("网页目录没换（VERSION=%q）", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(sb.web, "index.html")); string(got) != "新页面" {
		t.Fatalf("网页内容没换：%q", string(got))
	}
	if r := sb.result(); !strings.HasPrefix(r, "OK|9.9.9|") {
		t.Fatalf("结果应该是 OK，实际：%q", r)
	}
	// 成功后旧东西要收拾干净，别在系统目录里留 .old
	if _, err := os.Stat(sb.bin + ".old"); err == nil {
		t.Fatal("成功后还留着旧程序，白白占一个可执行文件")
	}
	if _, err := os.Stat(sb.web + ".bad"); err == nil {
		t.Fatal("成功后还留着旧网页目录")
	}
}

func TestUpgradeScriptRollsBackWhenNewVersionNeverComesUp(t *testing.T) {
	sb := newSandbox(t)
	p := sb.planFor(t)
	sb.run(t, p, false) // curl 永远失败 = 新版本没起来

	if got, _ := os.ReadFile(sb.bin); string(got) != "OLD-BIN" {
		t.Fatalf("新版本没起来就必须换回旧程序，现在却是：%q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(sb.web, "index.html")); string(got) != "旧页面" {
		t.Fatalf("网页也要跟着退回，现在是：%q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(sb.web, "VERSION")); strings.TrimSpace(string(got)) != "1.3.0" {
		t.Fatalf("版本号也该退回 1.3.0，现在是：%q", string(got))
	}
	r := sb.result()
	if !strings.HasPrefix(r, "ROLLBACK|1.3.0|") {
		t.Fatalf("结果应该是 ROLLBACK，实际：%q", r)
	}
	// 回滚完不能把"没起来的那份页面"留在系统目录里
	if _, err := os.Stat(sb.web + ".bad"); err == nil {
		t.Fatal("回滚后还留着 web.bad，下次升级会跟它撞名字")
	}
	// 回滚之后也得真的重启一次，不能只换文件
	log, _ := os.ReadFile(filepath.Join(sb.root, "systemctl.log"))
	if !strings.Contains(string(log), "restart sanyi-panel") {
		t.Fatalf("回滚后没重启服务：%q", string(log))
	}
}

// 路径里带空格和单引号是脚本最容易坏的地方（面板装在什么目录都有可能）。
func TestUpgradeScriptSurvivesUglyPaths(t *testing.T) {
	sb := newSandbox(t)
	p := sb.planFor(t)
	ugly := filepath.Join(sb.root, "带 空格 和'引号")
	if err := os.MkdirAll(ugly, 0o755); err != nil {
		t.Fatal(err)
	}
	p.Result = filepath.Join(ugly, "result.txt")
	p.Log = filepath.Join(ugly, "upgrade.log")
	script := filepath.Join(sb.root, "ugly.sh")
	if err := os.WriteFile(script, []byte(p.script()), 0o700); err != nil {
		t.Fatal(err)
	}
	// 先过语法检查：转义错了这里就报错
	if out, err := exec.Command("/bin/sh", "-n", script).CombinedOutput(); err != nil {
		t.Fatalf("生成的脚本语法就不过：%v %s", err, out)
	}
	sb.run(t, p, true)
	// 结果文件这次不在默认位置，得按 p.Result 去读
	raw, _ := os.ReadFile(p.Result)
	if r := strings.TrimSpace(string(raw)); !strings.HasPrefix(r, "OK|") {
		t.Fatalf("路径带空格/引号时脚本坏了，结果：%q", r)
	}
}

func TestReadWriteUpdateResult(t *testing.T) {
	old := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = old })

	if readUpdateResult() != nil {
		t.Fatal("还没有结果文件时不该读出来东西")
	}
	if err := writeUpdateResult("OK", "1.4.0", "已经升到 1.4.0"); err != nil {
		t.Fatal(err)
	}
	res := readUpdateResult()
	if res == nil || res.Phase != "OK" || res.Version != "1.4.0" || res.Msg != "已经升到 1.4.0" {
		t.Fatalf("读写结果对不上：%+v", res)
	}
}

func TestClipTextKeepsUTF8(t *testing.T) {
	s := strings.Repeat("中文", 100)
	got := clipText(s, 7) // 7 正好把一个汉字劈开
	if !utf8Valid(got) {
		t.Fatalf("截断把汉字劈成半个了：%q", got)
	}
}

func utf8Valid(s string) bool {
	for _, r := range s {
		if r == 0xFFFD {
			return false
		}
	}
	return true
}
