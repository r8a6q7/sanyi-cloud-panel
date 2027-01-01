package panel

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// 站点根目录必须是一道“物理门”，不是一句“我记得要检查”：
// 下面这些写法一个都不能成，成了就是 root 身份读写任意文件。

func withTempSite(t *testing.T) string {
	t.Helper()
	old := NginxWebRoot
	dir := t.TempDir()
	NginxWebRoot = dir
	t.Cleanup(func() { NginxWebRoot = old })
	if err := os.MkdirAll(filepath.Join(dir, "site1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site1", "index.php"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSiteFSRejectsTraversal(t *testing.T) {
	dir := withTempSite(t)
	// 站点外的“机密文件”
	secret := filepath.Join(filepath.Dir(dir), "secret-outside.txt")
	if err := os.WriteFile(secret, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(secret) })

	cases := []string{
		filepath.Join(dir, "..", "secret-outside.txt"),
		filepath.Join(dir, "site1", "..", "..", "secret-outside.txt"),
		filepath.Join(dir, "site1", "..", "..", "..", "etc", "passwd"),
		"/etc/passwd",
		filepath.Join(dir, "..", "..", "root", ".ssh", "id_rsa"),
	}
	for _, p := range cases {
		if b, err := siteReadFile(p); err == nil {
			t.Fatalf("越界读取竟然成功：%s -> %q", p, string(b))
		}
		if err := siteWriteFile(p, []byte("pwned"), 0o644); err == nil {
			t.Fatalf("越界写入竟然成功：%s", p)
		}
	}
}

func TestSiteFSRejectsSymlinkEscape(t *testing.T) {
	dir := withTempSite(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "flag.txt"), []byte("OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 站点里放一个指向外面的软链（最经典的绕过手法）
	link := filepath.Join(dir, "site1", "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("文件系统不支持软链，跳过")
	}

	if b, err := siteReadFile(filepath.Join(link, "flag.txt")); err == nil {
		t.Fatalf("软链逃逸竟然读到了：%q", string(b))
	}
	if err := siteWriteFile(filepath.Join(link, "new.txt"), []byte("x"), 0o644); err == nil {
		t.Fatalf("软链逃逸竟然写进去了")
	}
}

func TestSiteFSAllowsInnerSymlink(t *testing.T) {
	dir := withTempSite(t)
	// 站内正常软链（如 current -> releases/v3）必须照常能用，不能一刀切
	releases := filepath.Join(dir, "site1", "releases", "v3")
	if err := os.MkdirAll(releases, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(releases, "index.html"), []byte("v3"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 相对软链：os.Root 原生支持
	curRel := filepath.Join(dir, "site1", "current-rel")
	if err := os.Symlink(filepath.Join("releases", "v3"), curRel); err != nil {
		t.Skip("文件系统不支持软链，跳过")
	}
	if b, err := siteReadFile(filepath.Join(curRel, "index.html")); err != nil || string(b) != "v3" {
		t.Fatalf("站内相对软链被误伤：%v %q", err, string(b))
	}

	// 绝对软链：os.Root 不支持，但站点里 ln -s /www/wwwroot/x/current 很常见，
	// 走真实路径复核的兼容分支，必须照常能读
	curAbs := filepath.Join(dir, "site1", "current")
	if err := os.Symlink(releases, curAbs); err != nil {
		t.Skip("文件系统不支持软链，跳过")
	}
	if b, err := siteReadFile(filepath.Join(curAbs, "index.html")); err != nil || string(b) != "v3" {
		t.Fatalf("站内绝对软链兼容失败：%v %q", err, string(b))
	}
}

// 绝对软链指向站外，兼容分支也必须拒绝——这是最容易写漏的一条。
func TestSiteFSAbsoluteSymlinkOutsideStillBlocked(t *testing.T) {
	dir := withTempSite(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "passwd"), []byte("ROOT"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "site1", "here")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("文件系统不支持软链，跳过")
	}
	if b, err := siteReadFile(filepath.Join(link, "passwd")); err == nil {
		t.Fatalf("绝对软链逃逸竟然读到了：%q", string(b))
	}
	if err := siteWriteFile(filepath.Join(link, "evil.txt"), []byte("x"), 0o644); err == nil {
		t.Fatalf("绝对软链逃逸竟然写进去了")
	}
	if _, err := os.Stat(filepath.Join(outside, "evil.txt")); err == nil {
		t.Fatalf("站外真被写入了文件")
	}
}

func TestSiteFSPrefixTrap(t *testing.T) {
	dir := withTempSite(t)
	// /www/wwwroot2 这种“前缀相同”的目录不能冒充 /www/wwwroot
	sibling := dir + "2"
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Skip("无法创建同级目录")
	}
	t.Cleanup(func() { os.RemoveAll(sibling) })
	if err := os.WriteFile(filepath.Join(sibling, "x.txt"), []byte("NEIGHBOR"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := siteReadFile(filepath.Join(sibling, "x.txt")); err == nil {
		t.Fatalf("读到了隔壁目录：%q", string(b))
	}
}

func TestSiteFSRoundTrip(t *testing.T) {
	dir := withTempSite(t)
	// 站内正常读写必须不受影响
	p := filepath.Join(dir, "site1", "a.txt")
	if err := siteWriteFileAtomic(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := siteReadFile(p)
	if err != nil || string(b) != "hello" {
		t.Fatalf("正常读写失败：%v %q", err, string(b))
	}
	// 原子写不应留下临时文件
	entries, _ := os.ReadDir(filepath.Join(dir, "site1"))
	for _, e := range entries {
		if len(e.Name()) >= 10 && e.Name()[:10] == ".sanyi-tmp" {
			t.Fatalf("临时文件没清干净：%s", e.Name())
		}
	}
	// 建目录、改名
	if err := siteMkdirAll(filepath.Join(dir, "site1", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := siteRename(p, filepath.Join(dir, "site1", "sub", "b.txt")); err != nil {
		t.Fatal(err)
	}
	if b, err := siteReadFile(filepath.Join(dir, "site1", "sub", "b.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("改名后读不到：%v", err)
	}
}

// 建目录时"接管父层属主"只能用在这次真建出来的层上。
// 以前无条件对目标目录 inheritOwner，目标目录早就存在时也会被刷成父目录的属主：
// 站点根的爹 /www/wwwroot 是 root，于是解压到已有站点、往已有文件夹传文件，
// 站点根就被刷成 root:root，PHP 写不进自己的根目录。下面几条盯住这个。
func TestMissingChainSkipsExisting(t *testing.T) {
	dir := t.TempDir()
	got := missingChain(dir)
	if len(got) != 0 {
		t.Fatalf("已存在的目录不该算新建，实际返回 %v", got)
	}
}

func TestMissingChainListsNewLayersShallowFirst(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "a", "b", "c")
	got := missingChain(deep)
	want := []string{
		filepath.Join(dir, "a"),
		filepath.Join(dir, "a", "b"),
		filepath.Join(dir, "a", "b", "c"),
	}
	if len(got) != len(want) {
		t.Fatalf("层数不对，想要 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 层不对，想要 %v，实际 %v", i, want, got)
		}
	}
}

func TestMissingChainStopsAtFirstExisting(t *testing.T) {
	dir := t.TempDir()
	existed := filepath.Join(dir, "keep")
	if err := os.MkdirAll(existed, 0o755); err != nil {
		t.Fatal(err)
	}
	got := missingChain(filepath.Join(existed, "x", "y"))
	want := []string{filepath.Join(existed, "x"), filepath.Join(existed, "x", "y")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("想要 %v，实际 %v", want, got)
	}
}

// 要 root 才跑：把子目录的属主挪到别人名下，再 siteMkdirAll 一次，
// 属主必须原样不动（这条在普通用户下没法验，直接跳过）。
func TestSiteMkdirAllKeepsExistingDirOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("要 root 才能改属主，普通用户跳过")
	}
	dir := withTempSite(t)
	sub := filepath.Join(dir, "site1", "upload")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(sub, 1234, 1234); err != nil {
		t.Skipf("这台机器改不了属主：%v", err)
	}
	if err := siteMkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(sub)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("拿不到 stat 结构")
	}
	if st.Uid != 1234 || st.Gid != 1234 {
		t.Fatalf("已存在的文件夹属主被改掉了：%d:%d", st.Uid, st.Gid)
	}
}
