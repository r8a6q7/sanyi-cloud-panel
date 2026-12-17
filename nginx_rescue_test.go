package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 面板端口被自己的站点配置占住时，启动阶段要能自己把站点挪开。
// 真机上出过：面板 listen 失败直接退出，用户打开面板一片空白，界面上救不回来。
func TestRescuePanelPortMovesStation(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return p == Port }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		db.Users = []User{mkUser(1, "admin", RoleAdmin)}
		s := mkSite(10, 0, "p0ok")
		s.Port = Port // 台账被改脏成面板端口
		db.Sites = []Site{s}

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "p0ok.conf")
		dirty := "# 三亿控云生成 - 站点 p0ok\nserver {\n    listen " + itoa(Port) + ";\n    server_name _;\n}\n"
		if err := os.WriteFile(local, []byte(dirty), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		if db.Sites[0].Port == Port || db.Sites[0].Port == 0 {
			t.Fatalf("站点还占着面板端口：%d", db.Sites[0].Port)
		}
		raw, err := os.ReadFile(local)
		if err != nil {
			t.Fatalf("本地配置没了：%v", err)
		}
		if strings.Contains(string(raw), "listen "+itoa(Port)+";") {
			t.Fatalf("本地配置还写着面板端口：%s", string(raw))
		}
		if !portsContain(listenPortsOf(string(raw)), db.Sites[0].Port) {
			t.Fatalf("本地配置没改成新端口 %d：%s", db.Sites[0].Port, string(raw))
		}
	})
}

// 台账里根本没有的残留配置，占着面板端口就摘掉。
func TestRescuePanelPortDropsOrphan(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return p == Port }
		t.Cleanup(func() { portListeningFn = oldListen })

		oldHook := runRootHook
		runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
			return "", 0, nil
		}
		t.Cleanup(func() { runRootHook = oldHook })

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "gone.conf")
		dirty := "# 三亿控云生成 - 站点 gone\nserver {\n    listen " + itoa(Port) + ";\n}\n"
		if err := os.WriteFile(local, []byte(dirty), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		if _, err := os.Stat(local); err == nil {
			t.Fatal("台账里没有的站点配置还留着")
		}
	})
}

// 端口没被占时一律不动，免得每次启动都白改一遍配置。
func TestRescuePanelPortNoopWhenFree(t *testing.T) {
	withTestDB(t, func() {
		oldDir := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() { DataDir = oldDir })

		oldDemo := DemoMode
		DemoMode = false
		t.Cleanup(func() { DemoMode = oldDemo })

		oldListen := portListeningFn
		portListeningFn = func(p int) bool { return false }
		t.Cleanup(func() { portListeningFn = oldListen })

		s := mkSite(10, 0, "web1")
		s.Port = 80
		db.Sites = []Site{s}

		if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(nginxConfDir(), "web1.conf")
		good := "# 三亿控云生成 - 站点 web1\nserver {\n    listen 80;\n}\n"
		if err := os.WriteFile(local, []byte(good), 0o644); err != nil {
			t.Fatal(err)
		}

		rescuePanelPort()

		raw, _ := os.ReadFile(local)
		if string(raw) != good {
			t.Fatalf("端口没被占却改了配置：%s", string(raw))
		}
		if db.Sites[0].Port != 80 {
			t.Fatalf("台账被动了：%d", db.Sites[0].Port)
		}
	})
}
