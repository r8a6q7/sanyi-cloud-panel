package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 update_test.go 的文件头注释 =====
// 自更新的三处关键逻辑：版本比较、下载校验、升级脚本。
// 脚本部分是重点——它不是"生成一段字符串"就完了，而是真的跑起来验：
// 成功一次、失败回滚一次，两种结局都要看到实际文件变化。

// ===== 原 update_test.go =====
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

// ===== 原 update_apply_lock_test.go =====
// updateApplyPost 走真 storeGuard 点一次升级。
func updateApplyPost(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	h := storeGuard(http.HandlerFunc(apiUpdateApply))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("POST", "/api/update/apply", "{}"))
	return w
}

// stubUpgrade 把升级里所有"碰机器/碰网络"的地方换成替身，返回过程记录。
type upgradeStub struct {
	lockFreeDuringStage bool
	scriptPath          string
	scriptBody          string
	// phaseAtStart 是起脚本那一刻结果文件里的阶段：必须是 PENDING，
	// 否则前端在"点了按钮、脚本还没写第一行"的空档会读到上一轮的旧结论。
	phaseAtStart string
}

func stubUpgrade(t *testing.T, s *upgradeStub) {
	t.Helper()

	oldBase, oldData, oldPort := BaseDir, DataDir, Port
	BaseDir = t.TempDir()
	DataDir = t.TempDir()
	Port = 18081
	if err := os.MkdirAll(filepath.Join(BaseDir, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { BaseDir, DataDir, Port = oldBase, oldData, oldPort })

	oldFetch := updateFetchLatest
	updateFetchLatest = func() (*updateRelease, error) {
		return &updateRelease{Tag: "v99.0.0", Body: "测试版"}, nil
	}
	t.Cleanup(func() { updateFetchLatest = oldFetch })

	oldStage := updateStageRun
	updateStageRun = func(rel *updateRelease, arch, stage string) (*stagedUpdate, error) {
		// 这里就是"下载 + 校验"那几秒到几十秒：外面不许有锁
		if storeMu.TryLock() {
			storeMu.Unlock()
			s.lockFreeDuringStage = true
		}
		bin := filepath.Join(stage, "sanyi-panel.new")
		web := filepath.Join(stage, "web.tar.gz")
		if err := os.MkdirAll(stage, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(bin, []byte("fake-bin"), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(web, []byte("fake-web"), 0o600); err != nil {
			return nil, err
		}
		if !strings.Contains(rel.Version(), "99.") {
			t.Errorf("下载时拿到的版本不对：%s", rel.Version())
		}
		return &stagedUpdate{Bin: bin, Web: web}, nil
	}
	t.Cleanup(func() { updateStageRun = oldStage })

	oldSvc := updateServiceUnit
	updateServiceUnit = func() string { return "demo-panel-test" }
	t.Cleanup(func() { updateServiceUnit = oldSvc })

	oldStart := updateStartUnit
	updateStartUnit = func(unit, desc, scriptPath string) error {
		s.scriptPath = scriptPath
		if body, err := os.ReadFile(scriptPath); err == nil {
			s.scriptBody = string(body)
		}
		if res := readUpdateResult(); res != nil {
			s.phaseAtStart = res.Phase
		}
		if !strings.HasPrefix(unit, "sanyi-panel-upgrade-") {
			t.Errorf("独立单元名不对：%s", unit)
		}
		return nil
	}
	t.Cleanup(func() { updateStartUnit = oldStart })

	oldEuid := updateGeteuid
	updateGeteuid = func() int { return 0 }
	t.Cleanup(func() { updateGeteuid = oldEuid })
}

func TestUpdateApplyRunsOffGlobalLock(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)

	w := updateApplyPost(t)

	var resp struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是合法 JSON：%s", w.Body.String())
	}
	if resp.Code != 0 || resp.Data["to"] != "99.0.0" {
		t.Fatalf("该开始升级到 99.0.0：%s", w.Body.String())
	}
	if !stub.lockFreeDuringStage {
		t.Fatal("下载校验那段占着全局锁，面板会卡几十秒")
	}
	if stub.scriptPath == "" || !strings.Contains(stub.scriptBody, "99.0.0") {
		t.Fatalf("升级脚本没生成好：%q", stub.scriptBody)
	}
	// 结果文件要写成"进行中"，前端才有进度可轮询
	res := readUpdateResult()
	if res == nil || res.Phase != "PENDING" || res.Version != "99.0.0" {
		t.Fatalf("升级结果文件没写成进行中：%+v", res)
	}

	// 操作日志：记了、写清从哪升到哪、而且落了盘
	found := false
	for _, op := range db.Ops {
		if op.Action == "面板升级" && strings.Contains(op.Detail, "99.0.0") {
			found = true
		}
	}
	if !found {
		t.Fatal("点了升级却没记操作日志")
	}
	saved, err := os.ReadFile(DBPath)
	if err != nil || !strings.Contains(string(saved), "面板升级") {
		t.Fatalf("升级日志没落盘，面板一重启就丢了：err=%v", err)
	}
}

// 重复点：上一次还没跑完（结果文件是进行中）时，第二次要当场拦住，
// 不能起两个升级脚本互相踩。
func TestUpdateApplyRejectsWhilePreviousRunning(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)

	if err := writeUpdateResult("PENDING", "99.0.0", "正在换程序"); err != nil {
		t.Fatal(err)
	}
	started := false
	oldStart := updateStartUnit
	updateStartUnit = func(unit, desc, scriptPath string) error {
		started = true
		return nil
	}
	t.Cleanup(func() { updateStartUnit = oldStart })

	w := updateApplyPost(t)
	if !strings.Contains(w.Body.String(), "上一次升级还没跑完") {
		t.Fatalf("该拦住重复点击：%s", w.Body.String())
	}
	if started {
		t.Fatal("重复点击居然又起了一个升级单元")
	}
}

