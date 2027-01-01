package panel

import (
	"os"
	"path/filepath"
	"testing"
)

// 站点根被写成 "/"，以前会被当成"跑到网站外面"直接拒。
func TestSafePathRootSlash(t *testing.T) {
	old := NginxWebRoot
	NginxWebRoot = t.TempDir()
	defer func() { NginxWebRoot = old }()

	got, err := safePath("/")
	if err != nil {
		t.Fatalf("传 \"/\" 应该当成站点根，实际报错: %v", err)
	}
	want, _ := filepath.Abs(NginxWebRoot)
	if filepath.Clean(got) != filepath.Clean(want) {
		t.Fatalf("根路径解析成了 %q，应为 %q", got, want)
	}
	if _, serr := os.Stat(got); serr != nil {
		t.Fatalf("解析出来的根不存在: %v", serr)
	}
	// 根外面还是得拦住
	if _, err := safePath("/etc/passwd"); err == nil {
		t.Fatal("站点根外的绝对路径不该放行")
	}
}
