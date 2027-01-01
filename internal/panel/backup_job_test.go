package panel

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 备份改成后台任务后，最要紧的一条承诺是：备份在跑的时候，面板别的页面不能跟着卡。
// 这几个测试就是拿这条承诺开刀的。

func TestBackupJobStateMachine(t *testing.T) {
	old := backupJob
	backupJob = &backupJobState{}
	defer func() { backupJob = old }()

	if !backupJob.begin() {
		t.Fatal("第一次应该能开始")
	}
	if backupJob.begin() {
		t.Fatal("已经在跑了，第二次必须拒绝——不能同时跑两个备份")
	}
	backupJob.setStage("打包中")
	s := backupJob.snapshot()
	if !s["running"].(bool) || s["stage"] != "打包中" {
		t.Fatalf("进度不对：%v", s)
	}

	backupJob.failWith("磁盘满了")
	s = backupJob.snapshot()
	if s["running"].(bool) {
		t.Fatal("失败后必须变回不在跑")
	}
	if s["fail"] != "磁盘满了" {
		t.Fatalf("失败原因没记下来：%v", s["fail"])
	}
	if !backupJob.begin() {
		t.Fatal("失败之后必须能重新开始")
	}

	backupJob.succeed(7, "备份完成")
	s = backupJob.snapshot()
	if s["running"].(bool) || s["last_id"].(int) != 7 {
		t.Fatalf("成功状态不对：%v", s)
	}
}

func TestHeavyGateExclusive(t *testing.T) {
	releaseHeavy()
	defer releaseHeavy()

	if msg := beginHeavy(); msg != "" {
		t.Fatalf("空着的时候应该能占：%s", msg)
	}
	if msg := beginHeavy(); msg == "" {
		t.Fatal("已经占着的时候必须拒绝，不能放第二个大活进来")
	}
	releaseHeavy()
	if msg := beginHeavy(); msg != "" {
		t.Fatalf("放掉之后应该能再占：%s", msg)
	}
}

// TestBackupRunsOutsideStoreLock 是本轮改造的核心验收：
// 备份正打包一个大文件时，普通请求必须秒回，而不是等备份跑完。
func TestBackupRunsOutsideStoreLock(t *testing.T) {
	withBackupsDir(t)

	web := t.TempDir()
	oldWeb := NginxWebRoot
	NginxWebRoot = web
	defer func() { NginxWebRoot = oldWeb }()

	bigDir := filepath.Join(web, "bigsite")
	if err := os.MkdirAll(bigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 必须写随机数据，不能写稀疏文件：全零的文件 gzip 一秒就压完了，
	// 测试会假伪装成"通过"，其实根本没撑出窗口。
	f, err := os.Create(filepath.Join(bigDir, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, rand.Reader, 60<<20); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	db.Sites = append(db.Sites, Site{ID: 1, Name: "bigsite", Domain: "big.example.com", RootPath: bigDir, Status: 1})
	db.Seq["sites"] = 1

	releaseHeavy()
	oldJob := backupJob
	backupJob = &backupJobState{}
	defer func() { backupJob = oldJob; releaseHeavy() }()

	if !backupJob.begin() {
		t.Fatal("起不来")
	}
	go runBackupJob(map[string]any{"all": "1"}, "", "admin")

	// 等它真进到打包阶段
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := backupJob.snapshot(); s["running"].(bool) && s["stage"] != "准备中" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !backupJob.snapshot()["running"].(bool) {
		t.Skip("这台机器太快，备份已经跑完了，测不出窗口")
	}

	// 最硬的证据在这里：备份正在跑的时候，全局写锁必须是空的。
	// 改造前它从头到尾攥着 storeMu，这里 TryLock 一定失败；
	// 改造后慢活全在锁外，锁应该随手就能拿到。
	if !storeMu.TryLock() {
		t.Fatal("备份正在跑，全局写锁却拿不到——说明慢活还在锁里")
	}
	storeMu.Unlock()

	// 端到端再看一眼：这时候发一个普通请求，必须秒回。
	// 改造前这里会一直等到备份结束（压缩几十兆随机数据要好几秒），改造后必须毫秒级返回。
	h := storeGuard(http.HandlerFunc(apiBackupList))
	start := time.Now()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminReq("GET", "/api/backups"))
	cost := time.Since(start)
	if !backupJob.snapshot()["running"].(bool) {
		t.Fatal("请求回来的时候备份已经跑完了，这个测试没量到该量的东西（是不是文件造得太小）")
	}
	if cost > 800*time.Millisecond {
		t.Fatalf("备份在跑的时候，普通请求花了 %v，说明还被锁着", cost)
	}

	// 备份还没完的时候，恢复必须被挡住，免得两边同时动文件
	if msg := beginHeavy(); msg == "" {
		t.Fatal("备份正在跑，恢复不该被放行")
	}

	// 等备份跑完，确认台账真记了一条、包真落盘
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && backupJob.snapshot()["running"].(bool) {
		time.Sleep(50 * time.Millisecond)
	}
	s := backupJob.snapshot()
	if s["running"].(bool) {
		t.Fatal("备份超时没跑完")
	}
	if s["fail"] != "" {
		t.Fatalf("备份失败了：%v", s["fail"])
	}
	if len(db.Backups) != 1 {
		t.Fatalf("台账里应该有 1 条备份记录，实际 %d", len(db.Backups))
	}
	fp := filepath.Join(backupsDir(), db.Backups[0].Filename)
	if fi, err := os.Stat(fp); err != nil || fi.Size() == 0 {
		t.Fatalf("备份文件没落地或者空的：%v", err)
	}
}