// 版本比线上还新（自己编译的版本）时不许"升级"，免得把新程序换成旧的。
func TestUpdateApplyRefusesDowngrade(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)

	oldFetch := updateFetchLatest
	updateFetchLatest = func() (*updateRelease, error) {
		return &updateRelease{Tag: "v0.0.1"}, nil
	}
	t.Cleanup(func() { updateFetchLatest = oldFetch })

	w := updateApplyPost(t)
	if !strings.Contains(w.Body.String(), "不自动降级") {
		t.Fatalf("该拒绝降级：%s", w.Body.String())
	}
	for _, op := range db.Ops {
		if op.Action == "面板升级" {
			t.Fatal("没升级却记了升级日志")
		}
	}
}

// 已经是最新版时点升级：这是正常结果，不该回失败码，更不能被最外层记进反馈账本。
// 以前这里回 failJSON，用户点开反馈就看见一条"不用升"，当成面板还在报错。
func TestUpdateApplyAlreadyLatestIsNormal(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)

	oldFetch := updateFetchLatest
	updateFetchLatest = func() (*updateRelease, error) {
		return &updateRelease{Tag: "v" + PanelVersion, Body: "同版"}, nil
	}
	t.Cleanup(func() { updateFetchLatest = oldFetch })

	before := len(feedbackSnapshot())
	h := recordErrors(storeGuard(http.HandlerFunc(apiUpdateApply)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("POST", "/api/update/apply", "{}"))

	var resp struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
		Msg  string         `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是合法 JSON：%s", w.Body.String())
	}
	if resp.Code != 0 {
		t.Fatalf("已经最新是正常结果，不该回失败码：%s", w.Body.String())
	}
	if resp.Data["already_latest"] != true {
		t.Fatalf("该告诉前端「已经最新」：%s", w.Body.String())
	}
	if !strings.Contains(resp.Msg, "不用升") {
		t.Fatalf("该说清不用升：%s", w.Body.String())
	}
	if stub.scriptPath != "" {
		t.Fatal("已经最新却起了升级脚本")
	}
	if got := len(feedbackSnapshot()); got != before {
		t.Fatalf("正常结果被记进了反馈账本：%d -> %d", before, got)
	}
}

// 升级成功后要连「留旧网页」那份副本一起收掉，不然每升一次就多躺一份旧网页目录。
// 2026-12-30 发版时在真机上看到 /www/test-deploy/web.old 留着才发现。
func TestUpgradeScriptCleansOldWebOnSuccess(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)
	w := updateApplyPost(t)
	if w.Code != http.StatusOK {
		t.Fatalf("这次升级没启动：%s", w.Body.String())
	}
	if stub.scriptBody == "" {
		t.Fatal("没拿到升级脚本")
	}
	// 成功那一支（say OK 之后那行）必须把 WEB_OLD 也删掉
	idx := strings.Index(stub.scriptBody, "say OK")
	if idx < 0 {
		t.Fatalf("脚本里没有成功分支：\n%s", stub.scriptBody)
	}
	tail := stub.scriptBody[idx:]
	if !strings.Contains(tail, `"$WEB_OLD"`) {
		t.Fatalf("成功分支没删掉旧网页副本：\n%s", tail[:200])
	}
}

// 起脚本之前就得把结果文件写成「进行中」。
// 反过来的话，从点了按钮到脚本写第一行之间的空档，前端轮询读到的还是上一次升级的
// 结论（OK / ROLLBACK），于是升成功了却先红字报"已经退回旧版"——2026-12-31 真机上
// 用户看到的就是这个：提示失败、刷新又是新版。
func TestUpdateApplyWritesPendingBeforeStarting(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)
	w := updateApplyPost(t)
	if w.Code != http.StatusOK {
		t.Fatalf("这次升级没启动：%s", w.Body.String())
	}
	if stub.phaseAtStart != "PENDING" {
		t.Fatalf("起脚本那一刻结果文件是 %q，应该是 PENDING", stub.phaseAtStart)
	}
}

// 脚本没起来（没有 systemd-run 之类）时要撤掉那条「进行中」，
// 不然下一次点击会被"上一次升级还没跑完"拦住，等于点不动了。
func TestUpdateApplyClearsPendingWhenStartFails(t *testing.T) {
	testSite(t)
	stub := &upgradeStub{}
	stubUpgrade(t, stub)
	oldStart := updateStartUnit
	updateStartUnit = func(unit, desc, scriptPath string) error { return errors.New("没有 systemd-run") }
	t.Cleanup(func() { updateStartUnit = oldStart })

	w := updateApplyPost(t)
	if !strings.Contains(w.Body.String(), "起不了升级进程") {
		t.Fatalf("该回报起不了升级进程：%s", w.Body.String())
	}
	if res := readUpdateResult(); res != nil {
		t.Fatalf("脚本没起来还留着记录，下次点击会被拦住：%+v", res)
	}
}

// 脚本开头那条占位必须是「进行中」，不能是「失败」。
// 以前这里写 FAIL，脚本正常跑的那几十秒里前端一读就把"正在升级"当成"已经退回"，
// 用户看到红字、刷新又是新版（2026-12-31 真机）。被硬杀的情况交给 10 分钟超时兜。
func TestUpgradeScriptPlaceholderIsPendingNotFailure(t *testing.T) {
	p := upgradePlan{
		Bin: "/opt/sanyi/sanyi-panel", NewBin: "/opt/sanyi/update/dl-x/sanyi-panel",
		WebDir: "/opt/sanyi/web", NewWeb: "/opt/sanyi/update/dl-x/web.tar.gz",
		Service: "sanyi-panel", Port: 8888, Result: "/opt/sanyi/data/update/result.txt",
		From: "2.0.5", To: "2.0.6", Stage: "/opt/sanyi/update/dl-x", Log: "/opt/sanyi/data/update/last-upgrade.log",
	}
	script := p.script()
	if !strings.Contains(script, `say PENDING "$TO"`) {
		t.Fatalf("脚本开头的占位该写 PENDING：\n%s", script[:600])
	}
	if strings.Contains(script, "升级中断") {
		t.Fatal("脚本里还留着「升级中断」那条 FAIL 占位，前端会误报失败")
	}
}

// ===== 原 update_mismatch_test.go =====
func withFakeUpdateUnit(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir = dir
	updateSelfBinary = func() string { return filepath.Join(dir, "sanyi-panel") }
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// 两边指向不同文件：拦住，并说清两边分别是哪个。
func TestUpdateBinaryMismatch(t *testing.T) {
	dir := t.TempDir()
	withFakeUpdateUnit(t, "ExecStart="+filepath.Join(dir, "sanyi-panel")+" --port 7475\n")
	// 这里 updateSelfBinary 指向临时目录里的同名文件，跟 unit 里写的不是同一个
	if why := updateBinaryMismatch("sanyi-panel"); why == "" {
		t.Fatalf("两边不是同一个文件，该拦")
	}
}

func TestUpdateBinaryMismatchSameFile(t *testing.T) {
	// unit 与自身指向同一个文件：放行
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir = dir
	bin := filepath.Join(dir, "sanyi-panel")
	updateSelfBinary = func() string { return bin }
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"),
		[]byte("ExecStart="+bin+" --port 7475 --host 0.0.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("同一个文件不该拦，实际：%s", why)
	}
}

func TestUpdateBinaryMismatchSymlink(t *testing.T) {
	// 一个是软链、一个是真路径，指同一个文件：放行
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir = dir
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	real := filepath.Join(dir, "real-bin")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "sanyi-panel")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	updateSelfBinary = func() string { return real }
	if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"),
		[]byte("ExecStart="+link+" --port 7475\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("软链指同一个文件不该拦，实际：%s", why)
	}
}

// 判不出来就不拦：读不到 unit、unit 里没 ExecStart、拿不到自身路径，都放行。
func TestUpdateBinaryMismatchNoOpinion(t *testing.T) {
	// 1. unit 文件根本不在
	withFakeUpdateUnit(t, "")
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("读不到 unit 不该拦，实际：%s", why)
	}
	// 2. unit 里没有 ExecStart（比如是别的写法）
	withFakeUpdateUnit(t, "Description=三亿控云面板\n[Service]\nType=simple\n")
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("没有 ExecStart 不该拦，实际：%s", why)
	}
	// 3. 拿不到自身路径
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir, updateSelfBinary = dir, func() string { return "" }
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"),
		[]byte("ExecStart=/opt/whatever/sanyi-panel\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("拿不到自身路径不该拦，实际：%s", why)
	}
}

// ExecStart 的几种写法都要认得出程序本身（引号包路径、前面带 -）。
func TestUnitExecStartParsing(t *testing.T) {
	cases := []struct{ body, want string }{
		{"ExecStart=/www/test-deploy/sanyi-panel --port 7475\n", "/www/test-deploy/sanyi-panel"},
		{"ExecStart=\"/opt/面板 目录/sanyi-panel\" --port 1\n", "/opt/面板 目录/sanyi-panel"},
		{"ExecStart=-/opt/x/sanyi-panel --port 1\n", "/opt/x/sanyi-panel"},
		{"Type=simple\nExecStart=/a/b\n", "/a/b"},
		{"Type=simple\n", ""},
	}
	for _, c := range cases {
		dir := t.TempDir()
		old := updateUnitDir
		updateUnitDir = dir
		if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"), []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := unitExecStart("sanyi-panel"); got != c.want {
			t.Errorf("body=%q 该解析出 %q，实际 %q", c.body, c.want, got)
		}
		updateUnitDir = old
	}
}

// ===== 原 update_status_test.go =====
func writeResultFile(t *testing.T, body string) {
	t.Helper()
	dir := filepath.Join(DataDir, updateDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, updateResultName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func callUpdateStatus(t *testing.T) string {
	t.Helper()
	w := httptest.NewRecorder()
	apiUpdateStatus(w, httptest.NewRequest("GET", "/api/update/status", nil))
	return w.Body.String()
}

func TestUpdateStatusIgnoresStaleResult(t *testing.T) {
	withTestStore(t)
	withTempDataDir(t)

	// 没有记录：什么都没有
	if body := callUpdateStatus(t); strings.Contains(body, `"result":{`) {
		t.Fatalf("没有记录不该返回结果：%s", body)
	}

	// 记录里的版本是旧版：不返回（不然会跟当前版本号打架）
	writeResultFile(t, "OK|1.0.0|假装是上次升的")
	if body := callUpdateStatus(t); strings.Contains(body, `"result":{`) {
		t.Fatalf("版本对不上时不该返回结果：%s", body)
	}

	// 记录里的版本正好是现在这个：正常返回
	writeResultFile(t, "OK|"+PanelVersion+"|已经升到 "+PanelVersion)
	body := callUpdateStatus(t)
	if !strings.Contains(body, `"result":{`) || !strings.Contains(body, `"phase":"OK"`) {
		t.Fatalf("版本一致时该返回结果：%s", body)
	}

	// PENDING 照旧返回（它本来就在半路上，前端另有说法，不按版本判）
	writeResultFile(t, "PENDING|0.0.9|正在换")
	if body := callUpdateStatus(t); !strings.Contains(body, `"phase":"PENDING"`) {
		t.Fatalf("PENDING 该照旧返回：%s", body)
	}
}
