package panel

import (
	"testing"
	"time"
)

// 验证 safeGo 里函数 panic 不会崩掉进程，主 goroutine 仍能继续执行
func TestSafeGoPanicDoesNotCrash(t *testing.T) {
	safeGo("故意panic", func() { panic("boom") })
	// 给点时间让后台 goroutine 跑完并被 recover
	time.Sleep(100 * time.Millisecond)
	// 能走到这里说明进程没被带翻
	t.Log("safeGo 拦下 panic，进程正常")
}

// 验证备份任务 recover 路径调用 failWith 后，running 被正确复位、不卡死
func TestBackupJobPanicPathResetsState(t *testing.T) {
	backupJob.begin()
	if !backupJob.running {
		t.Fatal("begin 后应当 running")
	}
	// 模拟 runBackupJob 里 recover 闭包的动作
	func() {
		defer func() {
			if r := recover(); r != nil {
				backupJob.failWith("备份任务出了内部错误")
			}
		}()
		panic("模拟打包失败")
	}()
	if backupJob.running {
		t.Fatal("panic 走 failWith 后 running 必须为 false，否则后续备份全被挡")
	}
	if backupJob.fail == "" {
		t.Fatal("失败原因应当被记录")
	}
}

// 验证 SSL 任务 panic 路径同样复位
func TestSSLJobPanicPathResetsState(t *testing.T) {
	domain := "panic.example.com"
	sslJob.begin(domain)
	func() {
		defer func() {
			if r := recover(); r != nil {
				sslJob.failWith(domain, "证书申请出了内部错误")
			}
		}()
		panic("模拟签发失败")
	}()
	snap := sslJob.snapshot()
	if running, _ := snap["running"].(bool); running {
		t.Fatal("SSL 任务 panic 后不应卡在 running")
	}
}
