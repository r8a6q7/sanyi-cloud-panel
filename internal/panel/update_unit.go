package panel

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func looksLikeELF(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- 同上，路径来自面板自己的临时目录
	if err != nil {
		return false
	}
	defer f.Close()
	var b [4]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	return b[0] == 0x7f && b[1] == 'E' && b[2] == 'L' && b[3] == 'F'
}

func looksLikeGzip(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- 同上
	if err != nil {
		return false
	}
	defer f.Close()
	var b [2]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	return b[0] == 0x1f && b[1] == 0x8b
}

func updateArchName() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "amd64", nil
	case "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("这台机器的 CPU 架构是 %s，官方还没发对应的包，只能手动编译升级", runtime.GOARCH)
}

// detectServiceUnit 认出把面板管起来的 systemd 单元名。
// 认不出来就返回空串——因为「换完程序没人拉起来」等于把用户锁在门外，
// 这种情况宁可拒绝自动升级，让他按教程手动换。
func detectServiceUnit() string {
	if v := strings.TrimSpace(os.Getenv("SANYI_SERVICE_NAME")); v != "" {
		if unitLoaded(v) {
			return v
		}
		return ""
	}
	// 从自己的 cgroup 里读，形如 /system.slice/sanyi-panel.service
	if b, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			i := strings.Index(line, ".service")
			if i <= 0 {
				continue
			}
			j := strings.LastIndex(line[:i], "/")
			name := line[j+1 : i]
			if name != "" && unitLoaded(name) {
				return name
			}
		}
	}
	if unitLoaded("sanyi-panel") {
		return "sanyi-panel"
	}
	return ""
}

// selfBinaryPath 面板程序自己的真实路径（跟随软链）。
func selfBinaryPath() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	if p, err2 := filepath.EvalSymlinks(exe); err2 == nil {
		return p
	}
	return exe
}

// unitExecStart 从 unit 文件里读出它要拉起来的那个程序。
//
// 只认第一行 ExecStart：面板是长驻主进程，不会写成多命令的 oneshot。
// 读不出来（文件不在、没这一行、写法认不得）一律返回空——调用方把空当成"判不出来"，
// 保持原来的行为，不因为解析不出就拦住用户升级。
// unitNameOK 单元名只认 systemd 自己允许的那套字符。
//
// 这个值最后要拼成 "/etc/systemd/system/<名字>.service" 去读：它来自
// SANYI_SERVICE_NAME 环境变量或者自己的 cgroup，虽然都不是"网页上填的"，
// 但带 / 或 .. 的名字一拼就是别的文件。判不合法就当"判不出来"（返回空），
// 调用方的语义本来就是"判不出来就放行"，不会因此拦住正常升级。
func unitNameOK(name string) bool {
	if name == "" || len(name) > 64 || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == '@':
		default:
			return false
		}
	}
	return true
}

func unitExecStart(name string) string {
	if !unitNameOK(name) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(updateUnitDir, name+".service")) // #nosec G304,G703 -- unit 名先过 unitNameOK（只允许 systemd 允许的字符），目录是固定的 unit 目录
	if err != nil {
		return ""
	}
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if !strings.HasPrefix(ln, "ExecStart=") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(ln, "ExecStart="))
		v = strings.TrimPrefix(v, "-") // ExecStart=-/path：失败也不管
		if v == "" {
			return ""
		}
		if strings.HasPrefix(v, "\"") {
			if i := strings.Index(v[1:], "\""); i >= 0 {
				return v[1 : 1+i]
			}
			return ""
		}
		if f := strings.Fields(v); len(f) > 0 {
			return f[0]
		}
		return ""
	}
	return ""
}

// sameBinary 两个路径是不是同一个文件（软链、相对写法都拉平了再比）。
func sameBinary(a, b string) bool {
	if a == b {
		return true
	}
	ra, ea := filepath.EvalSymlinks(a)
	rb, eb := filepath.EvalSymlinks(b)
	return ea == nil && eb == nil && ra == rb
}

// updateBinaryMismatch 现在跑的这个程序，跟系统服务要拉起来的那个是不是同一个文件。
//
// 为什么必须拦：自动升级换的是"当前进程那个文件"（os.Executable），换完靠
// `systemctl restart <服务>` 把它拉起来。两边不是同一个文件时，新程序换到了 A、
// 服务却从 B 启动——用户点完看到"升级成功"，版本号一点没变，还以为升级坏了。
// 返回空串 = 一致，或者判不出来（读不到 unit、拿不到自身路径）。
func updateBinaryMismatch(svc string) string {
	self := updateSelfBinary()
	if self == "" {
		return ""
	}
	want := unitExecStart(svc)
	if want == "" || sameBinary(want, self) {
		return ""
	}
	return "面板现在跑的是「" + self + "」，但系统服务「" + svc + ".service」里写的是「" + want +
		"」。自动升级会把新程序换到前者，重启后拉起来的却是后者——你会看到「升级成功、版本没变」。" +
		"先按《使用说明书》把服务里的程序路径改一致，再升级；或者走「手动升级」那一节"
}

func unitLoaded(name string) bool {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	// #nosec G204 G702 -- name 只可能是 sanyi-panel / sanyi-cloud-panel 这类写死的候选，不接外部输入
	out, err := exec.Command("systemctl", "show", "-p", "LoadState", name+".service").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "LoadState=loaded")
}
