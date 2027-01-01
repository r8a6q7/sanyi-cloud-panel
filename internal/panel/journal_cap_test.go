package panel

// journald 上限的测试。重点不是"写进去了"，是"别人的设定不许覆盖"：
// 这台机器上原样就有的配置，比我们拍的默认更该被尊重。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSystemMaxUseInParses(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"[Journal]\nSystemMaxUse=500M\n", "500M"},
		{"#SystemMaxUse=1G\n", ""},         // 注释 = 没设
		{";SystemMaxUse=1G\n", ""},         // 分号注释也一样
		{"[Journal]\nSystemMaxUse=\n", ""}, // 空值不算设了
		{"", ""},
	}
	for _, c := range cases {
		if got := systemMaxUseIn(c.text); got != c.want {
			t.Fatalf("解析 %q 得到 %q，应为 %q", c.text, got, c.want)
		}
	}
}

// 主文件已经设了上限：一个字节都不许改
func TestEnsureJournalCapRespectsExisting(t *testing.T) {
	dir := t.TempDir()
	oldMain, oldDrop := journaldMainConf, journalCapDropin
	defer func() { journaldMainConf, journalCapDropin = oldMain, oldDrop }()
	journaldMainConf = filepath.Join(dir, "journald.conf")
	journalCapDropin = filepath.Join(dir, "conf.d", "50-sanyi-panel.conf")
	if err := os.WriteFile(journaldMainConf, []byte("[Journal]\nSystemMaxUse=2G\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	size, wrote := ensureJournalCap()
	if wrote {
		t.Fatalf("主文件已经设了 2G，不该再写 drop-in")
	}
	if size != "2G" {
		t.Fatalf("应当回报机器上现有的上限 2G，实际 %q", size)
	}
	if _, err := os.Stat(journalCapDropin); err == nil {
		t.Fatalf("不该创建 drop-in 文件")
	}
}

// drop-in 目录里别的程序（宝塔、云厂商镜像、运维手写的）已经设了上限：
// 一样不许覆盖。真机上就是这么翻车的：机器上 limit.conf 写着 200M，
// 面板还是把自己那份写了进去。
func TestEnsureJournalCapRespectsOtherDropin(t *testing.T) {
	dir := t.TempDir()
	oldMain, oldDrop := journaldMainConf, journalCapDropin
	defer func() { journaldMainConf, journalCapDropin = oldMain, oldDrop }()
	journaldMainConf = filepath.Join(dir, "journald.conf")
	journalCapDropin = filepath.Join(dir, "conf.d", "50-sanyi-panel.conf")
	if err := os.WriteFile(journaldMainConf, []byte("[Journal]\n#SystemMaxUse=1G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	confd := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(confd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confd, "limit.conf"), []byte("[Journal]\nSystemMaxUse=200M\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	size, wrote := ensureJournalCap()
	if wrote {
		t.Fatalf("drop-in 目录里别人已经设了 200M，不该再写")
	}
	if size != "200M" {
		t.Fatalf("应当回报别处设的 200M，实际 %q", size)
	}
	if _, err := os.Stat(journalCapDropin); err == nil {
		t.Fatalf("不该创建自己那份 drop-in")
	}
}

// 生效顺序：drop-in 里文件名靠后的覆盖靠前的，主文件最底。
func TestJournaldConfiguredCapOrder(t *testing.T) {
	dir := t.TempDir()
	oldMain, oldDrop := journaldMainConf, journalCapDropin
	defer func() { journaldMainConf, journalCapDropin = oldMain, oldDrop }()
	journaldMainConf = filepath.Join(dir, "journald.conf")
	journalCapDropin = filepath.Join(dir, "conf.d", "50-sanyi-panel.conf")
	confd := filepath.Join(dir, "conf.d")
	if err := os.MkdirAll(confd, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(journaldMainConf, []byte("[Journal]\nSystemMaxUse=4G\n"), 0o644)
	_ = os.WriteFile(filepath.Join(confd, "10-a.conf"), []byte("[Journal]\nSystemMaxUse=1G\n"), 0o644)
	_ = os.WriteFile(filepath.Join(confd, "90-b.conf"), []byte("[Journal]\nSystemMaxUse=300M\n"), 0o644)
	if got := journaldConfiguredCap(); got != "300M" {
		t.Fatalf("文件名靠后的 drop-in 该生效（300M），实际 %q", got)
	}
}

// 真没有上限的机器：写 drop-in 并只写一次；第二次调用看到已有上限就不再动。
// 用 runRootHook 替掉 systemctl restart，测试机上不真重启 journald。
func TestEnsureJournalCapWritesOnce(t *testing.T) {
	dir := t.TempDir()
	oldMain, oldDrop := journaldMainConf, journalCapDropin
	oldDemo, oldHook := DemoMode, runRootHook
	defer func() {
		journaldMainConf, journalCapDropin = oldMain, oldDrop
		DemoMode, runRootHook = oldDemo, oldHook
	}()
	journaldMainConf = filepath.Join(dir, "journald.conf")
	journalCapDropin = filepath.Join(dir, "conf.d", "50-sanyi-panel.conf")
	if err := os.WriteFile(journaldMainConf, []byte("[Journal]\n#SystemMaxUse=1G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	DemoMode = false
	restarted := 0
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin == "systemctl" && len(args) > 0 && args[0] == "restart" {
			restarted++
		}
		return "", 0, nil
	}

	size, wrote := ensureJournalCap()
	if !wrote || size != journalCapDefault {
		t.Fatalf("没设过的机器应当写入默认上限，实际 size=%q wrote=%v", size, wrote)
	}
	if restarted != 1 {
		t.Fatalf("写完要让 journald 重读一次配置，实际重启 %d 次", restarted)
	}
	raw, err := os.ReadFile(journalCapDropin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "SystemMaxUse="+journalCapDefault) {
		t.Fatalf("drop-in 内容不对：%s", raw)
	}
	// 第二次：已经有上限了，不该重复写、也不该再重启
	if _, wrote2 := ensureJournalCap(); wrote2 {
		t.Fatalf("已经有上限了还重复写")
	}
	if restarted != 1 {
		t.Fatalf("不该重复重启 journald，实际 %d 次", restarted)
	}
}
