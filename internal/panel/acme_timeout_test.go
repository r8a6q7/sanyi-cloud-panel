package panel

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 超时必须真的兜住：跑一个"自己再 fork 一层、孙子进程握着输出管道"的假 acme.sh。
// 这正是真机上遇到的问题——只杀最外层，Run 会一直等管道关闭，界面永远停在"正在申请"。
func TestAcmeRunTimeoutKillsWholeGroup(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "fake-acme.sh")
	body := "#!/bin/sh\n# 孙子进程继承 stdout，故意不去关它\nsh -c 'sleep 30' &\nsleep 30\n"
	if err := os.WriteFile(sh, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, code, err := acmeRun(sh, nil, 1*time.Second)
	used := time.Since(start)
	if err == nil {
		t.Fatalf("应当报超时，实际没报错（code=%d）", code)
	}
	if code != -1 {
		t.Fatalf("超时的退出码应当是 -1，实际 %d", code)
	}
	// 1 秒超时 + 5 秒兜底，留足余量算 15 秒；超过就说明又卡住了
	if used > 15*time.Second {
		t.Fatalf("超时没兜住，卡了 %v", used)
	}
}

// 正常退出的命令要原样把输出和退出码带回来，不能被超时逻辑改坏。
func TestAcmeRunNormalExit(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "ok.sh")
	if err := os.WriteFile(sh, []byte("#!/bin/sh\necho hello-from-acme\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code, err := acmeRun(sh, nil, 10*time.Second)
	if err != nil || code != 0 {
		t.Fatalf("正常命令不该报错：err=%v code=%d", err, code)
	}
	if out != "hello-from-acme" {
		t.Fatalf("输出没带回来：%q", out)
	}
}

// 退出码非 0 的命令，要把码带回来（业务层靠它判断"签没签成"）。
func TestAcmeRunNonZero(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "bad.sh")
	if err := os.WriteFile(sh, []byte("#!/bin/sh\necho boom >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code, _ := acmeRun(sh, nil, 10*time.Second)
	if code != 2 {
		t.Fatalf("退出码应当是 2，实际 %d", code)
	}
	if out != "boom" {
		t.Fatalf("stderr 应当被收进输出：%q", out)
	}
}
