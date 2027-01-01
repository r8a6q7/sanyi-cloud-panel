package panel

import (
	"strings"
	"testing"
)

// 全好的信号表：每加一条判断规则，这里都要同步补上，不然新规则永远测不到"全好"那一支。
func goodSignals() []DiagSignal {
	return []DiagSignal{
		{"site_switch", "网站开关", "开着", true},
		{"nginx", "服务器上的网站程序", "在跑", true},
		{"conf_panel", "面板记的配置", "在", true},
		{"conf_system", "nginx 里加载的配置", "在", true},
		{"port", "端口有没有人接", "8080 端口在听", true},
		{"dir", "网站文件目录", "/www/wwwroot/x", true},
		{"index", "首页文件", "有 index.html", true},
		{"php", "PHP 8.3", "在跑", true},
		{"https", "https 证书", "在", true},
		{"disk", "磁盘", "用了 41%", true},
		{"home", "从服务器里打开这个站", "能打开，返回 200", true},
	}
}

func breakSignal(sigs []DiagSignal, key, value string) []DiagSignal {
	out := make([]DiagSignal, 0, len(sigs))
	for _, it := range sigs {
		if it.Key == key {
			it.OK = false
			it.Value = value
		}
		out = append(out, it)
	}
	return out
}

func TestJudgeDiagnosisAllGood(t *testing.T) {
	s := Site{ID: 1, Name: "gw"}
	level, verdict, steps := judgeDiagnosis(s, goodSignals())
	if level != "ok" {
		t.Fatalf("全好应该是 ok，得到 %q（%s）", level, verdict)
	}
	if !strings.Contains(verdict, "服务器外面") {
		t.Fatalf("全好时要提示问题在服务器外面，实际：%s", verdict)
	}
	if len(steps) == 0 {
		t.Fatal("全好也要给排查方向，不能空着")
	}
}

func TestJudgeDiagnosisEachReason(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		value    string
		wantPoke string // 结论里必须出现这句里的一段
		wantStep string // 第一步里必须出现这段话
	}{
		{"关着的站", "site_switch", "关着", "关着", "启用"},
		{"nginx 没跑", "nginx", "没在跑", "nginx", "重启 nginx"},
		{"面板配置丢了", "conf_panel", "不见了", "没有这个站的配置", "保存"},
		{"系统配置丢了", "conf_system", "找不到", "没有这个站的配置", "保存"},
		{"端口没听", "port", "8080 端口没人在听", "没被 nginx 加载", "重启 nginx"},
		{"目录没了", "dir", "不存在：/www/wwwroot/x", "文件目录不见了", "网站文件"},
		{"没首页", "index", "目录里没有 index.html / index.php", "没有首页文件", "网站文件"},
		{"PHP 没跑", "php", "没在跑", "502", "PHP 设置"},
		{"证书没了", "https", "找不到证书文件", "证书", "网站加密锁"},
		{"磁盘满了", "disk", "已经用了 95%", "磁盘快满了", "备份与诊断"},
		{"首页报错", "home", "服务器自己报错，返回 502", "还是不对劲", "网站日志"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := Site{ID: 1, Name: "gw", PHPVersion: "8.3"}
			sigs := breakSignal(goodSignals(), c.key, c.value)
			level, verdict, steps := judgeDiagnosis(s, sigs)
			if level == "ok" {
				t.Fatalf("%s：明明这项坏了，却判成 ok", c.name)
			}
			if !strings.Contains(verdict, c.wantPoke) {
				t.Fatalf("%s：结论里应该说到「%s」，实际：%s", c.name, c.wantPoke, verdict)
			}
			if len(steps) == 0 || !strings.Contains(steps[0], c.wantStep) {
				t.Fatalf("%s：第一步应该指到「%s」，实际：%v", c.name, c.wantStep, steps)
			}
		})
	}
}

// 多个原因同时存在时，先报"最上游"的那个：nginx 全挂了，说某个站配置丢了没意义。
func TestJudgeDiagnosisPicksUpstreamReason(t *testing.T) {
	s := Site{ID: 1, Name: "gw"}
	sigs := goodSignals()
	sigs = breakSignal(sigs, "nginx", "没在跑")
	sigs = breakSignal(sigs, "dir", "不存在：/www/wwwroot/x")

	_, verdict, _ := judgeDiagnosis(s, sigs)
	if !strings.Contains(verdict, "nginx") {
		t.Fatalf("应该先报 nginx 没跑，实际：%s", verdict)
	}
}

// 关站 + nginx 也挂：先说"你自己关的站"——用户最容易自己造成的、也最容易自己解决的。
func TestJudgeDiagnosisSiteSwitchFirst(t *testing.T) {
	s := Site{ID: 1, Name: "gw"}
	sigs := breakSignal(goodSignals(), "site_switch", "关着")
	sigs = breakSignal(sigs, "port", "8080 端口没人在听")

	_, verdict, _ := judgeDiagnosis(s, sigs)
	if !strings.Contains(verdict, "关着") {
		t.Fatalf("应该先报站是关着的，实际：%s", verdict)
	}
}

// 没采到的项不能当"坏了"——采集失败不等于故障，否则会满屏假警报。
func TestJudgeDiagnosisMissingSignalIsNotFailure(t *testing.T) {
	s := Site{ID: 1, Name: "gw"}
	sigs := []DiagSignal{{"site_switch", "网站开关", "开着", true}}
	level, verdict, _ := judgeDiagnosis(s, sigs)
	if level != "ok" {
		t.Fatalf("只采到开关且正常，应该判 ok，实际 %q（%s）", level, verdict)
	}
}

// collectSignals 面对一个根本不存在的站，也不能崩，并且要如实说"目录不存在"。
func TestCollectSignalsMissingSite(t *testing.T) {
	s := Site{ID: 99, Name: "no-such-site-xyz", RootPath: "/tmp/no-such-site-xyz-不存在", Status: 1, Port: 1}
	sigs := collectSignals(s)
	got := map[string]DiagSignal{}
	for _, it := range sigs {
		got[it.Key] = it
	}
	for _, k := range []string{"site_switch", "nginx", "conf_panel", "conf_system", "port", "dir", "home"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("少了信号 %s", k)
		}
	}
	if got["dir"].OK {
		t.Fatal("目录不存在，dir 不能判成正常")
	}
	if got["port"].OK {
		t.Fatal("1 端口没人在听，port 不能判成正常")
	}
}

// 纯网页站首页报错，建议里不能扯 PHP——那站根本不跑 PHP，说了只会让人到处乱找。
func TestJudgeDiagnosisHomeTipMatchesSiteType(t *testing.T) {
	s := Site{ID: 1, Name: "gw", PHPEnabled: 0}
	sigs := breakSignal(goodSignals(), "home", "服务器自己报错，返回 502")
	_, verdict, steps := judgeDiagnosis(s, sigs)
	if !strings.Contains(verdict, "502") {
		t.Fatalf("结论里要带上看到的状态码，实际：%s", verdict)
	}
	for _, st := range steps {
		if strings.Contains(st, "PHP 站") {
			t.Fatalf("纯网页站不该给 PHP 的建议：%s", st)
		}
	}
	if !strings.Contains(strings.Join(steps, " "), "不跑 PHP") {
		t.Fatalf("要给纯网页站一句对应的提醒，实际：%v", steps)
	}
}
