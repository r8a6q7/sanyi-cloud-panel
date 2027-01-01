package panel

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 删计划任务时，系统里那个定时文件必须真删掉。
// 删不掉却当成功，用户以为停了，系统其实每分钟还在跑 —— 这是最不能出错的一类。

func TestRemoveCronReportsRealFailure(t *testing.T) {
	oldDir := cronDir
	oldDemo := DemoMode
	dir := t.TempDir()
	cronDir = dir
	DemoMode = false
	defer func() { cronDir = oldDir; DemoMode = oldDemo }()

	// 1) 文件本来就不存在：等同于已经删干净，不该报错
	if err := removeCron(999999); err != nil {
		t.Fatalf("文件不存在时应视为删干净，却报错：%v", err)
	}

	// 2) 文件在、但删不掉：必须把错误交出来
	target := filepath.Join(dir, "sanyi-cron-42")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { // 目录只读 → 删文件必然失败
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if os.Geteuid() == 0 {
		t.Skip("以 root 跑时目录权限拦不住删除，这种情况靠真机验证")
	}
	if err := removeCron(42); err == nil {
		t.Fatal("删不掉却回了成功，用户会以为任务已经停了")
	}
}

func TestCronDeleteKeepsRecordWhenFileRemovalFails(t *testing.T) {
	oldPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldPath }()

	oldDir := cronDir
	oldDemo := DemoMode
	dir := t.TempDir()
	cronDir = dir
	DemoMode = false
	defer func() { cronDir = oldDir; DemoMode = oldDemo }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	job := CronJob{ID: 777, Name: "会跑的命令", Timing: "* * * * *", Command: "echo hi", Status: 1}
	db.Crons = []CronJob{job}
	if err := os.WriteFile(filepath.Join(dir, "sanyi-cron-777"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if os.Geteuid() == 0 {
		t.Skip("以 root 跑时目录权限拦不住删除，这种情况靠真机验证")
	}

	r := httptest.NewRequest("DELETE", "/api/cron/777", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{Username: "admin", Role: RoleAdmin}))
	r.SetPathValue("id", "777")
	w := httptest.NewRecorder()
	apiCronDelete(w, r)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("返回不是 JSON：%s", w.Body.String())
	}

	stillThere := false
	for _, c := range db.Crons {
		if c.ID == 777 {
			stillThere = true
		}
	}
	if resp.Code == 0 {
		t.Fatalf("文件删不掉却回了成功：%s", w.Body.String())
	}
	if !stillThere {
		t.Fatal("报错了却已经把台账删了：用户看不到这条，系统里还在跑，成了幽灵任务")
	}
	if !strings.Contains(resp.Msg, "没删掉") {
		t.Fatalf("失败提示没说清后果，实际：%s", resp.Msg)
	}
}
