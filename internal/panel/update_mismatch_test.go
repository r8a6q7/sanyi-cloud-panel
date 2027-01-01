package panel

// 自动升级换的是"当前进程那个文件"，换完靠 systemctl restart 拉起来。
// 两边不是同一个文件时，新程序换到了 A、服务却从 B 启动——用户看到"升级成功、版本没变"，
// 还以为升级坏了。所以升级前必须先对一眼，对不上就停手并说清。
//
// 反过来更要紧：判不出来的时候**不能**拦（读不到 unit、拿不到自身路径），
// 否则正常用户会莫名其妙升不了级。

import (
	"os"
	"path/filepath"
	"testing"
)

func withFakeUpdateUnit(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir = dir
	updateSelfBinary = func() string { return filepath.Join(dir, "sanyi-panel") }
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// 两边指向不同文件：拦住，并说清两边分别是哪个。
func TestUpdateBinaryMismatch(t *testing.T) {
	dir := t.TempDir()
	withFakeUpdateUnit(t, "ExecStart="+filepath.Join(dir, "sanyi-panel")+" --port 7475\n")
	// 这里 updateSelfBinary 指向临时目录里的同名文件，跟 unit 里写的不是同一个
	if why := updateBinaryMismatch("sanyi-panel"); why == "" {
		t.Fatalf("两边不是同一个文件，该拦")
	}
}

func TestUpdateBinaryMismatchSameFile(t *testing.T) {
	// unit 与自身指向同一个文件：放行
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir = dir
	bin := filepath.Join(dir, "sanyi-panel")
	updateSelfBinary = func() string { return bin }
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"),
		[]byte("ExecStart="+bin+" --port 7475 --host 0.0.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("同一个文件不该拦，实际：%s", why)
	}
}

func TestUpdateBinaryMismatchSymlink(t *testing.T) {
	// 一个是软链、一个是真路径，指同一个文件：放行
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir = dir
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	real := filepath.Join(dir, "real-bin")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "sanyi-panel")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	updateSelfBinary = func() string { return real }
	if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"),
		[]byte("ExecStart="+link+" --port 7475\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("软链指同一个文件不该拦，实际：%s", why)
	}
}

// 判不出来就不拦：读不到 unit、unit 里没 ExecStart、拿不到自身路径，都放行。
func TestUpdateBinaryMismatchNoOpinion(t *testing.T) {
	// 1. unit 文件根本不在
	withFakeUpdateUnit(t, "")
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("读不到 unit 不该拦，实际：%s", why)
	}
	// 2. unit 里没有 ExecStart（比如是别的写法）
	withFakeUpdateUnit(t, "Description=三亿控云面板\n[Service]\nType=simple\n")
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("没有 ExecStart 不该拦，实际：%s", why)
	}
	// 3. 拿不到自身路径
	dir := t.TempDir()
	oldDir, oldSelf := updateUnitDir, updateSelfBinary
	updateUnitDir, updateSelfBinary = dir, func() string { return "" }
	t.Cleanup(func() { updateUnitDir, updateSelfBinary = oldDir, oldSelf })
	if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"),
		[]byte("ExecStart=/opt/whatever/sanyi-panel\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := updateBinaryMismatch("sanyi-panel"); why != "" {
		t.Fatalf("拿不到自身路径不该拦，实际：%s", why)
	}
}

// ExecStart 的几种写法都要认得出程序本身（引号包路径、前面带 -）。
func TestUnitExecStartParsing(t *testing.T) {
	cases := []struct{ body, want string }{
		{"ExecStart=/www/test-deploy/sanyi-panel --port 7475\n", "/www/test-deploy/sanyi-panel"},
		{"ExecStart=\"/opt/面板 目录/sanyi-panel\" --port 1\n", "/opt/面板 目录/sanyi-panel"},
		{"ExecStart=-/opt/x/sanyi-panel --port 1\n", "/opt/x/sanyi-panel"},
		{"Type=simple\nExecStart=/a/b\n", "/a/b"},
		{"Type=simple\n", ""},
	}
	for _, c := range cases {
		dir := t.TempDir()
		old := updateUnitDir
		updateUnitDir = dir
		if err := os.WriteFile(filepath.Join(dir, "sanyi-panel.service"), []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := unitExecStart("sanyi-panel"); got != c.want {
			t.Errorf("body=%q 该解析出 %q，实际 %q", c.body, c.want, got)
		}
		updateUnitDir = old
	}
}
