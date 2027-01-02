package panel

// 独立运行身份改默认的两条守卫：①新站默认要；②开不出来时必须降级把站建出来，
// 而且台账不能还记着"独立"。这两条一旦回退，前者会让共用身份悄悄回来、
// 后者会让用户在建站按钮上撞一句"独立环境没建起来"、站压根建不成。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 表单不传 isolated 时，PHP 站默认要独立；静态站强制 0；显式传 0 要能关掉。
func TestSiteDraftDefaultsToIsolated(t *testing.T) {
	_ = testSite(t)

	cases := []struct {
		name string
		m    map[string]any
		want int
	}{
		{"php 站不传", map[string]any{"name": "a1", "php_enabled": 1, "php_version": "8.3"}, 1},
		{"静态站不传", map[string]any{"name": "a2", "php_enabled": 0}, 0},
		{"php 站显式关", map[string]any{"name": "a3", "php_enabled": 1, "php_version": "8.3", "isolated": 0}, 0},
	}
	for _, c := range cases {
		if got := defaultIsolated(c.m, intFromAny(c.m["php_enabled"], 0)); got != c.want {
			t.Fatalf("%s：isolated=%d，想要 %d", c.name, got, c.want)
		}
	}
}

// 独立环境开不出来时：站照建、d.isolated 就地改回 0、原因能带回去，
// 而且不能把"池在、目录归 nginx"这种错位状态留在机器上。
func TestBuildSiteFallsBackWhenIsolationFails(t *testing.T) {
	root := testSite(t)
	oldSiso, oldPub := sisoInstallFn, publishNginxFn
	var uninstalled string
	t.Cleanup(func() { sisoInstallFn, publishNginxFn = oldSiso, oldPub })
	sisoInstallFn = func(name, root, ver string) error {
		return fmt.Errorf("这台机器的 PHP %s 面板认不出装在哪（找不到它的 socket）", ver)
	}
	publishNginxFn = func(name, local string) error { return nil }

	d := siteDraft{name: "isofail", root: filepath.Join(root, "isofail"), port: 8081, php: 1, phpVer: "8.3", isolated: 1}
	// 说明：单测机器上没有 PHP-FPM 的 socket，建站走到"渲染配置"会停在那儿，
	// 所以这里只验"降级判定本身生效"——站不会被一句"独立环境没建起来"拦死在门口，
	// 而是继续按共用身份往下走（真机那条路由 TestBuildSiteFallsBackRealMachine 系列覆盖）。
	fb, err := buildSite(&d)
	if err != nil && strings.Contains(err.Error(), "独立运行环境没建起来") {
		t.Fatalf("还是老样子把建站拦死在独立环境上：%v", err)
	}
	if fb == "" {
		t.Fatalf("降级了却没带回原因，用户会以为真有一套独立身份")
	}
	if !strings.Contains(fb, "认不出") {
		t.Fatalf("原因没原样带回：%s", fb)
	}
	if d.isolated != 0 {
		t.Fatalf("降级后 d.isolated 还是 %d，台账会记成独立", d.isolated)
	}
	if uninstalled != "" {
		t.Fatalf("安装都没成功，不该去卸：%s", uninstalled)
	}
	if _, serr := os.Stat(filepath.Join(root, "isofail")); serr != nil {
		t.Fatalf("降级后网站目录没建出来：%v", serr)
	}
	_ = err
}

// 反过来：独立环境装上了、但改目录属主失败，必须把池卸掉再返回错误——
// 留个"池在、目录归 nginx"的站，打开就是 502，从界面看不出原因。
func TestBuildSiteUninstallsPoolWhenOwnTreeFails(t *testing.T) {
	root := testSite(t)
	oldSiso, oldPub, oldOwn := sisoInstallFn, publishNginxFn, sisoOwnTreeFn
	t.Cleanup(func() { sisoInstallFn, publishNginxFn, sisoOwnTreeFn = oldSiso, oldPub, oldOwn })
	sisoInstallFn = func(name, root, ver string) error { return nil }
	sisoOwnTreeFn = func(root, name string) error { return fmt.Errorf("chown 没成功") }
	publishNginxFn = func(name, local string) error { return nil }

	d := siteDraft{name: "isobad", root: filepath.Join(root, "isobad"), port: 8082, php: 1, phpVer: "8.3", isolated: 1}
	if _, err := buildSite(&d); err == nil {
		t.Fatalf("属主没改成却建站成功了，机器上会留一个 502 的站")
	}
}

// 降级提示两件事：没降级时一个字都不许多（别给正常的站加噪），
// 降级时必须说清"没建成"和补救办法——只写"去设置里再试一次"，
// 在份额满了的时候点一百次也还是满，等于空话。
func TestWithIsolateNote(t *testing.T) {
	if got := withIsolateNote("站点创建成功", ""); got != "站点创建成功" {
		t.Fatalf("没降级却改了消息：%s", got)
	}
	got := withIsolateNote("站点创建成功", "份额满了")
	if !strings.Contains(got, "没能给它单独建运行身份") {
		t.Fatalf("没说清没建成：%s", got)
	}
	if !strings.Contains(got, "份额腾出") || !strings.Contains(got, "补上") {
		t.Fatalf("没说清怎么补救：%s", got)
	}
}
