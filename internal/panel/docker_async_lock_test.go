package panel

// 第 20 项第三刀：装 Docker、启动服务、启停容器都改后台跑。
//
// 这三件事以前是同步请求、还占着全局写锁：装 Docker 要 dnf/apt 装几百兆、
// 起服务要等十几秒轮询、启停容器要等 docker 回话。点一下全站面板跟着等。
//
// 这几条测试盯的是同一件事：活干在锁外面，台账只在收尾时记一条。

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeDockerInstallRun 换掉真的装 Docker，顺便探一下当时有没有人占着全局写锁。
func fakeDockerInstallRun(t *testing.T, lockFree *bool, done chan struct{}) func(func(string)) error {
	t.Helper()
	old := dockerInstallRun
	dockerInstallRun = func(stage func(string)) error {
		defer close(done)
		if storeMu.TryLock() {
			storeMu.Unlock()
			*lockFree = true
		}
		stage("正在装系统包（假装的）")
		time.Sleep(20 * time.Millisecond)
		dockerJob.setFinal("Docker 装好了，已经跑起来")
		return nil
	}
	t.Cleanup(func() { dockerInstallRun = old })
	return dockerInstallRun
}

// 装 Docker 跑在后台：装包那几分钟里全局写锁必须是空的。
func TestDockerInstallRunsOffGlobalLock(t *testing.T) {
	testSite(t)
	clearBGJob(dockerJob)
	t.Cleanup(func() { clearBGJob(dockerJob) })

	lockFree := false
	done := make(chan struct{})
	fakeDockerInstallRun(t, &lockFree, done)

	oldInstalled := dockerInstalledCheck
	dockerInstalledCheck = func() bool { return false }
	t.Cleanup(func() { dockerInstalledCheck = oldInstalled })

	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req := withAdminSession(httptest.NewRequest("POST", "/api/docker/install", strings.NewReader("{}")))
	w := httptest.NewRecorder()
	apiDockerInstall(w, req)

	if !strings.Contains(w.Body.String(), `"started":true`) {
		t.Fatalf("点安装该立刻回开始装了：%s", w.Body.String())
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	if !lockFree {
		t.Fatal("装 Docker 的时候占着全局写锁，全站又会冻住")
	}
	waitBGIdle(t, dockerJob)
	got := dockerJob.snapshot()
	if got["ok"] != true || got["stage"] != "Docker 装好了，已经跑起来" {
		t.Fatalf("收尾状态不对：%v", got)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "安装Docker" {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("装完了却没记操作日志")
	}
}

// 已经在干一件 Docker 的活了，再点别的要说清，别两路一起动同一个 Docker。
func TestDockerRejectsWhileBusy(t *testing.T) {
	testSite(t)
	clearBGJob(dockerJob)
	t.Cleanup(func() { clearBGJob(dockerJob) })

	old := dockerInstallRun
	release := make(chan struct{})
	dockerInstallRun = func(stage func(string)) error {
		<-release
		return nil
	}
	t.Cleanup(func() { dockerInstallRun = old })

	oldInstalled := dockerInstalledCheck
	dockerInstalledCheck = func() bool { return false }
	t.Cleanup(func() { dockerInstalledCheck = oldInstalled })

	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	w := httptest.NewRecorder()
	apiDockerInstall(w, withAdminSession(httptest.NewRequest("POST", "/api/docker/install", strings.NewReader("{}"))))
	if !strings.Contains(w.Body.String(), `"started":true`) {
		t.Fatalf("第一个该开跑：%s", w.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && dockerJob.runningKey() == "" {
		time.Sleep(10 * time.Millisecond)
	}

	// 这时候再点一个容器启停：必须被拦住
	req := withAdminSession(httptest.NewRequest("POST", "/api/docker/abc123/start", strings.NewReader("{}")))
	req.SetPathValue("cid", "abc123")
	req.SetPathValue("action", "start")
	w2 := httptest.NewRecorder()
	apiDockerCtl(w2, req)
	if !strings.Contains(w2.Body.String(), "正在忙别的 Docker 操作") {
		t.Fatalf("同时点两件该被拦：%s", w2.Body.String())
	}
	close(release)
	waitBGIdle(t, dockerJob)
}

// 启停容器也在锁外：docker 回话慢的时候不能拖着全站。
func TestDockerCtlRunsOffGlobalLock(t *testing.T) {
	testSite(t)
	clearBGJob(dockerJob)
	t.Cleanup(func() { clearBGJob(dockerJob) })

	old := dockerActionRun
	lockFree := false
	done := make(chan struct{})
	dockerActionRun = func(id, action string) error {
		defer close(done)
		if storeMu.TryLock() {
			storeMu.Unlock()
			lockFree = true
		}
		if id != "abc123" || action != "stop" {
			t.Errorf("参数传错了：%s %s", id, action)
		}
		return nil
	}
	t.Cleanup(func() { dockerActionRun = old })

	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req := withAdminSession(httptest.NewRequest("POST", "/api/docker/abc123/stop", strings.NewReader("{}")))
	req.SetPathValue("cid", "abc123")
	req.SetPathValue("action", "stop")
	w := httptest.NewRecorder()
	apiDockerCtl(w, req)

	if !strings.Contains(w.Body.String(), `"started":true`) {
		t.Fatalf("点停止该立刻回开始停了：%s", w.Body.String())
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台任务没跑起来")
	}
	if !lockFree {
		t.Fatal("启停容器的时候占着全局写锁")
	}
	waitBGIdle(t, dockerJob)
	if got := dockerJob.snapshot(); got["ok"] != true || got["stage"] != "已停止" {
		t.Fatalf("收尾状态不对：%v", got)
	}
	hasLog := false
	for _, op := range db.Ops {
		if op.Action == "停止容器" && strings.Contains(op.Detail, "abc123") {
			hasLog = true
		}
	}
	if !hasLog {
		t.Fatal("停完容器没记操作日志")
	}
}
