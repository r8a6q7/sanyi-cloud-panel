package panel

import (
	"testing"
	"time"
)

// 网速以前是"读一次 → sleep 500ms → 再读一次"，而那 500ms 是在全局读锁里等的。
// 首页每 2 秒轮询一次，等于每 2 秒把台账锁住 750ms 左右，保存动作只能排队。
// 现在改成后台每秒采一次、接口直接给缓存：这个测试就是钉住"接口本身不许再睡"。
func TestNetworkSpeedReturnsImmediately(t *testing.T) {
	start := time.Now()
	_ = networkSpeed()
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("取网速用了 %v，说明还在现采现睡", d)
	}
}

// CPU 占用以前也是"采一次 → sleep 250ms → 再采一次"，同样压在全局读锁里。
func TestCPUPercentReturnsImmediately(t *testing.T) {
	start := time.Now()
	_ = cpuPercent()
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("取 CPU 占用用了 %v，说明还在现采现睡", d)
	}
}

// 后台采样跑起来之后要真能拿到值（进程刚起的那一秒可以是空/0）。
func TestNetRateLoopFillsCache(t *testing.T) {
	startSysRateLoop()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if list := networkSpeed(); len(list) > 0 {
			for _, m := range list {
				if _, ok := m["rx"].(float64); !ok {
					t.Fatalf("速率字段类型不对：%#v", m)
				}
				if _, ok := m["iface"].(string); !ok {
					t.Fatalf("网卡名丢了：%#v", m)
				}
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("三秒内没攒出网速数据")
}
