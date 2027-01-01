package panel

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 恢复备份是唯一"接受外来压缩包、再往盘上写"的入口。
// 越界路径早就有防护，体积这条一直没管——拿自己的大备份往小盘恢复，
// 会把盘写满，连面板自己都写不进数据。

func writeTarGz(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveFootprintCountsUnpackedSize(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "a.tar.gz")
	// 两万个相同字符，压缩后几百字节；但"解开后占多大"必须按两万算。
	writeTarGz(t, pkg, map[string]string{
		"files/big.bin":    strings.Repeat("x", 20000),
		"store/store.json": "{}",
	})
	total, count, err := archiveFootprint(pkg)
	if err != nil {
		t.Fatalf("算不出来：%v", err)
	}
	if count != 2 {
		t.Fatalf("条目数不对，实际 %d", count)
	}
	if total != 20002 {
		t.Fatalf("解开后总大小算错了，实际 %d；这个数必须是解开后的大小，不能用压缩后的大小", total)
	}
}

func TestExtractRefusesWhenDiskTooSmall(t *testing.T) {
	oldFree := freeBytesAt
	defer func() { freeBytesAt = oldFree }()

	dir := t.TempDir()
	pkg := filepath.Join(dir, "a.tar.gz")
	writeTarGz(t, pkg, map[string]string{
		"files/big.bin": strings.Repeat("z", 8192),
	})
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	// 假装目标盘只剩 1KB，而这包解开要 8KB
	freeBytesAt = func(string) int64 { return 1024 }

	_, err := extractTarGz(pkg, out, false)
	if err == nil {
		t.Fatal("空间明明不够，还是往下解了——真机上这会把盘写满")
	}
	if !strings.Contains(err.Error(), "一个文件都没动") {
		t.Fatalf("提示没告诉用户没动文件，他会担心数据被搞坏：%v", err)
	}

	// 关键：拒绝的时候不能已经写出半截东西
	entries, _ := os.ReadDir(out)
	if len(entries) != 0 {
		t.Fatalf("拒绝之前就已经写进去了 %d 个文件", len(entries))
	}

	// 空间够了就得放行
	freeBytesAt = func(string) int64 { return 1 << 30 }
	if _, err := extractTarGz(pkg, out, false); err != nil {
		t.Fatalf("空间够却被拦：%v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "files", "big.bin")); err != nil {
		t.Fatal("放行了却没真解出来")
	}
}

func TestExtractRejectsTooManyEntries(t *testing.T) {
	oldMax := maxArchiveEntries
	defer func() { maxArchiveEntries = oldMax }()
	maxArchiveEntries = 3

	oldFree := freeBytesAt
	defer func() { freeBytesAt = oldFree }()
	freeBytesAt = func(string) int64 { return 1 << 30 }

	dir := t.TempDir()
	pkg := filepath.Join(dir, "many.tar.gz")
	writeTarGz(t, pkg, map[string]string{
		"a": "1", "b": "2", "c": "3", "d": "4", "e": "5",
	})
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := extractTarGz(pkg, out, false)
	if err == nil {
		t.Fatal("条目数超上限却没拦，异常包可以靠海量小文件拖死面板")
	}
	if !strings.Contains(err.Error(), "文件") {
		t.Fatalf("提示没说清是文件太多：%v", err)
	}
}

func TestExtractRejectsTraversal(t *testing.T) {
	oldFree := freeBytesAt
	defer func() { freeBytesAt = oldFree }()
	freeBytesAt = func(string) int64 { return 1 << 30 }

	dir := t.TempDir()
	pkg := filepath.Join(dir, "evil.tar.gz")
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarGz(t, pkg, map[string]string{"../../etc/passwd": "pwned"})

	_, err := extractTarGz(pkg, out, false)
	if err == nil {
		t.Fatal("带 ../ 的包必须直接拒绝")
	}
	if !strings.Contains(err.Error(), "越界") {
		t.Fatalf("提示没说清是越界：%v", err)
	}
}
