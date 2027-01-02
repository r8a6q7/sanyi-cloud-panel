package panel

// 交付清单七项的测试。
//
// 全走纯函数 appDeliverItems：喂进去的是一份"这一遍看到的事实"，不读 /etc/systemd、
// 不跑 nginx、不发 HTTP。理由跟端口自动分配那次一样——测试要是依赖机器现状，
// 换个环境就失去区分力，反向验证会假绿。

import (
	"strings"
	"testing"
)

// deliverUnit 按 appSvcRenderUnit 的标准写法拼一份服务文件，mem 传空就不写内存上限。
func deliverUnit(mem string) string {
	lines := []string{
		"[Unit]",
		"Description=三亿控云面板应用：demo",
		"After=network.target",
		"",
		"[Service]",
		"Type=simple",
		"User=sanyi-app-demo",
		"Group=sanyi-app-demo",
		"WorkingDirectory=/opt/demo",
		"ExecStart=/opt/demo/run",
		"Restart=always",
		"RestartSec=3",
		"StandardOutput=journal",
		"StandardError=journal",
		"NoNewPrivileges=yes",
		"PrivateTmp=yes",
		"ProtectSystem=full",
	}
	if mem != "" {
		lines = append(lines, "MemoryMax="+mem)
	}
	lines = append(lines, "", "[Install]", "WantedBy=multi-user.target")
	return strings.Join(lines, "\n")
}

func deliverFactsGood() appDeliverFacts {
	return appDeliverFacts{
		UnitText:   deliverUnit("256M"),
		UnitFound:  true,
		Enabled:    true,
		ConfOK:     true,
		NginxOK:    true,
		UserExists: true,
	}
}

func deliverDemoApp() App {
	return App{
		ID:     1,
		Name:   "demo",
		Run:    appSvcRunService,
		Target: "127.0.0.1:10000",
		Path:   "/",
		Domain: "demo.example.com",
	}
}

func itemByKey(items []WPHealthItem, key string) WPHealthItem {
	for _, it := range items {
		if it.Key == key {
			return it
		}
	}
	return WPHealthItem{}
}

// 面板端口在这几条测试里恒为 0：parseAppTarget 里有一条"别用面板自己的端口"，
// 端口是全局变量，被别的测试改过就会让 10000 变成非法，测试跟着失真。
func deliverPinPanelPort(t *testing.T) {
	t.Helper()
	old := Port
	Port = 0
	t.Cleanup(func() { Port = old })
}

func TestAppDeliverSevenItemsAllGood(t *testing.T) {
	deliverPinPanelPort(t)
	items := appDeliverItems(deliverDemoApp(), deliverFactsGood())
	if len(items) != 7 {
		t.Fatalf("交给面板管的应有 7 项，实际 %d 项", len(items))
	}
	for _, it := range items {
		if it.Status != healthOK {
			t.Fatalf("%s 项应为 ok，实际 %s（%s）", it.Key, it.Status, it.Detail)
		}
	}
}

func TestAppDeliverAutostartNeedsInstallSection(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	// WantedBy 写在 [Service] 段里：systemd 根本不认，但文本里照样有这行字。
	// 判断要是只看"文本里有没有 WantedBy="，这条就会漏。
	f.UnitText = strings.Replace(f.UnitText, "[Install]", "[Service]", 1)
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "autostart")
	if it.Status != healthBad {
		t.Fatalf("WantedBy 不在 [Install] 段应判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
}

func TestAppDeliverAutostartDisabledIsWarn(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.Enabled = false
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "autostart")
	if it.Status != healthWarn {
		t.Fatalf("写了自启但 disabled 应判 warn，实际 %s", it.Status)
	}
	if !strings.Contains(it.Detail, "disabled") {
		t.Fatalf("warn 的理由要能看懂，实际：%s", it.Detail)
	}
}

func TestAppDeliverRestartMissingIsBad(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.UnitText = strings.Replace(f.UnitText, "Restart=always\n", "", 1)
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "restart")
	if it.Status != healthBad {
		t.Fatalf("没写 Restart 应判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
}

func TestAppDeliverLogsNotJournalIsWarn(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.UnitText = strings.Replace(f.UnitText, "StandardOutput=journal", "StandardOutput=file:/tmp/demo.log", 1)
	f.UnitText = strings.Replace(f.UnitText, "StandardError=journal", "StandardError=inherit", 1)
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "logs")
	if it.Status != healthWarn {
		t.Fatalf("输出没进 journal 应判 warn，实际 %s", it.Status)
	}
}

func TestAppDeliverAccountRootIsBad(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.UnitText = strings.Replace(f.UnitText, "User=sanyi-app-demo", "User=root", 1)
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "account")
	if it.Status != healthBad {
		t.Fatalf("以 root 跑应判 bad，实际 %s", it.Status)
	}
}

