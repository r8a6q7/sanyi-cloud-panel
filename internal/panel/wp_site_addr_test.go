package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sampleWpConfigAddr = `<?php
define( 'DB_NAME', 'wpdb_x' );
define( 'DB_USER', 'wpdb_x' );
define( 'DB_PASSWORD', 'p@ss' );
define( 'DB_HOST', '127.0.0.1' );
$table_prefix = 'xy_';
`

// wp-config 里的库名、库地址、表前缀都得读对。
// 表前缀读错会把 SQL 打到一张不存在的表上，改地址直接失败。
func TestReadWPSiteConf(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfigAddr), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, ok := readWPSiteConf(Site{Name: "t1", RootPath: root})
	if !ok {
		t.Fatal("没读到 wp-config")
	}
	if conf.DBName != "wpdb_x" || conf.Prefix != "xy_" || conf.DBHost != "127.0.0.1" {
		t.Fatalf("读出来的不对：%+v", conf)
	}
	if !isLocalDBHost(conf.DBHost) {
		t.Fatal("127.0.0.1 应该算本机")
	}
}

// 框架站把 wp-config 放在 public 下面，也得能读到。
func TestReadWPSiteConfPublic(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, "public", "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfigAddr), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, ok := readWPSiteConf(Site{Name: "t2", RootPath: root})
	if !ok || conf.Path != p {
		t.Fatalf("public 下面那份没读到：%+v ok=%v", conf, ok)
	}
}

// 不是 WordPress 的站（没有 wp-config）不该被当成错误，也不该有提示。
func TestSyncSkipsNonWordPress(t *testing.T) {
	root := t.TempDir()
	changed, note := syncWordPressSiteAddr(Site{Name: "t3", RootPath: root, Status: 1, Domain: "a.com"}, false)
	if changed || note != "" {
		t.Fatalf("普通站被动手了：changed=%v note=%q", changed, note)
	}
}

// 站停着不碰：用户可能故意停站，库里地址还是老的对他也无所谓。
func TestSyncSkipsStoppedSite(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(sampleWpConfigAddr), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, note := syncWordPressSiteAddr(Site{Name: "t4", RootPath: root, Status: 0, Domain: "a.com"}, false)
	if changed || note != "" {
		t.Fatalf("停用的站被动手了：changed=%v note=%q", changed, note)
	}
}

// 库在别人机器上：一个字节都不动，但必须给人话，且话里有明确的改法。
func TestSyncExternalDBSaysHowToFix(t *testing.T) {
	root := t.TempDir()
	cfg := strings.Replace(sampleWpConfigAddr, "'127.0.0.1'", "'10.0.0.5'", 1)
	if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, note := syncWordPressSiteAddr(Site{Name: "t5", RootPath: root, Status: 1, Domain: "abc.com", Port: 80}, false)
	if changed {
		t.Fatal("外部库不该被改")
	}
	if !strings.Contains(note, "不碰人家的库") || !strings.Contains(note, "http://abc.com") {
		t.Fatalf("提示不对：%q", note)
	}
}

// 库名里带反引号、分号这类东西，一律拒绝拼 SQL。
func TestSyncRejectsBadIdentifiers(t *testing.T) {
	root := t.TempDir()
	cfg := strings.Replace(sampleWpConfigAddr, "'wpdb_x'", "'wpdb`x;drop'", 1)
	if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, note := syncWordPressSiteAddr(Site{Name: "t6", RootPath: root, Status: 1, Domain: "abc.com"}, false)
	if changed || !strings.Contains(note, "读着不对") {
		t.Fatalf("坏库名没拦住：changed=%v note=%q", changed, note)
	}
}

