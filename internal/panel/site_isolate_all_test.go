package panel

import (
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// 挑站只看三样：开了 PHP、写了版本、还没独立。纯静态站和已独立的不该出现。
func TestLoosePHPSitesPicksOnlyUnisolatedPHP(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{
		{ID: 1, Name: "static1", PHPEnabled: 0, Isolated: 0, Status: 1},
		{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 0, Status: 1},
		{ID: 3, Name: "phpsafe", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 1, Status: 1},
		{ID: 4, Name: "phpstop", PHPEnabled: 1, PHPVersion: "8.3", Isolated: 0, Status: 0},
		{ID: 5, Name: "phpnover", PHPEnabled: 1, PHPVersion: "", Isolated: 0, Status: 1},
	}
	storeMu.Unlock()

	got := loosePHPSites()
	names := map[string]bool{}
	for _, s := range got {
		names[s.Name] = true
	}
	if !names["phpnew"] || !names["phpstop"] {
		t.Fatalf("开着 PHP 又没独立的站都该选中（含停用的），实际：%v", names)
	}
	for _, bad := range []string{"static1", "phpsafe", "phpnover"} {
		if names[bad] {
			t.Fatalf("%s 不该被选中", bad)
		}
	}
}

// 没有要改的站时不该起任务，直接一句话回话。
func TestIsolateAllNoWork(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 1, Name: "static1", PHPEnabled: 0, Status: 1}}
	storeMu.Unlock()

	called := false
	old := isolateAllRun
	isolateAllRun = func(stage func(string)) error { called = true; return nil }
	defer func() { isolateAllRun = old }()

	w := httptest.NewRecorder()
	apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
	if called {
		t.Fatal("没有要改的站，不该真起任务")
	}
	var resp struct {
		Data struct {
			Started bool   `json:"started"`
			Reason  string `json:"reason"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Data.Started {
		t.Fatalf("不该回 started=true：%s", w.Body.String())
	}
	if resp.Data.Reason == "" {
		t.Fatal("得说清为什么没起")
	}
}

// 有活时接口只占坑就回话，真活在后台上跑；跑完结果里逐站有账。
func TestIsolateAllStartsAndReports(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Status: 1}}
	storeMu.Unlock()

	done := make(chan struct{})
	old := isolateAllRun
	isolateAllRun = func(stage func(string)) error {
		stage("正在把 phpnew 换成它自己的运行身份（1/1）")
		isolateAllJob.setResult(isolateAllReport{
			Total:  1,
			Done:   []string{"phpnew"},
			Failed: []isolateFail{{Name: "lost", Reason: "配置没能重新发出去"}},
		})
		isolateAllJob.setFinal("1 个站改好了，1 个没改成")
		close(done)
		return nil
	}
	defer func() { isolateAllRun = old }()

	w := httptest.NewRecorder()
	apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
	var resp struct {
		Data struct {
			Started bool `json:"started"`
			Total   int  `json:"total"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.Data.Started || resp.Data.Total != 1 {
		t.Fatalf("该起了任务并报总数：%s", w.Body.String())
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	// 收尾那一刻可能还没落（finish 在 logOp 之后），等一下再看快照
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sn := isolateAllJob.snapshot()
		if sn["running"] == false {
			if sn["ok"] != true {
				t.Fatalf("该算跑完了：%v", sn)
			}
			rep, _ := json.Marshal(sn["result"])
			if len(rep) == 0 || string(rep) == "null" {
				t.Fatal("结果里没有逐站账")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("任务一直没结束")
}

// 已经有长任务在跑时不能并行起第二个：两个都在改属主会互相踩。
func TestIsolateAllRefusesWhenBusy(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Status: 1}}
	storeMu.Unlock()

	isolateAllJob.mu.Lock()
	isolateAllJob.running = true
	isolateAllJob.stage = "正在把某站换成它自己的运行身份（2/5）"
	isolateAllJob.mu.Unlock()
	defer func() {
		isolateAllJob.mu.Lock()
		isolateAllJob.running = false
		isolateAllJob.stage = ""
		isolateAllJob.mu.Unlock()
	}()

	w := httptest.NewRecorder()
	apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
	if w.Code != 200 && w.Code != 0 {
		t.Logf("code=%d", w.Code)
	}
	body := w.Body.String()
	if !contains(body, "正在把某站换成它自己的运行身份") {
		t.Fatalf("拒绝时该把正在干什么说出来：%s", body)
	}
}

// 报告结构要能被页面直接读：done 是站名数组，failed 里带原因。
func TestIsolateAllReportShape(t *testing.T) {
	rep := isolateAllReport{
		Total:  2,
		Done:   []string{"a"},
		Failed: []isolateFail{{Name: "b", Reason: "原因"}},
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	_ = json.Unmarshal(b, &back)
	if _, ok := back["done"].([]any); !ok {
		t.Fatalf("done 应该是数组：%s", b)
	}
	if f, ok := back["failed"].([]any); !ok || len(f) != 1 {
		t.Fatalf("failed 应该是一条条带原因的：%s", b)
	}
}

// 并发点两次，只能起一个。
func TestIsolateAllSingleFlight(t *testing.T) {
	testSite(t)
	storeMu.Lock()
	db.Sites = []Site{{ID: 2, Name: "phpnew", PHPEnabled: 1, PHPVersion: "8.3", Status: 1}}
	storeMu.Unlock()

	gate := make(chan struct{})
	old := isolateAllRun
	isolateAllRun = func(stage func(string)) error {
		<-gate
		return nil
	}
	defer func() { isolateAllRun = old }()

	var wg sync.WaitGroup
	started := 0
	var mu sync.Mutex
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			apiSitesIsolateAll(w, testReq("POST", "/api/sites/isolate-all", "{}"))
			var r struct {
				Data struct {
					Started bool `json:"started"`
				} `json:"data"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &r)
			if r.Data.Started {
				mu.Lock()
				started++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(gate)
	if started != 1 {
		t.Fatalf("两次点击只能起一个任务，实际起了 %d 个", started)
	}
	// 等后台真正收尾，免得留个 running=true 影响后面的用例
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if isolateAllJob.snapshot()["running"] == false {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
