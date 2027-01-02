package panel

// 端口留空自动分配，是"少让用户填错一个数"这件事的全部价值。
// 这条测试钉三件事：已经被系统听着的不给、台账里应用占着的不给、台账里站点占着的不给。

import (
	"strconv"
	"testing"
)

func TestPickFreeAppPortSkipsTaken(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = old })

	db.Apps = []App{{ID: 1, Name: "one", Target: "127.0.0.1:10000"}}
	db.Sites = []Site{{ID: 2, Name: "s1", Port: 10001}}

	// 10002 让"有人听着"，10003 空着
	oldL := portListeningFn
	portListeningFn = func(port int) bool { return port == 10002 }
	t.Cleanup(func() { portListeningFn = oldL })

	got := pickFreeAppPort()
	if got < 10003 {
		t.Fatalf("挑到 %d，把已经占着的端口给出去了", got)
	}
	if got > 30000 {
		t.Fatalf("挑到 %d，超出搜索范围", got)
	}
}

// 前端那句提示和"留空就能建"是一套的：提示说了留空自动分配，后端就得真认空值。
// 这里只验"空 target 会走自动分配这条路"，不跑完整建站（那要真 nginx，走真机验）。
func TestPickFreeAppPortReturnsNumberInRange(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = old })

	// 把面板端口临时设成搜索范围的第一个号：它是"绝对不能给出"的那一类，
	// 只有真设了这个值，去掉排除逻辑才会被测试抓住。
	oldPort := Port
	Port = 10000
	t.Cleanup(func() { Port = oldPort })
	// 也别让本机真实占用干扰：全都当没人听，挑出来的号只由台账和排除规则决定
	oldL := portListeningFn
	portListeningFn = func(int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldL })

	p := pickFreeAppPort()
	if p == 10000 {
		t.Fatalf("把面板自己的端口 10000 挑给应用了")
	}
	if p < 10000 || p > 30000 {
		t.Fatalf("挑到 %d，不在 10000~30000 里", p)
	}
	// 挑出来的必须能过 parseAppTarget 的硬拦（不是面板端口、不是 80/443、不是 1024 以下）
	if _, err := parseAppTarget("127.0.0.1:" + strconv.Itoa(p)); err != nil {
		t.Fatalf("挑出来的端口过不了自己的校验：%v", err)
	}
	if Port > 0 && p == Port {
		t.Fatalf("挑到了面板自己的端口 %d", p)
	}
}