// 目标地址要按"归一方向 + https + 端口"三样算对。
func TestWPTargetURL(t *testing.T) {
	cases := []struct {
		name    string
		site    Site
		hasCert bool
		want    string
	}{
		{"裸域 http 80", Site{Domain: "abc.com", Port: 80}, false, "http://abc.com"},
		{"开了强制 https", Site{Domain: "abc.com", Port: 80, ForceHTTPS: 1}, false, "https://abc.com"},
		{"有证书就记 https", Site{Domain: "abc.com", Port: 80}, true, "https://abc.com"},
		{"www 当主", Site{Domain: "abc.com", Port: 80, PreferWWW: 1}, true, "https://www.abc.com"},
		{"裸域当主（台账绑的是 www）", Site{Domain: "www.abc.com", Port: 80, PreferWWW: 2}, true, "https://abc.com"},
		{"www 当主但台账已经是 www", Site{Domain: "www.abc.com", Port: 80, PreferWWW: 1}, true, "https://www.abc.com"},
		{"非标准端口要带端口", Site{Domain: "abc.com", Port: 8081}, false, "http://abc.com:8081"},
		{"按端口站（无域名）", Site{Domain: "", Port: 8081}, false, ""},
	}
	for _, c := range cases {
		got := wpTargetURL(c.site, c.hasCert)
		if c.want == "" {
			// 无域名时依赖本机公网 IP，只要求"是 http 的 IP:端口"，不钉死 IP
			if !strings.HasPrefix(got, "http://") || !strings.HasSuffix(got, ":8081") {
				t.Fatalf("%s：%q 看着不对", c.name, got)
			}
			continue
		}
		if got != c.want {
			t.Fatalf("%s：想要 %q，实际 %q", c.name, c.want, got)
		}
	}
}

// 英文大小写、末尾斜杠都不该被当成"地址变了"。
func TestWPTargetURLNormalizes(t *testing.T) {
	s := Site{Domain: "ABC.com", Port: 80}
	if got := wpTargetURL(s, false); got != "http://abc.com" {
		t.Fatalf("域名没转小写：%q", got)
	}
}

// 证书装好后是按域名找站点的：裸域、www 都要认，不相干的站一个都不能碰。
// 认错名字的后果是"明明签了证书、站点却被改到别的域名上"。
func TestSyncForDomainPicksMatchingSites(t *testing.T) {
	mk := func(name, domain string) Site {
		root := t.TempDir()
		cfg := strings.Replace(sampleWpConfigAddr, "'127.0.0.1'", "'10.0.0.5'", 1)
		if err := os.WriteFile(filepath.Join(root, "wp-config.php"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return Site{Name: name, RootPath: root, Status: 1, Domain: domain, Port: 80}
	}
	old := db
	db = &Store{Sites: []Site{
		mk("裸域站", "abc.com"),
		mk("www站", "www.abc.com"),
		mk("别人家", "other.com"),
	}}
	defer func() { db = old }()

	note := syncWordPressForDomain("abc.com")
	if !strings.Contains(note, "裸域站") || !strings.Contains(note, "www站") {
		t.Fatalf("裸域和 www 两个站都该被管到：%q", note)
	}
	if strings.Contains(note, "别人家") {
		t.Fatalf("不相干的站被动了：%q", note)
	}
}

// wpAddrSyncNote 里要是再自己 storeMu.Lock()，同一把不可重入的锁重入，
// 这个请求永远不返回、全站所有请求跟着排队，只能重启面板——真机上踩过。
// 这个测试就按住锁调一次：必须能立刻返回，超时即判定为自锁。
func TestWpAddrSyncNoteNoSelfLock(t *testing.T) {
	s := Site{ID: 9001, Name: "锁测试", Status: 1, Domain: "abc.com", Port: 80}
	storeMu.Lock()
	done := make(chan string, 1)
	go func() { done <- wpAddrSyncNote(s, true) }()
	var note string
	select {
	case note = <-done:
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("持着全局写锁时 wpAddrSyncNote 卡住不返回：里面又拿了一次 storeMu，保存站点会把全站锁死")
	}
	storeMu.Unlock()
	// 这个站点没有根目录、也不是 WordPress，不该冒提示
	if note != "" {
		t.Fatalf("普通站不该有提示：%q", note)
	}
	// 地址没变就什么都不该做（连库都不该碰）
	if got := wpAddrSyncNote(s, false); got != "" {
		t.Fatalf("地址没变也动了手：%q", got)
	}
}
