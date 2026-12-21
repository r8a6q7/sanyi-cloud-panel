package main

// 「停用野站配置」是改系统文件的活：mv 掉 /etc/nginx/conf.d 里的配置，再重载系统 nginx。
// 它以前压根不受「系统操作保护」管——面板设成「只看不动」，这条照样能改名；
// 设成「改前确认」，它连问都不问一句。跟装软件、改防火墙、点升级不是一个待遇。
//
// 这三条测试钉住三档：
//   只看不动 → 直接挡住，一个文件都不许动；
//   改前确认 → 第一次回 code=2 让前端问一句，也不许动；
//   带上确认头再来 → 才真动手，而且日志里要留"谁确认了"。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// orphansGuardSetup 造一份孤儿配置 + 一个只数 mv 次数的 runRoot 替身。
func orphansGuardSetup(t *testing.T, mode string) (conf string, mvCount *int32) {
	t.Helper()
	testSite(t)

	oldDir := systemNginxConfDir
	systemNginxConfDir = t.TempDir()
	t.Cleanup(func() { systemNginxConfDir = oldDir })

	conf = writeConf(t, systemNginxConfDir, "sanyi-leftover.conf")
	db.Settings[sysGuardKey] = mode

	var n int32
	mvCount = &n
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		switch bin {
		case "mv":
			atomic.AddInt32(mvCount, 1)
			if len(args) != 2 {
				return "", 1, fmt.Errorf("mv 参数不对")
			}
			return "", 0, os.Rename(args[0], args[1])
		}
		return "nginx: configuration file test is successful", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })
	return conf, mvCount
}

func orphansGuardCall(t *testing.T, confirm bool) (code int, body string) {
	t.Helper()
	req := testReq("POST", "/api/sites/orphans/disable", "{}")
	req.Header.Set("Content-Type", "application/json")
	if confirm {
		req.Header.Set(sysGuardHdr, "1")
	}
	w := httptest.NewRecorder()
	storeGuard(http.HandlerFunc(apiSiteOrphansDisable)).ServeHTTP(w, req)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是合法 JSON：%s", w.Body.String())
	}
	return resp.Code, resp.Msg
}

// 只看不动：直接挡住，配置文件原样，一次 mv 都不许发生。
func TestOrphansDisableBlockedWhenReadonly(t *testing.T) {
	conf, mvCount := orphansGuardSetup(t, sysGuardReadonly)

	code, msg := orphansGuardCall(t, false)
	if code != 1 {
		t.Fatalf("只看不动档位该挡住（code=1），实际 code=%d：%s", code, msg)
	}
	if !strings.Contains(msg, "只看不动") {
		t.Fatalf("得说清是被哪一档挡的：%s", msg)
	}
	if atomic.LoadInt32(mvCount) != 0 {
		t.Fatalf("被挡住了还改了 %d 次文件", atomic.LoadInt32(mvCount))
	}
	if _, err := os.Stat(conf); err != nil {
		t.Fatal("被挡住了配置却被改名了")
	}
	for _, op := range db.Ops {
		if op.Action == "停用野站配置" {
			t.Fatal("没动手却记了停用日志")
		}
	}
}

// 改前确认：第一次回 code=2 让前端弹窗，配置文件同样不动。
func TestOrphansDisableAsksFirstInConfirmMode(t *testing.T) {
	conf, mvCount := orphansGuardSetup(t, sysGuardConfirm)

	code, msg := orphansGuardCall(t, false)
	if code != 2 {
		t.Fatalf("改前确认档位第一次该回 code=2，实际 code=%d：%s", code, msg)
	}
	// 确认框里要能看见具体哪个文件，而不是一句"要点一下吗"
	if !strings.Contains(msg, "sanyi-leftover.conf") {
		t.Fatalf("确认提示里得点名要停用哪个配置：%s", msg)
	}
	if atomic.LoadInt32(mvCount) != 0 {
		t.Fatalf("还没确认就改了 %d 次文件", atomic.LoadInt32(mvCount))
	}
	if _, err := os.Stat(conf); err != nil {
		t.Fatal("还没确认就把配置改名了")
	}
}

// 带确认头再来：这次才动手，日志要有两条——"确认系统改动"和"停用野站配置"。
func TestOrphansDisableRunsAfterConfirm(t *testing.T) {
	conf, mvCount := orphansGuardSetup(t, sysGuardConfirm)

	code, msg := orphansGuardCall(t, true)
	if code != 0 {
		t.Fatalf("确认之后该干活，实际 code=%d：%s", code, msg)
	}
	if atomic.LoadInt32(mvCount) != 1 {
		t.Fatalf("确认之后该改名 1 次，实际 %d", atomic.LoadInt32(mvCount))
	}
	offs, _ := filepath.Glob(conf + ".off-*")
	if len(offs) != 1 {
		t.Fatalf("应该留一份 .off-时间戳 的文件，实际 %v", offs)
	}

	var confirmed, disabled bool
	for _, op := range db.Ops {
		switch op.Action {
		case "确认系统改动":
			confirmed = true
		case "停用野站配置":
			disabled = true
		}
	}
	if !confirmed {
		t.Fatal("改前确认档位里点了头，没记「确认系统改动」这条痕")
	}
	if !disabled {
		t.Fatal("停用完了没记操作日志")
	}
	saved, err := os.ReadFile(DBPath)
	if err != nil || !strings.Contains(string(saved), "停用野站配置") {
		t.Fatalf("操作日志没落盘：err=%v", err)
	}
}
