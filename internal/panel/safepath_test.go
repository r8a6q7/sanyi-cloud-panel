package panel

import (
	"os"
	"path/filepath"
	"testing"
)

// 站点根内的绝对路径要能用；根外的一律拒绝。
// 之前绝对路径会被当成相对路径再拼一层，目录建到 /www/wwwroot/www/wwwroot/...
// 还回"创建成功"，用户在自己的目录里找不到东西。
func TestSafePathAbsolute(t *testing.T) {
	oldBase := NginxWebRoot
	defer func() { NginxWebRoot = oldBase }()
	tmp := t.TempDir()
	NginxWebRoot = tmp
	if err := os.MkdirAll(filepath.Join(tmp, "site"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := safePath(filepath.Join(tmp, "site", "a.txt"))
	if err != nil {
		t.Fatalf("根内绝对路径应当能用: %v", err)
	}
	if want := filepath.Join(tmp, "site", "a.txt"); got != want {
		t.Fatalf("解析错位: got %s want %s", got, want)
	}

	if _, err := safePath("/etc/passwd"); err == nil {
		t.Fatal("根外绝对路径必须拒绝")
	}
	if _, err := safePath("../../etc"); err == nil {
		t.Fatal("../ 穿越必须拒绝")
	}
	// 相对路径的老用法不变
	got2, err := safePath("site")
	if err != nil || got2 != filepath.Join(tmp, "site") {
		t.Fatalf("相对路径解析变了: %v %s", err, got2)
	}
}
