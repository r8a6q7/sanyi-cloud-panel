package panel

import "testing"

func TestParseSSHDT(t *testing.T) {
	out := "port 22\npermitrootlogin yes\npasswordauthentication yes\nmaxauthtries 3\nlogingracetime 20\n"
	m := parseSSHDT(out)
	if m["port"] != "22" || m["permitrootlogin"] != "yes" || m["maxauthtries"] != "3" {
		t.Fatalf("解析不对：%#v", m)
	}
	if parseSSHDT("")["port"] != "" {
		t.Fatal("空输入不该凭空造值")
	}
}

// 数据库监听：只有 127.0.0.1 才算收口，0.0.0.0 和 * 都是对公网开门。
func TestListenState(t *testing.T) {
	local := `State Recv-Q Send-Q Local Address:Port Peer Address:Port
LISTEN 0      80     127.0.0.1:3306     0.0.0.0:*`
	open, wild := listenState(local, "3306")
	if !open || wild {
		t.Fatalf("只听本机，不该判成对外：open=%v wild=%v", open, wild)
	}

	wild0 := `State Recv-Q Send-Q Local Address:Port Peer Address:Port
LISTEN 0      80     0.0.0.0:3306     0.0.0.0:*`
	if open, wild := listenState(wild0, "3306"); !open || !wild {
		t.Fatalf("0.0.0.0 必须判成对外：open=%v wild=%v", open, wild)
	}

	star := `State Recv-Q Send-Q Local Address:Port Peer Address:Port
LISTEN 0      4096   *:3306     *:*`
	if open, wild := listenState(star, "3306"); !open || !wild {
		t.Fatalf("星号监听也必须判成对外：open=%v wild=%v", open, wild)
	}

	// 端口只出现前缀相同的情况不能误判（比如 33066）
	other := `State Recv-Q Send-Q Local Address:Port Peer Address:Port
LISTEN 0      80     0.0.0.0:33066     0.0.0.0:*`
	if open, _ := listenState(other, "3306"); open {
		t.Fatal("33066 被当成了 3306")
	}
}

// 踩过的坑：inactive 里也含 active，用包含判断会把没开的防火墙报成开着，
// 安全体检给假绿灯比不查还糟。
func TestSystemdIsActive(t *testing.T) {
	cases := map[string]bool{
		"active\n": true, "inactive": false, "failed": false,
		"activating": false, "unknown": false, "": false,
	}
	for in, want := range cases {
		if got := systemdIsActive(in); got != want {
			t.Fatalf("输入 %q 判成了 %v，应该是 %v", in, got, want)
		}
	}
}
