package panel

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// "装过 WordPress"只认站点根下的 wp-config.php，不认台账里的库记录：
// 库建得比文件早，装到一半被打断时库在、文件不在，拿库记录当依据会把用户
// 锁在"已经装过"里，站还是空的，也没有入口能恢复。
func TestSiteHasWPConfig(t *testing.T) {
	dir := t.TempDir()
	if siteHasWPConfig(dir) {
		t.Error("空目录不该算装过 WordPress")
	}
	if siteHasWPConfig("") {
		t.Error("空路径不该算装过")
	}
	// 只有同名目录、没有文件：不算
	if err := os.MkdirAll(filepath.Join(dir, "wp-config.php"), 0o755); err != nil {
		t.Fatal(err)
	}
	if siteHasWPConfig(dir) {
		t.Error("wp-config.php 是个目录，不该算装过")
	}
	_ = os.Remove(filepath.Join(dir, "wp-config.php"))
	if err := os.WriteFile(filepath.Join(dir, "wp-config.php"), []byte("<?php"), 0o640); err != nil { // #nosec G306 -- 测试临时文件
		t.Fatal(err)
	}
	if !siteHasWPConfig(dir) {
		t.Error("有 wp-config.php 就算装过")
	}
}

// 删站时台账里还挂着这个站名的库，要么点名、要么别提——不能一声不响地留着。
func TestDbOrphanNote(t *testing.T) {
	if got := dbOrphanNote(nil); got != "" {
		t.Errorf("没有库就不该多说话，实际 %q", got)
	}
	got := dbOrphanNote([]string{"sanyi_isotmp"})
	if !strings.Contains(got, "sanyi_isotmp") {
		t.Errorf("要点出库名，实际 %q", got)
	}
	if !strings.Contains(got, "数据库") {
		t.Errorf("要告诉人去哪儿处理，实际 %q", got)
	}
	if !strings.Contains(dbOrphanNote([]string{"a", "b"}), "a、b") {
		t.Error("多个库要用顿号连起来")
	}
}

// 整棵树属主对不对，是"文件明明在、网页打不开"这类故障的根。
// 这里只验计数口径：全对是 0、混进一个就是 1。
func TestCountNotOwnedBy(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.txt", "sub/b.txt"} {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil { // #nosec G306 -- 测试临时文件
			t.Fatal(err)
		}
	}
	me, err := user.Current()
	if err != nil {
		t.Skip("拿不到当前用户，跳过")
	}
	uid, err := strconv.Atoi(me.Uid)
	if err != nil {
		t.Skip("当前用户编号读不出来，跳过")
	}
	missing, scanned, _ := countNotOwnedBy(dir, uid)
	if missing != 0 {
		t.Errorf("自己建的树不该有别人的文件，实际漏网 %d", missing)
	}
	if scanned < 3 { // 根 + 2 个文件
		t.Errorf("扫得太少，只看了 %d 个", scanned)
	}
	// 换成一个肯定不是当前用户的编号（uid+1），全都该算漏网
	missing2, _, _ := countNotOwnedBy(dir, uid+1)
	if missing2 != scanned {
		t.Errorf("换个编号应该全是别人的，实际 %d / %d", missing2, scanned)
	}
}
