package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
