package panel

import (
	"strings"
	"testing"
	"time"
)

// 一条参数齐全的容器型应用，测试里各条按需要改。
func ctrApp() App {
	return App{
		ID: 1, Name: "api", Kind: appCtrKind, Domain: "api.example.com", Path: "/",
		Target: "127.0.0.1:10020", Image: "nginx:alpine", CtrPort: 80,
		Volumes: []string{"/www/api/data:/data"},
		Env:     []string{"TZ=Asia/Shanghai"},
		MemMB:   256,
	}
}

// ---------- 起容器的命令行 ----------

func TestAppCtrRunArgsFull(t *testing.T) {
	args := appCtrRunArgs(ctrApp(), 10020)
	got := strings.Join(args, " ")
	want := "run -d --name sanyi-app-api --restart unless-stopped --label sanyi.app=api " +
		"-p 127.0.0.1:10020:80 --log-opt max-size=10m --log-opt max-file=3 " +
		"--memory 256m -v /www/api/data:/data -e TZ=Asia/Shanghai nginx:alpine"
	if got != want {
		t.Fatalf("run 参数不对：\n got %s\nwant %s", got, want)
	}
	// 日志必须封顶：daemon 没配 max-size 时 docker 默认不封顶，话多的程序几天写满盘
	if !strings.Contains(got, "--log-opt max-size=10m") || !strings.Contains(got, "--log-opt max-file=3") {
		t.Fatalf("容器日志没封顶，盘迟早被写满：%s", got)
	}
	// 镜像必须是最后一个参数：后面再跟东西，docker 会当成容器里执行的命令
	if args[len(args)-1] != "nginx:alpine" {
		t.Fatalf("镜像必须是最后一个参数，现在是 %q", args[len(args)-1])
	}
	// 端口必须只绑回环：绑 0.0.0.0 等于绕过 nginx 直接暴露
	if !strings.Contains(got, "-p 127.0.0.1:10020:80") {
		t.Fatalf("端口绑定不是只绑本机：%s", got)
	}
}

func TestAppCtrRunArgsNoMemNoVolumes(t *testing.T) {
	a := ctrApp()
	a.MemMB = 0
	a.Volumes = nil
	a.Env = nil
	args := appCtrRunArgs(a, 10020)
	s := strings.Join(args, " ")
	if strings.Contains(s, "--memory") {
		t.Fatalf("没填内存上限时不该出现 --memory：%s", s)
	}
	if strings.Contains(s, "-v ") {
		t.Fatalf("没填卷时不该出现 -v：%s", s)
	}
	if !strings.HasSuffix(s, "nginx:alpine") {
		t.Fatalf("镜像没在最后：%s", s)
	}
}

// ---------- 读 docker inspect ----------

// 照 docker 的真实输出裁出来的（字段名和嵌套都对）。
const ctrInspectJSON = `[{"Id":"9f3a","Name":"/sanyi-app-api","State":{"Running":true,"Status":"running"},
"HostConfig":{"RestartPolicy":{"Name":"unless-stopped"},"Memory":536870912,
"Binds":["/www/api/data:/data"],
"PortBindings":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"10020"}]}},
"Config":{"Image":"nginx:alpine","Env":["TZ=Asia/Shanghai","PATH=/usr/bin"]}}]`

func TestAppCtrParseInspect(t *testing.T) {
	st := appCtrParseInspect(ctrInspectJSON)
	if !st.Exists || !st.Running {
		t.Fatalf("应该认出容器在跑：%+v", st)
	}
	if st.Restart != "unless-stopped" {
		t.Fatalf("重启策略读错了：%q", st.Restart)
	}
	if st.MemMB != 512 {
		t.Fatalf("内存上限该是 512MB，现在是 %d", st.MemMB)
	}
	if len(st.Binds) != 1 || st.Binds[0] != "/www/api/data:/data" {
		t.Fatalf("卷读错了：%v", st.Binds)
	}
	if len(st.HostIPs) != 1 || st.HostIPs[0] != "127.0.0.1" {
		t.Fatalf("端口绑定读错了：%v", st.HostIPs)
	}
	if st.EnvCount != 2 || st.Image != "nginx:alpine" {
		t.Fatalf("镜像或环境变量数读错了：%q %d", st.Image, st.EnvCount)
	}
}

func TestAppCtrParseInspectGarbage(t *testing.T) {
	for _, in := range []string{"", "null", "[]", "not json"} {
		if st := appCtrParseInspect(in); st.Exists {
			t.Fatalf("垃圾输入不该被当成存在的容器：%q → %+v", in, st)
		}
	}
}

// ---------- 校验 ----------

