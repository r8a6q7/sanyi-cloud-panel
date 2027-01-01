package panel

// 备份存到别处：配置校验、密钥、复制与保留份数。
//
// 重点测三件容易出人命的事：
//   1) 填错的地址/路径要当场拦住，不能等半夜备份跑完才报错
//   2) 密钥要能复用——换一次用户就得重新贴一次公钥
//   3) 目标目录只留最近几份，但绝不能误删别人的文件

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanAbsDir(t *testing.T) {
	good := []string{"/mnt/usb/backup", "/root/sanyi-backup", "/data/a_b-1", "/"}
	bad := []string{
		"", "mnt/usb", "relative/dir", "/mnt/usb backup", "/data/../etc",
		"/data/a:b", "/data/`id`", "/data/$(id)", "/data/a;rm", "/data/a|b",
	}
	for _, p := range good {
		if !cleanAbsDir(p) {
			t.Errorf("这个路径应当放行：%q", p)
		}
	}
	for _, p := range bad {
		if cleanAbsDir(p) {
			t.Errorf("这个路径应当拦住：%q", p)
		}
	}
}

func TestMirrorCfgValidate(t *testing.T) {
	ok := mirrorCfg{Mode: mirrorModeSSH, Host: "203.0.113.10", User: "root", Port: 22, RemoteDir: "/root/bk"}
	if msg := ok.validate(); msg != "" {
		t.Fatalf("正常的配置不该报错：%s", msg)
	}
	ok.Host = "backup.example.com"
	if msg := ok.validate(); msg != "" {
		t.Fatalf("域名应当放行：%s", msg)
	}

	cases := []struct {
		name string
		c    mirrorCfg
	}{
		{"地址带了协议头", mirrorCfg{Mode: mirrorModeSSH, Host: "http://1.2.3.4", User: "root", Port: 22, RemoteDir: "/root/bk"}},
		{"用户名带大写", mirrorCfg{Mode: mirrorModeSSH, Host: "1.2.3.4", User: "Root", Port: 22, RemoteDir: "/root/bk"}},
		{"端口越界", mirrorCfg{Mode: mirrorModeSSH, Host: "1.2.3.4", User: "root", Port: 70000, RemoteDir: "/root/bk"}},
		{"远端目录不是绝对路径", mirrorCfg{Mode: mirrorModeSSH, Host: "1.2.3.4", User: "root", Port: 22, RemoteDir: "bk"}},
		{"目录带了空格", mirrorCfg{Mode: mirrorModeDir, Dir: "/mnt/my disk"}},
		{"模式不认识", mirrorCfg{Mode: "ftp"}},
	}
	for _, c := range cases {
		if msg := c.c.validate(); msg == "" {
			t.Errorf("%s：应当拦住，结果放行了", c.name)
		}
	}

	if msg := (mirrorCfg{Mode: mirrorModeOff}).validate(); msg != "" {
		t.Errorf("关掉的时候不该报错：%s", msg)
	}
}

// 密钥只生成一次：用户贴过公钥之后，面板重启、再保存配置都不能换钥匙。
func TestMirrorKeyIsReused(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	pub1, err := ensureMirrorKey()
	if err != nil {
		t.Fatalf("生成密钥失败：%v", err)
	}
	if !strings.HasPrefix(pub1, "ssh-ed25519 ") {
		t.Fatalf("公钥格式不对：%s", pub1)
	}
	st, err := os.Stat(mirrorKeyPath())
	if err != nil {
		t.Fatalf("私钥没落盘：%v", err)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Fatalf("私钥权限应当是 0600，实际 %o", mode)
	}
	pub2, err := ensureMirrorKey()
	if err != nil {
		t.Fatalf("第二次读密钥失败：%v", err)
	}
	if pub1 != pub2 {
		t.Fatal("两次拿到的公钥不一样，用户贴过的钥匙会失效")
	}
}

