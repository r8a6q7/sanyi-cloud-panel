package panel

import (
	"strings"
	"testing"
)

// 备份包里一条容器应用长什么样（都从台账里记出来的）。
func ctrManifest() manifestApp {
	return manifestApp{
		Name: "ctrapp", Kind: appCtrKind, Domain: "ctr.example.com", Path: "/",
		Target: "127.0.0.1:10000", Image: "nginx:alpine", CtrPort: 80,
		Volumes: []string{"/www/wwwroot/ctrapp/data:/data"},
		Env:     []string{"TZ=Asia/Shanghai", "APP_MODE=prod"},
		MemMB:   192,
	}
}

// 恢复时要用的台账环境：一个空的、带 Seq 的库。
func withCtrRestoreStore(t *testing.T) {
	t.Helper()
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	oldListen := portListeningFn
	portListeningFn = func(int) bool { return false }
	oldPort := Port
	Port = 7475
	t.Cleanup(func() {
		db = old
		portListeningFn = oldListen
		Port = oldPort
	})
}

// 容器型应用在清单里能被认出来：Kind 大小写、空白都不能漏。
func TestAppManifestContainerDetect(t *testing.T) {
	cases := []struct {
		kind string
		want bool
	}{
		{appCtrKind, true},
		{"Container", true},
		{" container ", true},
		{"proxy", false},
		{"", false},
	}
	for _, c := range cases {
		if got := appManifestContainer(manifestApp{Kind: c.kind}); got != c.want {
			t.Errorf("Kind=%q 判定成了 %v，应该是 %v", c.kind, got, c.want)
		}
	}
}

// 清单里的容器字段要一个不落地回到台账上：镜像、端口、卷、环境变量、内存。
// 少一样，恢复出来的容器就不是原来那个（少镜像直接起不来）。
func TestAppCtrManifestPlanCarriesAllFields(t *testing.T) {
	withCtrRestoreStore(t)
	m := ctrManifest()
	a, hostPort, notes, errMsg := appCtrManifestPlan(m)
	if errMsg != "" {
		t.Fatalf("该恢复的被拒了：%s", errMsg)
	}
	if a.Kind != appCtrKind {
		t.Fatalf("Kind 应该是 container，实际 %q", a.Kind)
	}
	if a.Image != "nginx:alpine" || a.CtrPort != 80 || a.MemMB != 192 {
		t.Fatalf("镜像/容器端口/内存没带回来：%+v", a)
	}
	if len(a.Volumes) != 1 || a.Volumes[0] != "/www/wwwroot/ctrapp/data:/data" {
		t.Fatalf("卷没带回来：%v", a.Volumes)
	}
	if len(a.Env) != 2 || a.Env[0] != "TZ=Asia/Shanghai" || a.Env[1] != "APP_MODE=prod" {
		t.Fatalf("环境变量没带回来：%v", a.Env)
	}
	// 端口沿用清单里的（地址不变），没有额外说明
	if hostPort != 10000 {
		t.Fatalf("该沿用清单里的 10000，实际 %d", hostPort)
	}
	if a.Target != "127.0.0.1:10000" {
		t.Fatalf("反代目标不对：%s", a.Target)
	}
	if len(notes) != 0 {
		t.Fatalf("不该有多余的说明：%v", notes)
	}
	if a.Status != 1 {
		t.Fatalf("恢复出来的应用应该是启用的")
	}
}

// 清单里的数据目录有一半越界：能用的挂上，越界的丢掉，但必须说清楚。
// 静默丢掉最坏：用户以为数据目录在，进页面是个空库。
func TestAppCtrManifestPlanDropsBadVolumeWithNote(t *testing.T) {
	withCtrRestoreStore(t)
	m := ctrManifest()
	m.Volumes = []string{"/www/wwwroot/ctrapp/data:/data", "/etc/ssl:/certs"}
	a, _, notes, errMsg := appCtrManifestPlan(m)
	if errMsg != "" {
		t.Fatalf("一条坏卷不该让整条应用恢复不了：%s", errMsg)
	}
	if len(a.Volumes) != 1 || a.Volumes[0] != "/www/wwwroot/ctrapp/data:/data" {
		t.Fatalf("好卷没保住或坏卷没丢：%v", a.Volumes)
	}
	joined := strings.Join(notes, "；")
	if !strings.Contains(joined, "/etc/ssl:/certs") || !strings.Contains(joined, "没挂上") {
		t.Fatalf("坏卷被丢了却没说：%s", joined)
	}
}

