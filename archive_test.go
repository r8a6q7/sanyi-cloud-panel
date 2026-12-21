package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtractSlip(t *testing.T) {
	dst := t.TempDir()
	// 含 ../ 越界条目，解包必须报错
	if _, err := extractTarGz("/tmp/evil.tar.gz", dst, false); err == nil {
		t.Fatal("越界压缩包应该被拒绝")
	}
	// 目标目录外不能出现文件
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dst), "escape.txt")); err == nil {
		t.Fatal("越界文件被写到了目标目录外面")
	}
}

func TestRoundTrip(t *testing.T) {
	work := t.TempDir()
	src := filepath.Join(work, "src")
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("world"), 0o644)

	archive := filepath.Join(work, "out.tar.gz")
	if err := createTarGz(archive, []archiveEntry{{src, "files/src"}}); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(work, "dst")
	if _, err := extractTarGz(archive, dst, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dst, "files", "src", "sub", "b.txt"))
	if err != nil || string(data) != "world" {
		t.Fatalf("往返后内容不对: %v %q", err, data)
	}
}