// 私钥文件坏了要能自愈：留一份坏的做证据，然后生成新的。
func TestMirrorKeyRegeneratesWhenBroken(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	if err := os.MkdirAll(filepath.Dir(mirrorKeyPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mirrorKeyPath(), []byte("这不是密钥"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, err := ensureMirrorKey()
	if err != nil {
		t.Fatalf("坏文件应当重生成而不是报错：%v", err)
	}
	if !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("重生出来的公钥不对：%s", pub)
	}
	bad, _ := filepath.Glob(mirrorKeyPath() + ".bad-*")
	if len(bad) != 1 {
		t.Fatalf("坏掉的私钥应当留一份做证据，实际 %d 个", len(bad))
	}
}

// 复制到另一个目录，并且只留最近几份。
func TestMirrorPushDirCopiesAndPrunes(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup-20260101-120000.tar.gz")
	if err := os.WriteFile(src, []byte("内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "usb")
	cfg := mirrorCfg{Mode: mirrorModeDir, Dir: dst, Keep: 2}

	// 先放两份更早的，再加一份"别人的文件"，验证只清我们的
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"backup-20251201-000000.tar.gz", "backup-20251215-000000.tar.gz", "别人的东西.txt"} {
		if err := os.WriteFile(filepath.Join(dst, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := mirrorPushDir(cfg, src); err != nil {
		t.Fatalf("推送失败：%v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dst, "backup-20260101-120000.tar.gz"))
	if string(got) != "内容" {
		t.Fatalf("目标文件内容不对：%q", got)
	}
	ents, _ := os.ReadDir(dst)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	joined := strings.Join(names, ",")
	if strings.Contains(joined, "backup-20251201") {
		t.Fatalf("最旧的那份应当被清掉，实际还在：%s", joined)
	}
	if !strings.Contains(joined, "backup-20251215") || !strings.Contains(joined, "backup-20260101") {
		t.Fatalf("最近两份应当留着，实际：%s", joined)
	}
	if !strings.Contains(joined, "别人的东西.txt") {
		t.Fatalf("不是我们的文件不能删：%s", joined)
	}
	// 临时名不能留在目标目录里
	if strings.Contains(joined, ".part") {
		t.Fatalf("传完还留着 .part 文件：%s", joined)
	}
}

// 目标目录不存在要自己建出来（U 盘上第一次用）。
func TestMirrorPushDirCreatesTarget(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup-20260101-120000.tar.gz")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "a", "b", "c")
	if err := mirrorPushDir(mirrorCfg{Mode: mirrorModeDir, Dir: dst, Keep: 7}, src); err != nil {
		t.Fatalf("应当自动建目录：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, filepath.Base(src))); err != nil {
		t.Fatalf("文件没到目标目录：%v", err)
	}
}

// scp 的端口是大写 -P，ssh 是小写 -p。
// 写错的时候 scp 会把端口数字当成源文件，报 `stat local "22"`——看着像文件丢了，
// 其实是参数放错位置。这条用例就是钉住它别被"统一大小写"改回去。
func TestMirrorSSHArgsPortFlag(t *testing.T) {
	cfg := mirrorCfg{Port: 2222}

	sshArgs := mirrorSSHArgs(cfg, "-p", "root@host", "echo hi")
	if !hasFlagValue(sshArgs, "-p", "2222") {
		t.Fatalf("ssh 应当用小写 -p 带端口：%v", sshArgs)
	}

	scpArgs := mirrorSSHArgs(cfg, "-P", "-C", "/tmp/a.tar.gz", "root@host:/d/")
	if !hasFlagValue(scpArgs, "-P", "2222") {
		t.Fatalf("scp 应当用大写 -P 带端口：%v", scpArgs)
	}
	for _, a := range scpArgs {
		if a == "-p" {
			t.Fatalf("scp 里出现小写 -p（那是保留时间戳），端口会被当成文件：%v", scpArgs)
		}
	}
}

func hasFlagValue(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return true
		}
	}
	return false
}

// 报错翻译：常见几种原地告诉用户怎么办，翻不出来就老实返回空，别硬编原因。
func TestMirrorHint(t *testing.T) {
	cases := []struct {
		raw  string
		want string // 空表示"这条不该硬翻"
	}{
		{"root@host: Permission denied (publickey).", "公钥"},
		{"ssh: connect to host 1.2.3.4 port 22: Connection refused", "端口"},
		{"ssh: connect to host 1.2.3.4 port 22: Connection timed out", "网络不通"},
		{"kex_exchange_identification: Connection closed by remote host", "掐了"},
		{"Host key verification failed.", "指纹"},
		{"No space left on device", "磁盘满了"},
		{"scp: stat local \"22\": No such file or directory", ""},
	}
	for _, c := range cases {
		got := mirrorHint(c.raw)
		if c.want == "" {
			if got != "" {
				t.Errorf("%q 不该硬翻，却给了 %q", c.raw, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%q 翻出来是 %q，应当包含 %q", c.raw, got, c.want)
		}
	}
}

// 没开异地备份时，这一步必须立刻返回、一个字都不多说，也不能碰任何文件。
func TestMirrorPushWithinOffIsNoop(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}}
	defer func() { db = old }()

	if msg := mirrorPushWithin(filepath.Join(t.TempDir(), "backup-x.tar.gz")); msg != "" {
		t.Fatalf("没开的时候不该有话说，却返回 %q", msg)
	}
}

// 开了但目标目录建不出来：要如实返回一句原因，不能装作成功。
func TestMirrorPushWithinReportsFailure(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{
		"mirror_mode": "dir",
		"mirror_dir":  "/proc/definitely-not-writable/x",
		"mirror_keep": "3",
	}}
	defer func() { db = old }()

	src := filepath.Join(t.TempDir(), "backup-20260101-000000.tar.gz")
	if err := os.WriteFile(src, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	msg := mirrorPushWithin(src)
	if msg == "" {
		t.Fatal("目标写不进去，应当返回一句原因")
	}
	if !strings.Contains(msg, "没送成") {
		t.Fatalf("话术不对：%q", msg)
	}
}
