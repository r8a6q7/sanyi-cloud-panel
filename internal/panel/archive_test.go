package panel

import (
	"archive/tar"
	"compress/gzip"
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

// 包里的“普通文件”也能被带出去：目标目录里预先躺着一个指向界外的旧链接，
// 包里那条 preexist/inner.txt 名字完全合法、不含 ../、不是绝对路径。
// 只按名字判越界挡不住它，必须把父目录的真实路径也核一遍。
func TestExtractThroughPreexistingSymlink(t *testing.T) {
	work := t.TempDir()
	dst := filepath.Join(work, "dst")
	outside := filepath.Join(work, "outside")
	for _, d := range []string{dst, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dst, "preexist")); err != nil {
		t.Skipf("这台机器建不了软链接：%v", err)
	}

	archive := filepath.Join(work, "evil2.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("escaped")
	if err := tw.WriteHeader(&tar.Header{Name: "preexist/inner.txt", Mode: 0o644,
		Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	f.Close()

	if _, err := extractTarGz(archive, dst, false); err == nil {
		t.Fatal("经由目标目录里已有的软链接写到界外，应该被拒绝")
	}
	if _, err := os.Lstat(filepath.Join(outside, "inner.txt")); err == nil {
		t.Fatal("文件真的被写到目标目录外面了")
	}
}