func TestAppCtrImageCheck(t *testing.T) {
	ok := []string{"nginx:alpine", "redis:7", "ghcr.io/someone/app:v1.2.3", "mysql"}
	for _, s := range ok {
		if _, err := appCtrImageCheck(s); err != nil {
			t.Fatalf("%q 应该能过：%v", s, err)
		}
	}
	bad := []string{"", "nginx alpine", "nginx;rm -rf /", "nginx|cat", "$(id)", "nginx:..", "a b"}
	for _, s := range bad {
		if _, err := appCtrImageCheck(s); err == nil {
			t.Fatalf("%q 应该被拒绝", s)
		}
	}
}

func TestAppCtrPortCheck(t *testing.T) {
	if p, err := appCtrPortCheck("80"); err != nil || p != 80 {
		t.Fatalf("容器里的 80 是合法的：%d %v", p, err)
	}
	for _, s := range []string{"", "0", "-1", "70000", "abc"} {
		if _, err := appCtrPortCheck(s); err == nil {
			t.Fatalf("容器端口 %q 应该被拒绝", s)
		}
	}
}

func TestAppCtrHostPortCheck(t *testing.T) {
	if p, err := appCtrHostPortCheck("10020"); err != nil || p != 10020 {
		t.Fatalf("10020 应该能过：%d %v", p, err)
	}
	if p, err := appCtrHostPortCheck(""); err != nil || p != 0 {
		t.Fatalf("留空该返回 0 交给面板挑：%d %v", p, err)
	}
	// 80/443 和 1024 以下不能占：这是系统与 nginx 的地盘
	for _, s := range []string{"80", "443", "22", "1023", "abc"} {
		if _, err := appCtrHostPortCheck(s); err == nil {
			t.Fatalf("本机端口 %q 应该被拒绝", s)
		}
	}
}

func TestAppCtrVolumeCheck(t *testing.T) {
	v, err := appCtrVolumeCheck("/www/api/data:/data")
	if err != nil || v != "/www/api/data:/data" {
		t.Fatalf("正常卷应该过：%q %v", v, err)
	}
	bad := map[string]string{
		"/www/api/data":        "少冒号",
		"/www/api/data:data":   "容器里不是绝对路径",
		"/www/api/data:/":      "容器里是根目录",
		"/etc:/data":           "系统目录不能挂",
		"/www/../../etc:/data": "用 .. 绕到系统目录",
	}
	for in, why := range bad {
		if _, err := appCtrVolumeCheck(in); err == nil {
			t.Fatalf("%q 应该被拒绝（%s）", in, why)
		}
	}
}

func TestAppCtrEnvCheck(t *testing.T) {
	envs, err := appCtrEnvCheck("A=1\nB=2\r\n# 注释\n\n")
	if err != nil || len(envs) != 2 || envs[0] != "A=1" || envs[1] != "B=2" {
		t.Fatalf("多行环境变量解析不对：%v %v", envs, err)
	}
	// 以空格结尾的密码不能被 trim 掉，否则用户登不进去
	envs, err = appCtrEnvCheck("PASS=abc ")
	if err != nil || envs[0] != "PASS=abc " {
		t.Fatalf("值里的空格被吃掉了：%q %v", envs, err)
	}
	for _, in := range []string{"BADLINE", "1A=1", "A-B=1", "=x"} {
		if _, err := appCtrEnvCheck(in); err == nil {
			t.Fatalf("环境变量 %q 应该被拒绝", in)
		}
	}
	long := "A=" + strings.Repeat("x", 1100)
	if _, err := appCtrEnvCheck(long); err == nil {
		t.Fatal("超长值应该被拒绝")
	}
}

func TestAppCtrMemCheck(t *testing.T) {
	if mb, err := appCtrMemCheck(""); err != nil || mb != 0 {
		t.Fatalf("留空该是不限：%d %v", mb, err)
	}
	if mb, err := appCtrMemCheck("256"); err != nil || mb != 256 {
		t.Fatalf("256 应该过：%d %v", mb, err)
	}
	for _, s := range []string{"8", "-1", "abc", "999999"} {
		if _, err := appCtrMemCheck(s); err == nil {
			t.Fatalf("内存上限 %q 应该被拒绝", s)
		}
	}
}

// ---------- 交付清单（纯判断那层） ----------

func ctrFactsGood() appCtrDeliverFacts {
	return appCtrDeliverFacts{
		State: appCtrState{
			Exists: true, Running: true, Status: "running",
			Restart: "unless-stopped", MemMB: 256,
			HostIPs: []string{"127.0.0.1"}, Image: "nginx:alpine",
		},
		ConfOK: true, NginxOK: true, ImageLocal: true, LogText: "listening on :80",
	}
}

