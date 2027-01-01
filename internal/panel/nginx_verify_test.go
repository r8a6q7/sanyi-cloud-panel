package panel

import (
	"strings"
	"testing"
	"time"
)

// withNginxVerifyHooks 把验真用到的外部依赖换成假的：不读真日志、不真等时间、
// 端口是不是在听由用例说了算。
func withNginxVerifyHooks(t *testing.T, tail string, listening map[int]bool) {
	t.Helper()
	oldMark, oldSince, oldPort, oldSleep := nginxLogMarkFn, nginxLogSinceFn, portListeningFn, nginxReloadSleep
	nginxLogMarkFn = func() int64 { return 0 }
	nginxLogSinceFn = func(int64) string { return tail }
	portListeningFn = func(p int) bool { return listening[p] }
	nginxReloadSleep = func(time.Duration) {}
	t.Cleanup(func() {
		nginxLogMarkFn, nginxLogSinceFn, portListeningFn, nginxReloadSleep = oldMark, oldSince, oldPort, oldSleep
	})
}

func TestListenPortsOf(t *testing.T) {
	cases := []struct {
		conf string
		want []int
	}{
		{"server {\n  listen 80;\n}", []int{80}},
		{"server {\n  listen 0.0.0.0:8085;\n}", []int{8085}},
		{"server {\n  listen [::]:8086 ssl;\n}", []int{8086}},
		{"server {\n  listen 80;\n  listen 443 ssl;\n}", []int{80, 443}},
		{"server {\n  listen 8080 default_server;\n}", []int{8080}},
		{"server {\n  server_name a.com;\n}", nil},
		{"", nil},
	}
	for _, c := range cases {
		got := listenPortsOf(c.conf)
		if len(got) != len(c.want) {
			t.Fatalf("配置 %q 取到 %v，期望 %v", c.conf, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("配置 %q 取到 %v，期望 %v", c.conf, got, c.want)
			}
		}
	}
}

func TestExplainNginxReloadFail(t *testing.T) {
	tail := "2026/12/17 14:14:29 [emerg] 1234#0: bind() to 0.0.0.0:8888 failed (98: Address already in use)\n"
	msg := explainNginxReloadFail(tail)
	if !strings.Contains(msg, "8888") {
		t.Fatalf("端口号没带出来：%s", msg)
	}
	if !strings.Contains(msg, "占着") {
		t.Fatalf("没翻成大白话：%s", msg)
	}
	if strings.Contains(msg, "Address already in use") {
		t.Fatalf("直接把英文甩给用户了：%s", msg)
	}

	cert := "[emerg] 1#0: cannot load certificate \"/etc/ssl/x.pem\": BIO_new_file() failed\n"
	if m := explainNginxReloadFail(cert); !strings.Contains(m, "证书") {
		t.Fatalf("证书缺失没说清：%s", m)
	}

	if m := explainNginxReloadFail("没有 emerg 的一行"); !strings.Contains(m, "没能加载") {
		t.Fatalf("空日志兜底文案不对：%s", m)
	}
}

func TestVerifyNginxReloadEmergFails(t *testing.T) {
	withNginxVerifyHooks(t, "[emerg] bind() to 0.0.0.0:8085 failed (98: Address already in use)\n", map[int]bool{8085: true})
	err := verifyNginxReload(0, "server {\n listen 8085;\n}")
	if err == nil {
		t.Fatal("日志里有 [emerg]，居然判成功——这正是 P0-1 那个假成功")
	}
	if !strings.Contains(err.Error(), "8085") {
		t.Fatalf("错误没说清是哪个端口：%v", err)
	}
}

func TestVerifyNginxReloadPortNotListening(t *testing.T) {
	withNginxVerifyHooks(t, "", map[int]bool{})
	err := verifyNginxReload(0, "server {\n listen 8085;\n}")
	if err == nil {
		t.Fatal("配置要的 8085 没在监听，居然判成功")
	}
	if !strings.Contains(err.Error(), "8085") {
		t.Fatalf("错误没带端口号：%v", err)
	}
}

func TestVerifyNginxReloadOK(t *testing.T) {
	withNginxVerifyHooks(t, "", map[int]bool{8085: true})
	if err := verifyNginxReload(0, "server {\n listen 8085;\n}"); err != nil {
		t.Fatalf("一切正常却报错：%v", err)
	}
}

// 80/443 是所有站共用的，不能拿它们判断单个站生效没生效。
func TestVerifyNginxReloadSkipsSharedPorts(t *testing.T) {
	withNginxVerifyHooks(t, "", map[int]bool{})
	if err := verifyNginxReload(0, "server {\n listen 80;\n listen 443 ssl;\n}"); err != nil {
		t.Fatalf("共用端口不该判失败：%v", err)
	}
}

func TestCheckSitePortUsable(t *testing.T) {
	oldPort := portListeningFn
	portListeningFn = func(p int) bool { return p == 8099 }
	t.Cleanup(func() { portListeningFn = oldPort })

	if msg := checkSitePortUsable(Port); !strings.Contains(msg, "面板自己") {
		t.Fatalf("面板端口没拦住：%q", msg)
	}
	if msg := checkSitePortUsable(22); !strings.Contains(msg, "SSH") {
		t.Fatalf("SSH 端口没拦住：%q", msg)
	}
	if msg := checkSitePortUsable(3306); msg == "" {
		t.Fatal("数据库端口没拦住")
	}
	if msg := checkSitePortUsable(8099); !strings.Contains(msg, "占着") {
		t.Fatalf("被占用的端口没拦住：%q", msg)
	}
	if msg := checkSitePortUsable(80); msg != "" {
		t.Fatalf("80 不该拦：%q", msg)
	}
	if msg := checkSitePortUsable(8087); msg != "" {
		t.Fatalf("空闲端口不该拦：%q", msg)
	}
}
