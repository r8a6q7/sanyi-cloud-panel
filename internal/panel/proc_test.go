package panel

import "testing"

// 真机 ps 的输出长这样：列右对齐，行首一堆空格。按"第一个空格"切会把进程名切没。
func TestParseProcessesKeepsName(t *testing.T) {
	out := `    PID USER     %CPU %MEM COMMAND
   1335 root      0.8  1.3 nginx
   1432 root      0.5  3.4 mysqld
   9911 www       0.1  0.8 php-fpm
`
	ps := parseProcesses(out, 30)
	if len(ps) != 3 {
		t.Fatalf("应该解析出 3 行，实际 %d", len(ps))
	}
	want := []string{"nginx", "mysqld", "php-fpm"}
	for i, p := range ps {
		if p["name"] != want[i] {
			t.Fatalf("第 %d 行进程名是 %q，应该是 %q", i+1, p["name"], want[i])
		}
		if p["pid"] == "" || p["user"] == "" {
			t.Fatalf("第 %d 行 pid/用户没解出来：%v", i+1, p)
		}
	}
}

// 名字里带空格的（comm 被截断时可能出现）也要拼回去，不能只剩前半截。
func TestParseProcessesJoinsSpacedName(t *testing.T) {
	out := `    PID USER     %CPU %MEM COMMAND
   2001 root      0.2  0.1 kworker/0:1
`
	ps := parseProcesses(out, 5)
	if len(ps) != 1 || ps[0]["name"] != "kworker/0:1" {
		t.Fatalf("名字被切坏了：%v", ps)
	}
}