func ctrItem(t *testing.T, f appCtrDeliverFacts, key string) WPHealthItem {
	t.Helper()
	for _, it := range appCtrDeliverItems(ctrApp(), f) {
		if it.Key == key {
			return it
		}
	}
	t.Fatalf("清单里没有 %q 这一项", key)
	return WPHealthItem{}
}

func TestAppCtrDeliverAllOK(t *testing.T) {
	items := appCtrDeliverItems(ctrApp(), ctrFactsGood())
	if len(items) != 7 {
		t.Fatalf("应该是七项，现在是 %d", len(items))
	}
	for _, it := range items {
		if it.Status != healthOK {
			t.Fatalf("%s 应该正常，实际 %v：%s", it.Key, it.Status, it.Detail)
		}
		if it.Detail == "" {
			t.Fatalf("%s 没写说明", it.Key)
		}
	}
}

func TestAppCtrDeliverContainerGone(t *testing.T) {
	f := ctrFactsGood()
	f.State = appCtrState{} // inspect 什么都没读到
	f.LogText = ""
	if it := ctrItem(t, f, "live"); it.Status != healthBad {
		t.Fatalf("容器不在必须判坏，实际 %v", it.Status)
	}
	if it := ctrItem(t, f, "restart"); it.Status != healthBad {
		t.Fatalf("没有重启策略必须判坏，实际 %v", it.Status)
	}
}

func TestAppCtrDeliverRestartPolicy(t *testing.T) {
	cases := map[string]string{"always": healthOK, "unless-stopped": healthOK,
		"no": healthWarn, "on-failure": healthWarn}
	for pol, want := range cases {
		f := ctrFactsGood()
		f.State.Restart = pol
		if it := ctrItem(t, f, "restart"); it.Status != want {
			t.Fatalf("重启策略 %q 应该 %v，实际 %v", pol, want, it.Status)
		}
	}
}

func TestAppCtrDeliverMemCap(t *testing.T) {
	f := ctrFactsGood()
	f.State.MemMB = 0
	if it := ctrItem(t, f, "memcap"); it.Status != healthWarn {
		t.Fatalf("没设内存上限该是提醒不是坏，实际 %v", it.Status)
	}
}

func TestAppCtrDeliverBind(t *testing.T) {
	f := ctrFactsGood()
	f.State.HostIPs = []string{"0.0.0.0"}
	if it := ctrItem(t, f, "bind"); it.Status != healthBad {
		t.Fatalf("绑 0.0.0.0 必须判坏，实际 %v", it.Status)
	}
	f.State.HostIPs = nil
	if it := ctrItem(t, f, "bind"); it.Status != healthWarn {
		t.Fatalf("没看到端口映射该是提醒，实际 %v", it.Status)
	}
}

func TestAppCtrDeliverConfAndImage(t *testing.T) {
	f := ctrFactsGood()
	f.ConfOK = false
	if it := ctrItem(t, f, "conf"); it.Status != healthBad {
		t.Fatalf("反代配置不在必须判坏，实际 %v", it.Status)
	}
	f = ctrFactsGood()
	f.NginxOK = false
	f.NginxMsg = "nginx: [emerg] duplicate upstream"
	if it := ctrItem(t, f, "conf"); it.Status != healthBad || !strings.Contains(it.Detail, "duplicate") {
		t.Fatalf("nginx 检查没过要带上原因：%v %s", it.Status, it.Detail)
	}
	f = ctrFactsGood()
	f.ImageLocal = false
	if it := ctrItem(t, f, "image"); it.Status != healthWarn {
		t.Fatalf("镜像不在本机该是提醒，实际 %v", it.Status)
	}
}

// ---------- 起容器的顺序（替身 docker） ----------

