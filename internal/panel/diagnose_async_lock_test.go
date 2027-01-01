package panel

// 诊断包：打包丢后台，全局写锁在这期间必须是空的。
//
// 以前打诊断包是同步一条龙：跑一堆命令、把日志和 nginx 配置打成 tar.gz，全程占着写锁。
// 站点和日志一多，点一下整站面板跟着等十几秒，关掉页面还不知道打没打成。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// diagPost 通过真 storeGuard 打一次诊断包（这样才验得到"锁被豁免了"）。
func diagPost(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	h := storeGuard(http.HandlerFunc(apiDiagnoseCreate))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("POST", "/api/diagnose", "{}"))
	return w
}

// 打包期间全局写锁必须空着，打完了要落账、要留一条操作日志。
func TestDiagnoseRunsOffGlobalLock(t *testing.T) {
	testSite(t)
	clearBGJob(diagJob)
	t.Cleanup(func() { clearBGJob(diagJob) })

	oldRun := diagBuildRun
	lockFree := false
	done := make(chan struct{})
	diagBuildRun = func(stage func(string)) error {
		defer close(done)
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		if stage != nil {
			stage("正在打包日志和配置")
		}
		// 跟真实现一样：只在这最后一步落账
		storeMu.Lock()
		item := DiagItem{ID: db.next("diagnostic"), Filename: "diag-test.tar.gz", Size: 1234, CreatedAt: now()}
		db.Diags = append(db.Diags, item)
		db.save()
		storeMu.Unlock()
		diagJob.setResult(map[string]any{"id": item.ID, "size_str": humanSize(item.Size)})
		diagJob.setFinal("诊断包打好了")
		return nil
	}
	t.Cleanup(func() { diagBuildRun = oldRun })

	start := time.Now()
	w := diagPost(t)
	spent := time.Since(start)
	if spent > 400*time.Millisecond {
		t.Fatalf("接口不该等打包，实际等了 %v", spent)
	}
	var resp struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != 0 || resp.Data["started"] != true {
		t.Fatalf("点打诊断包应当立刻回「开始了」：%s", w.Body.String())
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	waitBGIdle(t, diagJob)
	if !lockFree {
		t.Fatal("打诊断包的时候占着全局写锁，全站又会冻住")
	}

	snap := diagJob.snapshot()
	if snap["ok"] != true || snap["stage"] != "诊断包打好了" {
		t.Fatalf("收尾状态不对：%v", snap)
	}
	res, _ := snap["result"].(map[string]any)
	if res == nil || res["id"] == nil {
		t.Fatalf("打完了要把 id 和大小交给页面：%v", snap)
	}
	found := false
	for _, d := range db.Diags {
		if d.Filename == "diag-test.tar.gz" {
			found = true
		}
	}
	if !found {
		t.Fatal("诊断包打完了却没进台账，页面上看不到")
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "生成诊断包" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("打完了却没记操作日志")
	}
}

// 一次只打一个：第二个点击要当场说清楚，而不是两个一起抢磁盘。
func TestDiagnoseSecondClickRejected(t *testing.T) {
	testSite(t)
	clearBGJob(diagJob)
	t.Cleanup(func() { clearBGJob(diagJob) })

	oldRun := diagBuildRun
	release := make(chan struct{})
	entered := make(chan struct{})
	diagBuildRun = func(stage func(string)) error {
		close(entered)
		<-release
		return nil
	}
	t.Cleanup(func() { diagBuildRun = oldRun })

	first := diagPost(t)
	if strings.Contains(first.Body.String(), `"started":true`) == false {
		t.Fatalf("第一次该开跑：%s", first.Body.String())
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}

	second := diagPost(t)
	body := second.Body.String()
	if !strings.Contains(body, "正在打另一个诊断包") {
		t.Fatalf("忙着的时候该说清楚：%s", body)
	}
	close(release)
	waitBGIdle(t, diagJob)
}

// 页面轮询那个接口：打完了要能查到结果。
func TestDiagnoseJobSnapshotHasResult(t *testing.T) {
	testSite(t)
	clearBGJob(diagJob)
	t.Cleanup(func() { clearBGJob(diagJob) })

	oldRun := diagBuildRun
	diagBuildRun = func(stage func(string)) error {
		diagJob.setResult(map[string]any{"id": 7, "size_str": "1.2 MB"})
		diagJob.setFinal("诊断包打好了")
		return nil
	}
	t.Cleanup(func() { diagBuildRun = oldRun })

	diagPost(t)
	waitBGIdle(t, diagJob)

	w := httptest.NewRecorder()
	apiDiagnoseJob(w, testReq("GET", "/api/diagnose/job", ""))
	var resp struct {
		Code int                    `json:"code"`
		Data map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是合法 JSON：%s", w.Body.String())
	}
	if resp.Data["ok"] != true {
		t.Fatalf("该报成功：%v", resp.Data)
	}
	res, _ := resp.Data["result"].(map[string]interface{})
	if res == nil || res["size_str"] != "1.2 MB" {
		t.Fatalf("结果没带给页面：%v", resp.Data)
	}
}
