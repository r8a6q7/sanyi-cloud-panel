package panel

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 panel_name_test.go =====
// 面板名会印在每页标题、侧栏和通知里。以前只挡空值，
// 有人塞过上万字符进 db.json，之后每渲染一页都得背着它。
func TestPanelNameLengthCap(t *testing.T) {
	guardStore(t, map[string]string{})
	readonlySet(false)

	// 60 个字：正好到顶，照收
	long := strings.Repeat("云", panelNameMaxLen)
	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(fmt.Sprintf(`{"panel_name":%q}`, long)))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("%d 个字应该收下：%s", panelNameMaxLen, rec.Body.String())
	}
	if got := db.getSetting("panel_name"); got != long {
		t.Fatalf("名字没存进去：拿到 %d 个字", len([]rune(got)))
	}

	// 61 个字：拒，且不落库
	over := long + "云"
	rec = httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(fmt.Sprintf(`{"panel_name":%q}`, over)))))
	m := guardResp(t, rec)
	if m["code"] == float64(0) || m["code"] == 0 {
		t.Fatalf("超长名字应该被拒：%s", rec.Body.String())
	}
	msg, _ := m["msg"].(string)
	if !strings.Contains(msg, "太长") || !strings.Contains(msg, fmt.Sprint(panelNameMaxLen)) {
		t.Fatalf("拒绝的话得说清上限多少：%q", msg)
	}
	if db.getSetting("panel_name") != long {
		t.Fatal("被拒的名字不该落库")
	}
}

// 中文、英文、emoji 都按"看到的字数"算，不能按字节数——否则中文 20 个字就被当成超长。
func TestPanelNameCapCountsRunes(t *testing.T) {
	guardStore(t, map[string]string{})
	readonlySet(false)
	name := strings.Repeat("云", panelNameMaxLen-2) + "🙂🙂"
	if n := len([]rune(name)); n != panelNameMaxLen {
		t.Fatalf("测试数据不对：%d", n)
	}
	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(fmt.Sprintf(`{"panel_name":%q}`, name)))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("带 emoji 的 %d 个字应该收下（按字数算不是按字节）：%s", panelNameMaxLen, rec.Body.String())
	}
}

// 一次请求带好几个字段时，中间有一项不合法就得整体不生效。
// 以前是边校验边写，前面几项已落库、后面报错——用户看到"保存失败"，
// 打开页面却发现名字已经改了，不知道到底该信哪一句。
func TestSettingsPanelAllOrNothing(t *testing.T) {
	guardStore(t, map[string]string{"panel_name": "原来的名字"})
	readonlySet(false)

	rec := httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(`{"panel_name":"新名字","sys_guard":"乱写的档位"}`))))
	m := guardResp(t, rec)
	if m["code"] == float64(0) {
		t.Fatalf("档位不合法应该整体拒掉：%s", rec.Body.String())
	}
	if got := db.getSetting("panel_name"); got != "原来的名字" {
		t.Fatalf("前一项不该被写进去，实际名字是 %q", got)
	}
	if msg, _ := m["msg"].(string); !strings.Contains(msg, "什么都没改") {
		t.Fatalf("得说清这一次什么都没改：%q", msg)
	}

	// 全合法的组合照旧一起生效
	rec = httptest.NewRecorder()
	apiSettingsPanel(rec, roSession(httptest.NewRequest("POST", "/api/settings/panel",
		strings.NewReader(`{"panel_name":"新名字","sys_guard":"confirm"}`))))
	if m := guardResp(t, rec); m["code"] != float64(0) {
		t.Fatalf("合法组合应该过：%s", rec.Body.String())
	}
	if db.getSetting("panel_name") != "新名字" {
		t.Fatal("名字没写进去")
	}
	if db.getSetting(sysGuardKey) != sysGuardConfirm {
		t.Fatalf("档位没写进去：%q", db.getSetting(sysGuardKey))
	}
}

// ===== 原 panel_https_test.go =====
// 验证阶段只开 80，绝不能提前把 443 写进去：证书还没到手，写了 nginx 直接就起不来。
func TestPanelNginxStageOne(t *testing.T) {
	conf := panelNginxStageOne("panel.example.com")
	for _, want := range []string{
		"listen 80;",
		"server_name panel.example.com;",
		"/.well-known/acme-challenge/",
		"proxy_pass http://127.0.0.1:",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("验证阶段配置缺了关键行 %q\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "listen 443") {
		t.Fatalf("验证阶段不该出现 443，证书还没签下来\n%s", conf)
	}
}

// 完整配置必须四件事齐全：80 跳转、443 证书、反代头、上传大小。
func TestPanelNginxFull(t *testing.T) {
	conf := panelNginxFull("panel.example.com", "/data/ssl/_panel/fullchain.pem", "/data/ssl/_panel/key.pem")
	for _, want := range []string{
		"listen 80;",
		"listen 443 ssl;",
		"return 301 https://$host$request_uri;",
		"ssl_certificate     /data/ssl/_panel/fullchain.pem;",
		"ssl_certificate_key /data/ssl/_panel/key.pem;",
		"proxy_set_header X-Forwarded-Proto $scheme;",
		"proxy_set_header X-Real-IP $remote_addr;",
		"client_max_body_size 2048m;",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("完整配置缺了关键行 %q\n%s", want, conf)
		}
	}
}

// 自签证书要能真的生成出来，并且带 SAN——没有 SAN 的证书现代浏览器直接拒收。
func TestSelfSignedCert(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("本机没有 openssl，跳过")
	}
	old := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = old }()

	certPath, keyPath, err := selfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("自签失败：%v", err)
	}
	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("证书没落盘：%v", err)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("私钥没落盘：%v", err)
	}
	fi, err := os.Stat(keyPath)
	if err == nil && fi.Mode().Perm() != 0o600 {
		t.Fatalf("私钥权限应该是 0600，实际 %o", fi.Mode().Perm())
	}
	// 证书里必须带 IP SAN，否则浏览器不认
	out, err := exec.Command("openssl", "x509", "-in", certPath, "-noout", "-text").Output()
	if err != nil {
		t.Fatalf("读不出证书内容：%v", err)
	}
	if !strings.Contains(string(out), "IP Address:127.0.0.1") {
		t.Fatalf("证书里没有 IP SAN，浏览器会拒收\n%s", string(out))
	}
}

// 证书路径要落在数据目录下，别写到系统别的角落。
func TestPanelSSLDir(t *testing.T) {
	old := DataDir
	DataDir = "/tmp/sanyi-test-data"
	defer func() { DataDir = old }()
	want := filepath.Join("/tmp/sanyi-test-data", "ssl", "_panel")
	if got := panelSSLDir(); got != want {
		t.Fatalf("证书目录应该是 %s，实际 %s", want, got)
	}
}

// 域名比较要忽略大小写和 www 前缀，否则 www.a.com 和 a.com 会被当成两个站，
// 面板就会和网站抢同一个域名。
func TestSameDomain(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"sishuix.com", "sishuix.com", true},
		{"SISHUIX.com", "sishuix.com", true},
		{"www.sishuix.com", "sishuix.com", true},
		{"sishuix.com", "www.sishuix.com", true},
		{"panel.sishuix.com", "sishuix.com", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := sameDomain(c.a, c.b); got != c.want {
			t.Fatalf("sameDomain(%q,%q)=%v，期望 %v", c.a, c.b, got, c.want)
		}
	}
}