// 清单里的镜像名可能是被人改过的（包是外来的），带 ; 的一律不许过。
func TestAppCtrManifestPlanRejectsBadImage(t *testing.T) {
	withCtrRestoreStore(t)
	for _, img := range []string{"nginx:alpine; rm -rf /", "", "nginx:alpine latest"} {
		m := ctrManifest()
		m.Image = img
		if _, _, _, errMsg := appCtrManifestPlan(m); errMsg == "" {
			t.Fatalf("镜像 %q 该被拒，却通过了", img)
		}
	}
}

// 容器里的端口坏掉也一样：宁可这条恢复不了，也不许起一个连不上的容器。
func TestAppCtrManifestPlanRejectsBadCtrPort(t *testing.T) {
	withCtrRestoreStore(t)
	for _, p := range []int{0, -1, 70000} {
		m := ctrManifest()
		m.CtrPort = p
		if _, _, _, errMsg := appCtrManifestPlan(m); errMsg == "" {
			t.Fatalf("容器端口 %d 该被拒", p)
		}
	}
}

// 台账上已经有同名应用：不许覆盖，明确说跳过。
func TestAppCtrManifestPlanRejectsDuplicateName(t *testing.T) {
	withCtrRestoreStore(t)
	db.Apps = []App{{ID: 1, Name: "ctrapp"}}
	if _, _, _, errMsg := appCtrManifestPlan(ctrManifest()); errMsg == "" || !strings.Contains(errMsg, "同名") {
		t.Fatalf("同名应用该被拒并说清楚，实际 %q", errMsg)
	}
}

// 清单里的本机端口在这台机器上用不了（22 是系统端口）：另挑一个，
// 并且明说端口变了——不说的话用户按老地址连不上，以为是恢复坏了。
func TestAppCtrManifestPlanPortFallback(t *testing.T) {
	withCtrRestoreStore(t)
	m := ctrManifest()
	m.Target = "127.0.0.1:22"
	a, hostPort, notes, errMsg := appCtrManifestPlan(m)
	if errMsg != "" {
		t.Fatalf("端口不合规不该整条恢复不了：%s", errMsg)
	}
	if hostPort < 10000 {
		t.Fatalf("该另挑一个 10000 以上的端口，实际 %d", hostPort)
	}
	if a.Target != "127.0.0.1:"+itoa(hostPort) {
		t.Fatalf("台账里的后端地址没跟着新端口：%s", a.Target)
	}
	joined := strings.Join(notes, "；")
	if !strings.Contains(joined, "另挑") || !strings.Contains(joined, itoa(hostPort)) {
		t.Fatalf("换了端口却没告诉用户：%s", joined)
	}
}

// 端口被别的应用占着也不行：两个应用抢一个端口，后起的那个起不来。
func TestAppCtrManifestPlanPortTakenByOtherApp(t *testing.T) {
	withCtrRestoreStore(t)
	db.Apps = []App{{ID: 1, Name: "other", Target: "127.0.0.1:10000"}}
	_, hostPort, notes, errMsg := appCtrManifestPlan(ctrManifest())
	if errMsg != "" {
		t.Fatalf("端口被占不该整条恢复不了：%s", errMsg)
	}
	if hostPort == 10000 {
		t.Fatalf("端口 10000 已经被别的应用占了，还照用")
	}
	if !strings.Contains(strings.Join(notes, "；"), "另挑") {
		t.Fatalf("换了端口没说：%v", notes)
	}
}

// 没记内存上限的清单要提醒一句：容器跑飞会把整台机器拖慢。
func TestAppCtrManifestPlanNoMemNote(t *testing.T) {
	withCtrRestoreStore(t)
	m := ctrManifest()
	m.MemMB = 0
	_, _, notes, errMsg := appCtrManifestPlan(m)
	if errMsg != "" {
		t.Fatalf("没设内存不该被拒：%s", errMsg)
	}
	// plan 自己不提醒（提醒在 importOneAppContainer 里拼消息），这里只确认不报错
	_ = notes
}
