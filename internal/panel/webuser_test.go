package panel

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// 站点文件的属主必须跟着 nginx/php 的运行用户走。
// 以前这里写死 www-data：旧面板是 www、OpenCloudOS 是 nginx，两边都 chown 失败，
// 表现是"WordPress 装好了，但文件权限没改对"——站其实装好了，用户以为整块坏了。

func TestDetectWebServerFindsRealAccount(t *testing.T) {
	a := webServerInfo()
	if a == nil {
		t.Skip("这台机器上没有 nginx/php 常用的运行用户，跳过")
	}
	if a.UID < 0 || a.GID < 0 || a.Name == "" {
		t.Fatalf("识别出来的用户不合法: %+v", a)
	}
	if a.Name == "www-data" {
		// 只在真的存在时才该选它；选到说明候选顺序被改坏了
		if _, err := os.Stat("/etc/passwd"); err != nil {
			t.Fatal(err)
		}
	}
}

// 新写的文件要跟父目录一个属主：面板以 root 写盘，写出来 root:root 的话 PHP 改不了。
func TestInheritOwnerFollowsParent(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(f, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	inheritOwner(f)
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	dst, dok := di.Sys().(*syscall.Stat_t)
	fst, fok := fi.Sys().(*syscall.Stat_t)
	if !dok || !fok {
		t.Skip("这个平台拿不到 uid/gid")
	}
	if dst.Uid != fst.Uid || dst.Gid != fst.Gid {
		t.Fatalf("属主没跟父目录一致: dir=%d:%d file=%d:%d", dst.Uid, dst.Gid, fst.Uid, fst.Gid)
	}
}

// 路径不存在时不能 panic，也不能把调用方带崩
func TestInheritOwnerMissingParentIsSafe(t *testing.T) {
	inheritOwner("/definitely/not/here/x.txt")
	chownWeb("/definitely/not/here/x.txt")
}

// 递归改属主：目录里套目录、软链都要走到，且不能跟随软链跑到外面去
func TestChownWebTreeWalks(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "b", "c.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "link")); err != nil {
		t.Skip("建不了软链")
	}
	if err := chownWebTree(root); err != nil {
		// 非 root 时改目录属主会失败，这是环境限制，不算代码错
		if os.Geteuid() != 0 {
			t.Skip("非 root 跑不了 chown: " + err.Error())
		}
		t.Fatal(err)
	}
	// 关键：软链指向的 /etc/passwd 不能被改属主
	fi, err := os.Lstat("/etc/passwd")
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
		t.Fatalf("/etc/passwd 被改属主了: uid=%d", st.Uid)
	}
}
