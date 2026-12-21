package main

// 「停用野站配置」：改名、nginx -t、reload 全在全局锁外面，写锁只包记日志那一下。
//
// 以前这条整段占着全局写锁：一个重装过的机器上可能躺着十几份残留配置，
// 每份都要 sudo mv 一次，再 nginx -t、再 reload。这期间建站、改站、备份全在排队，
// 用户看到的是"点了个停用旧配置，整个面板卡住"。
//
// 这条测试走真 storeGuard，钉三件事：
//   1. 改文件那段，外面没有全局锁（别人能进）；
//   2. 只动孤儿，台账里对得上的站和 default 兜底站一个都不能碰；
//   3. 干完要留一条操作日志，而且真落了盘（以前这条压根不记）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeConf 在临时 nginx 目录里放一份配置。
func writeConf(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("server { listen 80; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOrphansDisableRunsOffGlobalLock(t *testing.T) {
	testSite(t)

	oldDir := systemNginxConfDir
	systemNginxConfDir = t.TempDir()
	t.Cleanup(func() { systemNginxConfDir = oldDir })

	// 三份配置：孤儿（台账里没有）、留着的（台账里有）、default（面板兜底站）
	gone := writeConf(t, systemNginxConfDir, "sanyi-gone.conf")
	keep := writeConf(t, systemNginxConfDir, "sanyi-keep.conf")
	def := writeConf(t, systemNginxConfDir, "sanyi-default.conf")
	db.Sites = append(db.Sites, Site{ID: 1, Name: "keep", Domain: "keep.example.com", Port: 80})

	var lockFreeDuringMv bool
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		switch bin {
		case "mv":
			// 这一下就是以前整段占锁的地方：外面必须没锁
			if storeMu.TryLock() {
				storeMu.Unlock()
				lockFreeDuringMv = true
			} else {
				t.Errorf("改名的时候外面还拿着全局锁，全站又会排队")
			}
			if len(args) != 2 {
				return "", 1, fmt.Errorf("mv 参数不对")
			}
			return "", 0, os.Rename(args[0], args[1])
		}
		// nginx -t / systemctl reload / nginx -s reload 一律当成功
		return "nginx: configuration file /etc/nginx/nginx.conf test is successful", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	h := storeGuard(http.HandlerFunc(apiSiteOrphansDisable))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("POST", "/api/sites/orphans/disable", ""))

	var resp struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是合法 JSON：%s", w.Body.String())
	}
	if resp.Code != 0 || resp.Data["moved"] != float64(1) {
		t.Fatalf("该停用 1 个孤儿配置：%s", w.Body.String())
	}
	if !lockFreeDuringMv {
		t.Fatal("改名那段没在锁外跑，说明豁免没生效")
	}

	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatalf("孤儿配置应该改名了，结果还在：%s", gone)
	}
	offs, _ := filepath.Glob(gone + ".off-*")
	if len(offs) != 1 {
		t.Fatalf("应该留一份 .off-时间戳 的文件（不删，随时改回来），实际 %v", offs)
	}
	for _, p := range []string{keep, def} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("不该动它：%s 被改名了", p)
		}
	}

	// 台账里要留一条操作日志，而且要真落了盘（面板重启后还看得到）
	found := false
	for _, op := range db.Ops {
		if op.Action == "停用野站配置" {
			found = true
			if !strings.Contains(op.Detail, "sanyi-gone.conf") {
				t.Fatalf("日志里该写清停用了哪个文件：%s", op.Detail)
			}
		}
	}
	if !found {
		t.Fatal("停用完了没记操作日志，事后翻记录什么都看不到")
	}
	saved, err := os.ReadFile(DBPath)
	if err != nil || !strings.Contains(string(saved), "停用野站配置") {
		t.Fatalf("操作日志没落盘（重启就丢）：err=%v", err)
	}
}

// nginx -t 不通过时必须原样退回，并且不能留下"停用成功"的日志。
func TestOrphansDisableRollsBackWhenNginxFails(t *testing.T) {
	testSite(t)

	oldDir := systemNginxConfDir
	systemNginxConfDir = t.TempDir()
	t.Cleanup(func() { systemNginxConfDir = oldDir })

	gone := writeConf(t, systemNginxConfDir, "sanyi-gone.conf")

	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		switch bin {
		case "mv":
			if len(args) != 2 {
				return "", 1, fmt.Errorf("mv 参数不对")
			}
			return "", 0, os.Rename(args[0], args[1])
		}
		return "nginx: [emerg] duplicate default server", 1, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	h := storeGuard(http.HandlerFunc(apiSiteOrphansDisable))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("POST", "/api/sites/orphans/disable", ""))

	if !strings.Contains(w.Body.String(), "已经改回原样") {
		t.Fatalf("nginx 校验不过该退回去并说清楚：%s", w.Body.String())
	}
	if _, err := os.Stat(gone); err != nil {
		t.Fatalf("校验不过时配置必须改回原名：%s 没回来", gone)
	}
	for _, op := range db.Ops {
		if op.Action == "停用野站配置" {
			t.Fatal("没停用成功却记了成功日志")
		}
	}
}

// 扫清单到改名之间是锁外的：这期间别人建了同名站，不能再把人家配置停掉。
func TestOrphansDisableSkipsSiteCreatedMeanwhile(t *testing.T) {
	testSite(t)

	oldDir := systemNginxConfDir
	systemNginxConfDir = t.TempDir()
	t.Cleanup(func() { systemNginxConfDir = oldDir })

	first := writeConf(t, systemNginxConfDir, "sanyi-aaa.conf")
	second := writeConf(t, systemNginxConfDir, "sanyi-bbb.conf")

	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		if bin == "mv" {
			// 挪第一份的时候，模拟"别处刚建了一个叫 bbb 的站"
			if len(args) == 2 && strings.HasSuffix(args[0], "sanyi-aaa.conf") {
				storeMu.Lock()
				db.Sites = append(db.Sites, Site{ID: 9, Name: "bbb", Port: 80})
				storeMu.Unlock()
			}
			if len(args) != 2 {
				return "", 1, fmt.Errorf("mv 参数不对")
			}
			return "", 0, os.Rename(args[0], args[1])
		}
		return "test is successful", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	h := storeGuard(http.HandlerFunc(apiSiteOrphansDisable))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, testReq("POST", "/api/sites/orphans/disable", ""))

	if !strings.Contains(w.Body.String(), `"moved":1`) {
		t.Fatalf("只该停用 aaa 这一份：%s", w.Body.String())
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal("bbb 这时候已经有站点了，它的配置不能动")
	}
	offs, _ := filepath.Glob(first + ".off-*")
	if len(offs) != 1 {
		t.Fatalf("aaa 应该照常停用：%v", offs)
	}
}