func TestAppCtrDeployOrder(t *testing.T) {
	var calls []string
	oldDocker, oldPre, oldUp, oldWait := appCtrDocker, appCtrPrecheck, appCtrWaitPortUp, appCtrWaitListen
	defer func() {
		appCtrDocker, appCtrPrecheck, appCtrWaitPortUp, appCtrWaitListen = oldDocker, oldPre, oldUp, oldWait
	}()
	appCtrPrecheck = func() error { return nil }
	appCtrWaitListen = 500 * time.Millisecond
	appCtrWaitPortUp = func(string) bool { return true }
	appCtrDocker = func(args []string, _ time.Duration) (string, int, error) {
		calls = append(calls, strings.Join(args, " "))
		return "", 0, nil
	}

	a := ctrApp()
	a.Volumes = nil // 别让测试去真建目录
	if _, err := appCtrDeploy(a, 10020, func(string) {}); err != nil {
		t.Fatalf("该成功：%v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("应该是 拉镜像 → 清同名 → 起容器 三步，实际：%v", calls)
	}
	if calls[0] != "pull nginx:alpine" {
		t.Fatalf("第一步必须是拉镜像：%v", calls)
	}
	if !strings.HasPrefix(calls[1], "rm -f") {
		t.Fatalf("第二步必须先清同名容器：%v", calls)
	}
	if !strings.HasPrefix(calls[2], "run -d") {
		t.Fatalf("第三步才是起容器：%v", calls)
	}
}

func TestAppCtrDeployPullFailsNoRun(t *testing.T) {
	var calls []string
	oldDocker, oldPre := appCtrDocker, appCtrPrecheck
	defer func() { appCtrDocker, appCtrPrecheck = oldDocker, oldPre }()
	appCtrPrecheck = func() error { return nil }
	appCtrDocker = func(args []string, _ time.Duration) (string, int, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "pull" {
			return "Error response from daemon: manifest unknown", 1, nil
		}
		return "", 0, nil
	}
	a := ctrApp()
	a.Volumes = nil
	if _, err := appCtrDeploy(a, 10020, func(string) {}); err == nil {
		t.Fatal("拉不到镜像必须报错")
	} else if !strings.Contains(err.Error(), "没有这个镜像") {
		t.Fatalf("报错要说人话，现在是：%v", err)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "run ") {
			t.Fatalf("拉镜像失败后不该起容器，实际调了：%v", calls)
		}
	}
}

func TestAppCtrDeployRunFailsCleansUp(t *testing.T) {
	var calls []string
	oldDocker, oldPre := appCtrDocker, appCtrPrecheck
	defer func() { appCtrDocker, appCtrPrecheck = oldDocker, oldPre }()
	appCtrPrecheck = func() error { return nil }
	appCtrDocker = func(args []string, _ time.Duration) (string, int, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "run" {
			return "docker: Error response from daemon: port is already allocated", 1, nil
		}
		return "", 0, nil
	}
	a := ctrApp()
	a.Volumes = nil
	if _, err := appCtrDeploy(a, 10020, func(string) {}); err == nil {
		t.Fatal("起容器失败必须报错")
	}
	// 起一半失败会留个停着的容器，必须清掉，否则下次撞名
	last := calls[len(calls)-1]
	if !strings.HasPrefix(last, "rm -f") {
		t.Fatalf("起容器失败后要清掉残留，实际最后一步：%s（全部：%v）", last, calls)
	}
}

func TestAppCtrDeployPortNeverUp(t *testing.T) {
	oldDocker, oldPre, oldUp, oldWait := appCtrDocker, appCtrPrecheck, appCtrWaitPortUp, appCtrWaitListen
	defer func() {
		appCtrDocker, appCtrPrecheck, appCtrWaitPortUp, appCtrWaitListen = oldDocker, oldPre, oldUp, oldWait
	}()
	appCtrPrecheck = func() error { return nil }
	appCtrWaitListen = 400 * time.Millisecond
	appCtrWaitPortUp = func(string) bool { return false }
	appCtrDocker = func([]string, time.Duration) (string, int, error) { return "", 0, nil }
	a := ctrApp()
	a.Volumes = nil
	warn, err := appCtrDeploy(a, 10020, func(string) {})
	if err != nil {
		t.Fatalf("端口没通不算失败：%v", err)
	}
	if warn == "" || !strings.Contains(warn, "看日志") {
		t.Fatalf("端口没通要提醒一句并指向日志，现在是：%q", warn)
	}
}

// 直接调接口的人（脚本、别的程序）常把端口传成数字，不能因此报"要填端口"。
func TestAppCtrParseFieldsAcceptsNumbers(t *testing.T) {
	f, err := appCtrParseFields(map[string]any{
		"image": "nginx:alpine", "ctr_port": float64(80), "target": float64(10020), "mem_mb": float64(256),
	})
	if err != nil {
		t.Fatalf("数字类型应该也认：%v", err)
	}
	if f.CtrPort != 80 || f.HostPort != 10020 || f.MemMB != 256 {
		t.Fatalf("读出来的数不对：%+v", f)
	}
	// 前端传的字符串照旧要认
	f2, err := appCtrParseFields(map[string]any{"image": "redis:7", "ctr_port": "6379"})
	if err != nil || f2.CtrPort != 6379 || f2.HostPort != 0 {
		t.Fatalf("字符串端口读错了：%+v %v", f2, err)
	}
	// 容器型不自动写连库参数文件，要当场说清楚
	if _, err := appCtrParseFields(map[string]any{"image": "nginx:1", "ctr_port": "80", "db": "mydb"}); err == nil {
		t.Fatal("容器型挂了库参数应该被拒绝并给出替代做法")
	}
}
