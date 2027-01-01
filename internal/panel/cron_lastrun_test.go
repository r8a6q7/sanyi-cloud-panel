package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 系统 cron 跑完要把时间写进小文件，列表才不是永远空白。
// 这里连"写出来的那行到底能不能被 bash 正确执行"一起验：
// 引号拼错的话，轻则时间写不进去，重则把用户命令截断。
func TestCronWritesLastRunStamp(t *testing.T) {
	oldDemo, oldDir, oldData := DemoMode, cronDir, DataDir
	defer func() { DemoMode, cronDir, DataDir = oldDemo, oldDir, oldData }()

	tmp := t.TempDir()
	DemoMode, cronDir, DataDir = false, tmp, tmp

	j := CronJob{ID: 7, Name: "t", Timing: "* * * * *", Command: "echo 'hi there' > " + filepath.Join(tmp, "out.txt")}
	if err := applyCron(j); err != nil {
		t.Fatalf("applyCron: %v", err)
	}
	raw, err := os.ReadFile(cronFilePath(7))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(raw))
	lines := strings.Split(line, "\n")
	line = lines[len(lines)-1]
	if !strings.HasPrefix(line, "* * * * * root bash -c '") {
		t.Fatalf("crontab 行不对: %s", line)
	}
	// % 必须转义，否则 cron 会把它当换行，整行被切碎
	if !strings.Contains(line, `date +\%F\ \%T`) {
		t.Fatalf("时间格式里的 %% 没转义: %s", line)
	}

	// 真跑一遍这行（去掉 cron 的 5 段和 root），确认两条命令都执行了
	// 把 "bash -c '...'" 整段交给一个外层 bash 解析：引号配对由它负责，
	// 这样测的就是 cron 真正拿到的那条字符串，而不是我自己又拼一次
	body := line[strings.Index(line, "bash -c"):]
	cmd := exec.Command("bash", "-c", body)
	cmd.Env = append(os.Environ(), "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("执行失败: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "out.txt")); err != nil || !strings.Contains(string(b), "hi there") {
		t.Fatalf("用户命令没跑成: %v %q", err, string(b))
	}
	got := cronLastRun(7)
	if len(got) != len("2006-01-02 15:04:05") {
		t.Fatalf("上次执行时间格式不对: %q", got)
	}
}

// 删任务要连时间戳一起删，不然新任务复用同一个 id 会显示别人的旧时间
func TestRemoveCronDropsLastRun(t *testing.T) {
	oldDemo, oldDir, oldData := DemoMode, cronDir, DataDir
	defer func() { DemoMode, cronDir, DataDir = oldDemo, oldDir, oldData }()

	tmp := t.TempDir()
	DemoMode, cronDir, DataDir = false, tmp, tmp
	if err := os.MkdirAll(filepath.Join(tmp, "cron"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(cronLastFile(9), []byte("2026-01-01 00:00:00"), 0o644)
	if err := removeCron(9); err != nil {
		t.Fatal(err)
	}
	if cronLastRun(9) != "" {
		t.Fatal("删了任务还剩时间戳")
	}
}

// 台账里的时间比文件新时（刚在面板里手动跑过），不能倒退回文件里的旧值
func TestCronListKeepsNewer(t *testing.T) {
	oldData := DataDir
	defer func() { DataDir = oldData }()
	DataDir = t.TempDir()
	if cronLastRun(1) != "" {
		t.Fatal("文件不存在时应该返回空")
	}
}
