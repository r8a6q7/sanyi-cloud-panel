package panel

import (
	"testing"
	"time"
)

// 全量恢复是从"已经握着全局写锁"的请求里跑的（POST 走 storeGuard 串行化）。
// 恢复末尾要补 nginx 配置，如果那个函数自己再去 RLock 一次，就是自己等自己：
// 请求永远不返回，写锁永不释放，整个面板连登录页都打不开，只有重启进程能救。
// 这个测试守的就是"恢复完还能接着用"。
func TestEnsureSiteConfsHeldDoesNotBlockUnderWriteLock(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			storeMu.Lock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				ensureSiteConfsHeld()
				repairSiteConfsHeld()
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				storeMu.Unlock()
				t.Fatal("持写锁时补配置又去拿读锁：恢复备份会把整个面板锁死")
			}
			storeMu.Unlock()
		})
	})
}

// 不带锁的那两个（启动、后台用）必须自己把锁拿好，
// 同时也不能在别人持读锁时把写锁抢上去——这里只验证它们能被调用且不阻塞。
func TestEnsureSiteConfsSelfLockedIsUsable(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				ensureSiteConfs()
				repairSiteConfs()
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("ensureSiteConfs 自己卡住了")
			}
		})
	})
}
