package panel

import (
	"strings"
	"testing"
	"time"
)

// firewalld 的永久规则加成功了、reload 却失败：必须把永久配置里那条抹掉，
// 否则它会在下次重载或重启时自己冒出来——用户以为失败，其实埋了颗雷。
func TestFwApplyFirewalldReloadFailCleansPermanent(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "" }

	var cmds []string
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := bin + " " + strings.Join(args, " ")
		cmds = append(cmds, line)
		if strings.Contains(line, "--reload") {
			return "", &fakeErr{"reload 卡住了"}
		}
		return "", nil
	}

	// 强制走 firewalld 分支：替换探测结果
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindFirewalld, Active: true} }

	_, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("reload 失败却报了成功")
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "--remove-rich-rule") {
		t.Fatalf("reload 失败后没把永久规则撤掉，命令只有：\n%s", joined)
	}
	if !strings.Contains(err.Error(), "永久配置") {
		t.Fatalf("错误提示没说明白，用户不知道发生了什么：%v", err)
	}
}

// 下发失败时，要把系统里还剩什么说清楚，而不是甩一句 exit status 1。
func TestFwApplyFailureReportsLeftover(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	// 模拟：端口 9950 系统里还在，9951 不在（回滚只撤掉了一部分）
	fwProbe = func(cmd string) string {
		if strings.Contains(cmd, "9950") {
			return "rc=0"
		}
		return "rc=1"
	}
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "9951") {
			return "", &fakeErr{"系统说不行"}
		}
		return "", nil
	}

	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	_, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("该失败却成功了")
	}
	msg := err.Error()
	if !strings.Contains(msg, "9950") {
		t.Fatalf("没告诉用户系统里还剩 9950 没撤掉：%v", err)
	}
	if !strings.Contains(msg, "核对一下") {
		t.Fatalf("没给下一步怎么办：%v", err)
	}
}

// 全部撤干净的时候，别吓唬人，要说"没留东西"。
func TestFwApplyFailureAllClean(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "rc=1" } // 系统里一条都没有
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		if strings.Contains(strings.Join(args, " "), "9951") && strings.Contains(strings.Join(args, " "), "-I") {
			return "", &fakeErr{"系统说不行"}
		}
		return "", nil
	}
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	_, err := fwApply(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("该失败却成功了")
	}
	if !strings.Contains(err.Error(), "没留东西") {
		t.Fatalf("撤干净了还说有残留：%v", err)
	}
}

type fakeErr struct{ s string }

func (f *fakeErr) Error() string { return f.s }

// 撤到一半失败：要把"还剩哪几个没撤掉"说出来。
func TestFwRevokePartialFailureReportsLeft(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string {
		if strings.Contains(cmd, "9951") {
			return "rc=0" // 9951 还赖在系统里
		}
		return "rc=1"
	}
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		line := strings.Join(args, " ")
		if strings.Contains(line, "-D") && strings.Contains(line, "9951") {
			return "", &fakeErr{"系统说删不动"}
		}
		return "", nil
	}
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	err := fwRevoke(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("撤不掉却报了成功")
	}
	if !strings.Contains(err.Error(), "9951") {
		t.Fatalf("没说清哪个没撤掉：%v", err)
	}
}

// 撤干净了就把话说满，别让人白紧张。
func TestFwRevokeFailureButAllGone(t *testing.T) {
	oldExec, oldProbe := fwExec, fwProbe
	defer func() { fwExec, fwProbe = oldExec, oldProbe }()
	fwProbe = func(cmd string) string { return "rc=1" }
	fwExec = func(bin string, args []string, timeout time.Duration) (string, error) {
		if strings.Contains(strings.Join(args, " "), "9951") {
			return "", &fakeErr{"系统说删不动"}
		}
		return "", nil
	}
	oldDetect := fwDetect
	defer func() { fwDetect = oldDetect }()
	fwDetect = func() fwBackend { return fwBackend{Kind: fwKindIptables, Active: true} }

	err := fwRevoke(FirewallRule{Protocol: "tcp", Port: "9950,9951", Source: "1.2.3.4", Action: "allow"})
	if err == nil {
		t.Fatal("该报错的还是得报")
	}
	if !strings.Contains(err.Error(), "已经都撤掉了") {
		t.Fatalf("明明撤干净了还说没撤：%v", err)
	}
}
