package panel

// 老站升级后日志不生效的回归测试。
// 起因：1.10.4 才给站点配置写 access_log/error_log，从那之前建的站
// 升上来配置还是旧的，日志页一直说"日志文件还没生成"，用户以为坏了。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 缺日志行的老配置要判成"该补"，已经有日志行的不能再动。
func TestConfMissingLog(t *testing.T) {
	t.Setenv("SANYI_SITE_LOG_DIR", t.TempDir())
	resetSiteLogState()
	defer resetSiteLogState()

	old := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    location ~ \\.php$ {\n        return 404;\n    }\n}\n")
	if !confMissingLog(old) {
		t.Fatal("缺日志行的老配置应该被判为要补")
	}
	fixed := []byte("# 三亿控云生成 - 站点 a.com\nserver {\n    access_log /www/wwwlogs/a.com.log;\n    error_log /www/wwwlogs/a.com.error.log warn;\n}\n")
	if confMissingLog(fixed) {
		t.Fatal("已经有日志行的配置不该再改")
	}
}

// 日志目录建不出来时别折腾：写进去也是空指令，每回启动都重发一遍配置没意义。
func TestConfMissingLogSkipsWhenDirUnusable(t *testing.T) {
	f := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(f, "logs"))
	resetSiteLogState()
	defer resetSiteLogState()

	if confMissingLog([]byte("# 三亿控云生成 - 站点 a\nserver {\n}\n")) {
		t.Fatal("日志目录不可用时不该动配置")
	}
}

// 走一遍真的补配置：停用的老站，配置里没日志行，补完本地文件必须长出日志行。
// 用停用站是为了不碰系统 nginx（不发布、不重载），跑测试的机器上未必装了 nginx。
func TestRepairSiteConfsAddsSiteLog(t *testing.T) {
	oldData, oldStore, oldDemo := DataDir, db, DemoMode
	defer func() { DataDir, db, DemoMode = oldData, oldStore, oldDemo }()

	base := t.TempDir()
	DataDir, DemoMode = base, false
	db = &Store{}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(base, "wwwlogs"))
	resetSiteLogState()
	defer resetSiteLogState()

	confDir := filepath.Join(base, "nginx")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{
		ID: 1, Name: "oldsite", Domain: "old.example.com",
		RootPath: filepath.Join(base, "www", "oldsite"),
		Port:     80, Status: 0,
	}}
	// 1.10.3 的模板：有 .php 拦截段、没有日志行
	oldConf := "# 三亿控云生成 - 站点 oldsite\nserver {\n    listen 80;\n" +
		"    server_name old.example.com www.old.example.com;\n" +
		"    root " + filepath.Join(base, "www", "oldsite") + ";\n" +
		"    index index.html;\n" +
		"    location ~ \\.php$ {\n        return 404;\n    }\n}\n"
	confFile := filepath.Join(confDir, "oldsite.conf")
	if err := os.WriteFile(confFile, []byte(oldConf), 0o644); err != nil {
		t.Fatal(err)
	}

	storeMu.Lock()
	fixed, failed := repairSiteConfsHeld()
	storeMu.Unlock()

	if fixed != 1 || failed != 0 {
		t.Fatalf("应该补 1 份且不失败，实际 fixed=%d failed=%d", fixed, failed)
	}
	// #nosec G304 -- 测试自己拼的临时路径
	raw, err := os.ReadFile(confFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "access_log") || !strings.Contains(string(raw), "error_log") {
		t.Fatalf("补完的配置里还是没有日志行:\n%s", raw)
	}
	if !strings.Contains(string(raw), "oldsite.log") {
		t.Fatalf("日志文件名没跟着站点名:\n%s", raw)
	}
}

// 手写的、不是面板生成的配置，一个字段都不许碰。
func TestRepairSiteConfsLeavesForeignConf(t *testing.T) {
	oldData, oldStore, oldDemo := DataDir, db, DemoMode
	defer func() { DataDir, db, DemoMode = oldData, oldStore, oldDemo }()

	base := t.TempDir()
	DataDir, DemoMode = base, false
	db = &Store{}
	t.Setenv("SANYI_SITE_LOG_DIR", filepath.Join(base, "wwwlogs"))
	resetSiteLogState()
	defer resetSiteLogState()

	confDir := filepath.Join(base, "nginx")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 2, Name: "manual", Port: 80, Status: 0}}
	manual := "# 我自己手写的，别动\nserver {\n    listen 80;\n    server_name manual.com;\n}\n"
	confFile := filepath.Join(confDir, "manual.conf")
	if err := os.WriteFile(confFile, []byte(manual), 0o644); err != nil {
		t.Fatal(err)
	}

	storeMu.Lock()
	fixed, _ := repairSiteConfsHeld()
	storeMu.Unlock()

	if fixed != 0 {
		t.Fatalf("手写配置不该被补，实际动了 %d 份", fixed)
	}
	// #nosec G304 -- 测试自己拼的临时路径
	raw, _ := os.ReadFile(confFile)
	if string(raw) != manual {
		t.Fatalf("手写配置被改动了:\n%s", raw)
	}
}
