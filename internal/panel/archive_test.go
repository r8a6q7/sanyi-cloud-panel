package panel

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 原 archive_quota_test.go =====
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

// ===== 原 archive_silent_test.go =====
// 清单上的东西一个都不在磁盘上：必须报错，不能生成一个"备份成功"的空包。
func TestCreateTarRefusesAllMissing(t *testing.T) {
	d := t.TempDir()
	dst := filepath.Join(d, "x.tar.gz")
	err := createTarGz(dst, []archiveEntry{
		{filepath.Join(d, "a"), "site/a"},
		{filepath.Join(d, "b"), "db/b.sql"},
	})
	if err == nil {
		t.Fatal("东西全不在却打出了包，用户会拿到一个空包还以为备份成了")
	}
	if !strings.Contains(err.Error(), "空") {
		t.Fatalf("要说清这包是空的：%v", err)
	}
	if _, e := os.Stat(dst); e == nil {
		t.Fatal("失败不该留下包文件")
	}
	if _, e := os.Stat(dst + ".part"); e == nil {
		t.Fatal("失败不该留下 .part 半截文件")
	}
}

// 一部分在、一部分本来就没有：照旧能出包（自选备份会点名一些可选路径）。
func TestCreateTarToleratesSomeMissing(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "wwwroot")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "index.php"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(d, "x.tar.gz")
	err := createTarGz(dst, []archiveEntry{
		{src, "site"},
		{filepath.Join(d, "nope.sql"), "db/nope.sql"},
	})
	if err != nil {
		t.Fatalf("缺一项不该整包作废：%v", err)
	}
	if fi, e := os.Stat(dst); e != nil || fi.Size() == 0 {
		t.Fatal("包没生成")
	}
}

// "读不了"不等于"没有"：路径中间是个普通文件（ENOTDIR）时必须报错，
// 不能当成不存在跳过——那样包里会少东西，页面还写着成功。
func TestAddToTarReportsUnreadable(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "plain")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// plain/inside 的父级是文件，Lstat 回 ENOTDIR，不是 IsNotExist
	dst := filepath.Join(d, "x.tar.gz")
	err := createTarGz(dst, []archiveEntry{{filepath.Join(f, "inside"), "bad"}})
	if err == nil {
		t.Fatal("读不了的条目被当成不存在跳过了，包里会少东西")
	}
	if !strings.Contains(err.Error(), "读不了") {
		t.Fatalf("要说清是读不了：%v", err)
	}
}

// 程序目录不在时，"把目录交给专用账号"必须报错，不能回成功。
func TestChownAppTreeRefusesMissingDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nope")
	if err := chownAppTree(dir, "sw_app_x"); err == nil {
		t.Fatal("目录不在却当成交好了，程序会写不了日志还说没事")
	} else if !strings.Contains(err.Error(), "不在了") {
		t.Fatalf("要说清目录不在：%v", err)
	}
}

// ===== 原 archive_test.go =====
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

// safeTarMode 只留 9 位权限，别的位一律抹掉——这条测试必须有区分力：
// 把实现改回 os.FileMode(m) 就该红。
func TestSafeTarModeKeepsOnlyPerm(t *testing.T) {
	if got := safeTarMode(0o40000000 | 0o755); got != 0o755 {
		t.Fatalf("setuid 位没抹掉：%v", got)
	}
	if got := safeTarMode(0o755); got != 0o755 {
		t.Fatalf("正常权限被动了：%v", got)
	}
	if got := safeTarMode(0o40000 | 0o700); got != 0o700 {
		t.Fatalf("目录位（040000）没抹掉：%v", got)
	}
}

// 行为约定：解包出来的文件不带 setuid。
// 这条**不是防线**——Linux 在写完内容时会自己清 setuid 位，所以把 safeTarMode 改回原样它也照样绿。
// 真正的防线是上面那条纯函数测试；留着这条是为了钉住"解出来的东西长什么样"。
func TestExtractTarGzMasksSetuid(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "evil.tar.gz")
	f, err := os.Create(pkg)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\necho hi\n")
	// 要写 Go 认的那一位（FileMode 的 ModeSetuid = 1<<23），不是 POSIX 习惯的 04755。
	hdr := &tar.Header{Name: "evil.sh", Mode: 0o40000000 | 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	f.Close()

	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := extractTarGz(pkg, out, false); err != nil {
		t.Fatalf("解包失败：%v", err)
	}
	fi, err := os.Stat(filepath.Join(out, "evil.sh"))
	if err != nil {
		t.Fatalf("文件没解出来：%v", err)
	}
	if fi.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("解出了 setuid 位：%v", fi.Mode())
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("权限该是 0755，实际 %v", fi.Mode().Perm())
	}
}