func TestAppDeliverAccountMissingUserIsBad(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.UserExists = false
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "account")
	if it.Status != healthBad {
		t.Fatalf("服务指定的账号不存在应判 bad，实际 %s（%s）", it.Status, it.Detail)
	}
}

func TestAppDeliverMemCapMissingIsWarn(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.UnitText = strings.Replace(f.UnitText, "MemoryMax=256M\n", "", 1)
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "memcap")
	if it.Status != healthWarn {
		t.Fatalf("没设内存上限应判 warn，实际 %s", it.Status)
	}
}

func TestAppDeliverManualRunCollapsesToThree(t *testing.T) {
	deliverPinPanelPort(t)
	a := deliverDemoApp()
	a.Run = appSvcRunManual
	f := appDeliverFacts{ConfOK: true, NginxOK: true}
	items := appDeliverItems(a, f)
	if len(items) != 3 {
		t.Fatalf("自己起的应用应收成 3 项（管没管 + 绑定 + 配置），实际 %d 项", len(items))
	}
	first := items[0]
	if first.Key != "managed" || first.Status != healthBad {
		t.Fatalf("第一项应是 managed/bad，实际 %s/%s", first.Key, first.Status)
	}
	// 那五件事一件都没做到，得在说明里点出来，不能只说"没交给面板"
	for _, word := range []string{"自启", "拉起", "日志", "账号", "上限"} {
		if !strings.Contains(first.Detail+first.Fix, word) {
			t.Fatalf("说明里应提到「%s」，实际：%s %s", word, first.Detail, first.Fix)
		}
	}
}

func TestAppDeliverServiceButUnitMissing(t *testing.T) {
	deliverPinPanelPort(t)
	a := deliverDemoApp()
	items := appDeliverItems(a, appDeliverFacts{ConfOK: true, NginxOK: true})
	if len(items) != 3 {
		t.Fatalf("服务文件丢了应收成 3 项，实际 %d 项", len(items))
	}
	first := items[0]
	if first.Key != "managed" || first.Status != healthBad {
		t.Fatalf("第一项应是 managed/bad，实际 %s/%s", first.Key, first.Status)
	}
	if !strings.Contains(first.Detail, "找不到服务文件") {
		t.Fatalf("文案要说清是「台账有、机器上没有」，实际：%s", first.Detail)
	}
}

func TestAppDeliverConfAndNginx(t *testing.T) {
	deliverPinPanelPort(t)
	f := deliverFactsGood()
	f.ConfOK = false
	if it := itemByKey(appDeliverItems(deliverDemoApp(), f), "conf"); it.Status != healthBad {
		t.Fatalf("反代片段不在应判 bad，实际 %s", it.Status)
	}
	f = deliverFactsGood()
	f.NginxOK = false
	f.NginxMsg = "配置里有语法错误"
	it := itemByKey(appDeliverItems(deliverDemoApp(), f), "conf")
	if it.Status != healthBad {
		t.Fatalf("nginx -t 不过应判 bad，实际 %s", it.Status)
	}
	if !strings.Contains(it.Detail, "语法错误") {
		t.Fatalf("要把 nginx 给的原因带出来，实际：%s", it.Detail)
	}
}

func TestAppDeliverBindRejectsNonLoopback(t *testing.T) {
	deliverPinPanelPort(t)
	a := deliverDemoApp()
	a.Target = "0.0.0.0:10000"
	it := itemByKey(appDeliverItems(a, deliverFactsGood()), "bind")
	if it.Status != healthBad {
		t.Fatalf("后端指向 0.0.0.0 应判 bad，实际 %s", it.Status)
	}
}

func TestParseMemoryMax(t *testing.T) {
	cases := map[string]int64{
		"256M": 256,
		"1G":   1024,
		"512":  512,
		"64K":  0,
		"":     0,
		"abc":  0,
		"2.5G": 0, // 小数点写法 systemd 不认，我们也当没设，别猜
	}
	for in, want := range cases {
		if got := parseMemoryMax(in); got != want {
			t.Fatalf("parseMemoryMax(%q) = %d，应为 %d", in, got, want)
		}
	}
}

func TestUnitWantsMultiUserOnlyInInstallSection(t *testing.T) {
	if !unitWantsMultiUser(deliverUnit("")) {
		t.Fatal("标准写法应认出开机自启")
	}
	moved := strings.Replace(deliverUnit(""), "[Install]", "[Service]", 1)
	if unitWantsMultiUser(moved) {
		t.Fatal("WantedBy 写在 [Service] 段不该算自启")
	}
}
