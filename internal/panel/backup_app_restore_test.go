package panel

import (
	"strings"
	"testing"
)

// 备份包是外部文件（别人给的、可能被改过）。清单里的相对段、工作目录、
// 程序文件位置都不能照单全信，否则恢复时会在网站目录外面建目录、写文件。
func TestSafeSubJoinRejectsEscape(t *testing.T) {
	base := t.TempDir()
	for _, bad := range []string{"", "   ", "..", "../x", "../../etc", "/etc", "/", "a/../../b"} {
		if _, ok := safeSubJoin(base, bad); ok {
			t.Fatalf("%q 本该被拒，却当成了包里的合法位置", bad)
		}
	}
	for _, good := range []string{"shop", "shop/public", "a.b/c"} {
		p, ok := safeSubJoin(base, good)
		if !ok {
			t.Fatalf("%q 是正常相对段，却被拒了", good)
		}
		if !withinDir(p, base) {
			t.Fatalf("%q 拼出来跑到 base 外面了：%q", good, p)
		}
	}
}

func TestAppRestoreDirNeverEscapesSiteRoot(t *testing.T) {
	old := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = old }()

	cases := []struct {
		name string
		m    manifestApp
	}{
		{"正常的相对段", manifestApp{Name: "shop", WebSub: "shop/public"}},
		{"相对段往上跑", manifestApp{Name: "shop", WebSub: "../../etc/cron.d"}},
		{"相对段是绝对路径", manifestApp{Name: "shop", WebSub: "/etc"}},
		{"名字里带上级目录", manifestApp{Name: "../../evil", WorkDir: ""}},
		{"工作目录指到 /etc", manifestApp{Name: "shop", WorkDir: "/etc"}},
		{"工作目录指到 /etc 的子目录", manifestApp{Name: "shop", WorkDir: "/etc/cron.d"}},
		{"什么都没有", manifestApp{Name: "../.."}},
	}
	for _, c := range cases {
		got := appRestoreDir(c.m)
		if !withinDir(got, NginxWebRoot) {
			t.Fatalf("%s：恢复目录跑到网站目录外面去了：%q", c.name, got)
		}
		if strings.Contains(got, "..") {
			t.Fatalf("%s：恢复目录里还带着 ..：%q", c.name, got)
		}
	}
	// 白名单根下面的工作目录仍然照用（换机器时程序还得在原来的位置跑）
	if got := appRestoreDir(manifestApp{Name: "shop", WorkDir: "/opt/order"}); got != "/opt/order" {
		t.Fatalf("白名单根下的工作目录该照用，却变成了 %q", got)
	}
}
