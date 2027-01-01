package panel

// 「点升级」这条：下载十几兆、验签、写脚本、交 systemd，全程在锁外；
// 写锁只包最后记日志那一下。
//
// 两件事要钉住：
//   1. 准备阶段（下载/校验）外面绝对不能有全局锁——那时候是几秒到几十秒；
//   2. 「面板升级」这条日志必须落盘。以前它只 logOp 不 save，而升级本来就要
//      重启面板，等于这条记录永远不会留在台账里，事后翻操作日志看不到谁升的级。

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
