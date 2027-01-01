package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 改站发布失败时，系统里那站原先的配置必须放回去。
// 以前是一删了之：内存里的 nginx 还跑着老配置，看着一切正常，
// 但下一次任何重载一到，这个站就从系统配置里消失了，面板上还写着"运行中"。
func TestPublishKeepsOldSystemConfOnFail(t *testing.T) {
	withTestDB(t, func() {
		target := systemNginxConf("keep")
		prev := target + ".sanyi-prev"

		oldHook := runRootHook
		t.Cleanup(func() { runRootHook = oldHook })

		var ops []string
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			ops = append(ops, bin+" "+strings.Join(args, " "))
			if bin == "nginx" && len(args) == 1 && args[0] == "-t" {
				return "nginx: [emerg] duplicate default server for 0.0.0.0:80", 1, nil
			}
			return "", 0, nil
		}

		local := filepath.Join(t.TempDir(), "keep.conf")
		if err := os.WriteFile(local, []byte("server { listen 80; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := publishNginx("keep", local); err == nil {
			t.Fatal("nginx -t 没过却当成功返回了")
		}
		putBack := false
		for _, o := range ops {
			if strings.HasPrefix(o, "mv -f "+prev+" "+target) {
				putBack = true
			}
			if o == "rm -f "+target {
				t.Fatalf("老配置被直接删了，没有放回去：%v", ops)
			}
		}
		if !putBack {
			t.Fatalf("老配置没放回原位：%v", ops)
		}
	})
}

// 新建站（系统里本来没有这份配置）发布失败时，把新写的删干净，别留半个。
func TestPublishRemovesFreshConfOnFail(t *testing.T) {
	withTestDB(t, func() {
		target := systemNginxConf("fresh")

		oldHook := runRootHook
		t.Cleanup(func() { runRootHook = oldHook })

		var ops []string
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			ops = append(ops, bin+" "+strings.Join(args, " "))
			// 系统里没有这份：cp -p target prev 失败
			if bin == "cp" && len(args) == 3 && args[0] == "-p" {
				return "", 1, nil
			}
			if bin == "nginx" {
				return "nginx: [emerg] unknown directive \"abc\"", 1, nil
			}
			return "", 0, nil
		}

		local := filepath.Join(t.TempDir(), "fresh.conf")
		if err := os.WriteFile(local, []byte("server { listen 80; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := publishNginx("fresh", local); err == nil {
			t.Fatal("nginx -t 没过却当成功返回了")
		}
		removed := false
		for _, o := range ops {
			if o == "rm -f "+target {
				removed = true
			}
		}
		if !removed {
			t.Fatalf("新写的坏配置没删掉：%v", ops)
		}
	})
}
