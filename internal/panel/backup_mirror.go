package panel

// 备份存到别处（异机/异地副本）。
//
// 为什么要有：备份包原来只留在本机。盘坏了、机器被重装了、欠费被回收了，
// 备份跟站点一起没——这不是备份，是"同一块盘上的第二份"。
//
// 两种去处，都只需要填几个空：
//   1) 另一个目录：同机挂的 U 盘、NAS、云盘挂载点，最省事
//   2) 另一台服务器：走 SSH 传过去，适合"机器整个没了也要留一份"
//
// 不上传第三方网盘、不接对象存储，也不存任何密码：认证用面板自己生成的一对密钥，
// 公钥给用户贴到目标服务器的 authorized_keys 里，私钥留在本机、只有 root 能读。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	mirrorModeOff = "off"
	mirrorModeDir = "dir"
	mirrorModeSSH = "ssh"

	// 默认留 7 份。留太多目标盘会满，留太少又失去意义。
	mirrorKeepDefault = 7
	mirrorKeepMax     = 60
)

type mirrorCfg struct {
	Mode      string `json:"mode"`
	Dir       string `json:"dir"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	User      string `json:"user"`
	RemoteDir string `json:"remote_dir"`
	Keep      int    `json:"keep"`

	// 对象存储（S3 协议）。密钥只进不出：读接口只回"填了没"，不回明文。
	S3Endpoint  string `json:"s3_endpoint"`
	S3Bucket    string `json:"s3_bucket"`
	S3Region    string `json:"s3_region"`
	S3AccessKey string `json:"s3_access_key"`
	S3SecretKey string `json:"s3_secret_key"`
	S3Prefix    string `json:"s3_prefix"`
	S3Style     string `json:"s3_style"` // auto / host / path
}

// mirrorMu 只保护"上次同步状态"这几个设置项，避免后台任务和设置页同时写。
var mirrorMu sync.Mutex

var (
	mirrorHostRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	mirrorUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

func loadMirror() mirrorCfg {
	// 一次抄一份快照再拼：七项一件一件读，中途被保存打断会拼出"主机是新填的、
	// 目录还是上一版"的半套配置，拿这半套去连对方机器必然连错。
	st := settingSnapshot()
	c := mirrorCfg{Mode: st["mirror_mode"]}
	if c.Mode != mirrorModeDir && c.Mode != mirrorModeSSH && c.Mode != mirrorModeS3 {
		c.Mode = mirrorModeOff
	}
	c.Dir = st["mirror_dir"]
	c.Host = st["mirror_host"]
	c.User = st["mirror_user"]
	c.RemoteDir = st["mirror_remote_dir"]
	c.Port, _ = strconv.Atoi(st["mirror_port"])
	if c.Port <= 0 || c.Port > 65535 {
		c.Port = 22
	}
	c.S3Endpoint = st["mirror_s3_endpoint"]
	c.S3Bucket = st["mirror_s3_bucket"]
	c.S3Region = st["mirror_s3_region"]
	c.S3AccessKey = st["mirror_s3_access_key"]
	c.S3SecretKey = st["mirror_s3_secret_key"]
	c.S3Prefix = st["mirror_s3_prefix"]
	c.S3Style = st["mirror_s3_style"]
	c.Keep, _ = strconv.Atoi(st["mirror_keep"])
	if c.Keep <= 0 {
		c.Keep = mirrorKeepDefault
	}
	if c.Keep > mirrorKeepMax {
		c.Keep = mirrorKeepMax
	}
	return c
}

func (c mirrorCfg) save() {
	settingUpdate(func(m map[string]string) {
		m["mirror_mode"] = c.Mode
		m["mirror_dir"] = c.Dir
		m["mirror_host"] = c.Host
		m["mirror_user"] = c.User
		m["mirror_remote_dir"] = c.RemoteDir
		m["mirror_port"] = strconv.Itoa(c.Port)
		m["mirror_keep"] = strconv.Itoa(c.Keep)
		m["mirror_s3_endpoint"] = c.S3Endpoint
		m["mirror_s3_bucket"] = c.S3Bucket
		m["mirror_s3_region"] = c.S3Region
		m["mirror_s3_access_key"] = c.S3AccessKey
		m["mirror_s3_secret_key"] = c.S3SecretKey
		m["mirror_s3_prefix"] = c.S3Prefix
		m["mirror_s3_style"] = c.S3Style
	})
	db.save()
}

// validate 把明显填错的挡在保存之前，别等半夜备份跑完才失败。
func (c mirrorCfg) validate() string {
	switch c.Mode {
	case mirrorModeOff:
		return ""
	case mirrorModeDir:
		if !cleanAbsDir(c.Dir) {
			return "目录要填完整的绝对路径，比如 /mnt/usb/backup，不能带空格"
		}
		return ""
	case mirrorModeSSH:
		if !mirrorHostRe.MatchString(c.Host) {
			return "服务器地址只填 IP 或域名，别带 http:// 和斜杠"
		}
		if ip := net.ParseIP(c.Host); ip == nil && !strings.Contains(c.Host, ".") {
			return "服务器地址看着不像 IP 也不像域名，再核一下"
		}
		if !mirrorUserRe.MatchString(c.User) {
			return "用户名只支持小写字母、数字和下划线，比如 root"
		}
		if c.Port <= 0 || c.Port > 65535 {
			return "端口填 1 到 65535 之间，默认 22"
		}
		if !cleanAbsDir(c.RemoteDir) {
			return "对方机器上的目录要填完整的绝对路径，比如 /root/sanyi-backup，不能带空格"
		}
		return ""
	case mirrorModeS3:
		// 地址/桶/密钥的细致校验都在 newS3Client 里，这里先用它过一遍，
		// 保存时就拦住，别等半夜备份跑完才失败
		if _, err := newS3Client(c); err != nil {
			return err.Error()
		}
		return ""
	}
	return "不认识的存放方式"
}

// cleanAbsDir 只接受干净绝对路径：不带空格、不带 ..、不带冒号。
// 冒号留着会让 scp 把路径当成"主机:路径"，直接传错机器。
func cleanAbsDir(p string) bool {
	if p == "" || len(p) > 200 || !strings.HasPrefix(p, "/") {
		return false
	}
	if strings.ContainsAny(p, " \t\r\n:;'\"`$&|<>*?()[]{}") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func mirrorKeyPath() string {
	return filepath.Join(DataDir, "keys", "mirror_ed25519")
}

// ensureMirrorKey 保证本机有一对密钥，返回公钥那一行（贴到对方 authorized_keys 用）。
// 已经有就复用——换一次密钥就得让用户重新贴一次，能不换就不换。
func ensureMirrorKey() (string, error) {
	p := mirrorKeyPath()
	if raw, err := os.ReadFile(p); err == nil { // #nosec G304 -- 路径由数据目录拼出，固定文件名
		signer, perr := ssh.ParsePrivateKey(raw)
		if perr == nil {
			return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
		}
		// 文件坏了就当没有，重新生成一份（旧的留着只会一直报错）
		_ = os.Rename(p, p+".bad-"+time.Now().Format("20060102-150405"))
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, "sanyi-cloud-panel backup mirror")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(p, pem.EncodeToMemory(block), 0o600); err != nil {
		return "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), nil
}

// ---------- 同步 ----------

// mirrorPush 把一份备份包送到配置好的去处。调用方负责兜住错误、记账。
func mirrorPush(localPath string) error {
	cfg := loadMirror()
	switch cfg.Mode {
	case mirrorModeOff:
		return nil
	case mirrorModeDir:
		return mirrorPushDir(cfg, localPath)
	case mirrorModeSSH:
		return mirrorPushSSH(cfg, localPath)
	case mirrorModeS3:
		return mirrorPushS3(cfg, localPath)
	}
	return nil
}

// mirrorPushDir 复制到另一个目录（同机的另一块盘、挂载的 NAS）。
func mirrorPushDir(cfg mirrorCfg, localPath string) error {
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return fmt.Errorf("目标目录建不出来：%v", err)
	}
	dst := filepath.Join(cfg.Dir, filepath.Base(localPath))
	in, err := os.Open(localPath) // #nosec G304,G703 -- 本机备份目录里的文件
	if err != nil {
		return fmt.Errorf("读不到刚做好的备份：%v", err)
	}
	defer in.Close()
	// 先写临时名再改名：传一半断了，目标目录里不会留下一个"看着像好的"半个包
	tmp := dst + ".part"
	out, err := os.Create(tmp) // #nosec G304 -- 目标目录由管理员在面板里填，只允许干净绝对路径
	if err != nil {
		return fmt.Errorf("目标目录写不进去：%v", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("复制到一半失败：%v", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("复制完写不进去：%v", err)
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("落到目标目录时出错：%v", err)
	}
	return pruneDir(cfg.Dir, cfg.Keep)
}

// pruneDir 只保留最近 keep 份 backup-*.tar.gz。
// 名字里带时间戳（backup-20060102-150405），按名字排就是按时间排。
func pruneDir(dir string, keep int) error {
	if keep <= 0 {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, "backup-") || !strings.HasSuffix(n, ".tar.gz") {
			continue
		}
		names = append(names, n)
	}
	if len(names) <= keep {
		return nil
	}
	sort.Strings(names)
	// 时间戳定长，字符串排序就是从旧到新
	for _, n := range names[:len(names)-keep] {
		_ = os.Remove(filepath.Join(dir, n))
	}
	return nil
}

// mirrorSSHArgs 组装 ssh/scp 共用的选项。
// BatchMode=yes 是关键：任何需要交互的情况（要密码、host key 变了）都直接失败，
// 不会让后台任务挂在那儿等输入——等输入就是永远跑不完。
//
// portFlag 必须分开传：ssh 是小写 -p，scp 是大写 -P。
// 这里写错过一次，scp 把 "-p 22" 里的 22 当成源文件，报
// `scp: stat local "22": No such file or directory`，看着像文件不见了，其实是端口参数放错位置。
func mirrorSSHArgs(cfg mirrorCfg, portFlag string, extra ...string) []string {
	args := []string{
		"-i", mirrorKeyPath(),
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=20",
		"-o", "ServerAliveInterval=15",
		portFlag, strconv.Itoa(cfg.Port),
	}
	return append(args, extra...)
}

// mirrorHint 把 ssh/scp 的原始报错翻成一句能照着办的话。
// 翻不出来就返回空串，调用方自己决定怎么说，别硬编一个原因。
func mirrorHint(raw string) string {
	low := strings.ToLower(raw)
	switch {
	case strings.Contains(low, "permission denied"), strings.Contains(low, "no supported authentication"):
		return "对方不认这把钥匙——页面下面那行公钥还没贴到对方服务器上，或者贴的不是这个用户"
	case strings.Contains(low, "connection refused"):
		return "对方这个端口没人听——端口填错了，或者对方没开 SSH"
	case strings.Contains(low, "no route to host"), strings.Contains(low, "timed out"), strings.Contains(low, "timeout"):
		return "网络不通——IP 写错了，或者对方防火墙没放行这一个端口"
	case strings.Contains(low, "connection closed"), strings.Contains(low, "kex_exchange_identification"):
		return "对方把连接掐了——常见是短时间内连太多次被它的防护挡住了，过几分钟再试；也可能是对方 SSH 还没起来"
	case strings.Contains(low, "host key verification failed"):
		return "对方的指纹和上次记的不一样——多半是换了机器，先确认是同一台再说"
	case strings.Contains(low, "no space left"):
		return "对方磁盘满了，腾点地方再传"
	}
	return ""
}

// mirrorSSHRun 在对方机器上跑一条固定命令。
// 命令里出现的目录已经过 cleanAbsDir（无空格无引号无分号），用单引号包起来即可。
func mirrorSSHRun(cfg mirrorCfg, remoteCmd string, timeout time.Duration) (string, error) {
	target := cfg.User + "@" + cfg.Host
	args := mirrorSSHArgs(cfg, "-p", target, remoteCmd)
	out, code, err := runArgs("ssh", args, timeout)
	if err != nil || code != 0 {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = "对方没回话（可能是网络不通、密钥没贴、或者对方 SSH 端口不是这个）"
		}
		return msg, fmt.Errorf("%s", msg)
	}
	return out, nil
}

// mirrorPushSSH 传到另一台服务器。
func mirrorPushSSH(cfg mirrorCfg, localPath string) error {
	if _, err := ensureMirrorKey(); err != nil {
		return fmt.Errorf("密钥准备不出来：%v", err)
	}
	// 目录先在对方那边建好，省得 scp 因为目录不存在整包白传
	if out, err := mirrorSSHRun(cfg, "mkdir -p "+shQuote(cfg.RemoteDir), 60*time.Second); err != nil {
		if h := mirrorHint(out); h != "" {
			return fmt.Errorf("%s", h)
		}
		return fmt.Errorf("对方机器上建目录失败：%v", err)
	}
	target := cfg.User + "@" + cfg.Host + ":" + cfg.RemoteDir + "/"
	args := mirrorSSHArgs(cfg, "-P", "-C", localPath, target)
	out, code, err := runArgs("scp", args, mirrorCopyTimeout(localPath))
	if err != nil || code != 0 {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = "传不完（网络断了，或者对方空间不够）"
		}
		if h := mirrorHint(msg); h != "" {
			return fmt.Errorf("%s", h)
		}
		return fmt.Errorf("%s", msg)
	}
	return mirrorPruneSSH(cfg)
}

// mirrorCopyTimeout 按包大小给 scp 留时间：5 分钟起步，每 50MB 加 1 分钟，最多 60 分钟。
// 以前一律给 30 分钟，一个几百 MB 的包在慢上行里会莫名其妙"超时"，用户只看到失败。
func mirrorCopyTimeout(localPath string) time.Duration {
	d := 5 * time.Minute
	if fi, err := os.Stat(localPath); err == nil && fi.Size() > 0 { // #nosec G703 -- 本机备份目录里的文件，路径由面板生成
		d += time.Duration(fi.Size()/(50<<20)) * time.Minute
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// mirrorPruneSSH 在对方机器上只留最近 keep 份。列出要删的再一个个删。
func mirrorPruneSSH(cfg mirrorCfg) error {
	keep := cfg.Keep
	if keep <= 0 {
		return nil
	}
	out, err := mirrorSSHRun(cfg, "ls -1t "+shQuote(cfg.RemoteDir)+"/backup-*.tar.gz 2>/dev/null", 60*time.Second)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil // 没文件、或者对方 ls 不可用，不当成同步失败
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		base := filepath.Base(line)
		// 只认我们自己生成的备份名，别的文件一概不碰
		if strings.HasPrefix(base, "backup-") && strings.HasSuffix(base, ".tar.gz") && strings.Contains(base, "-") {
			names = append(names, base)
		}
	}
	if len(names) <= keep {
		return nil
	}
	var victims []string
	for _, n := range names[keep:] {
		victims = append(victims, "'"+cfg.RemoteDir+"/"+n+"'")
	}
	if len(victims) == 0 {
		return nil
	}
	_, _ = mirrorSSHRun(cfg, "rm -f -- "+strings.Join(victims, " "), 60*time.Second)
	return nil
}

// ---------- 状态记账 ----------

// mirrorNote 记下这次同步的结果，页面和日志都能看到。
func mirrorNote(file string, err error) {
	mirrorMu.Lock()
	defer mirrorMu.Unlock()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	settingUpdate(func(m map[string]string) {
		m["mirror_last_at"] = now()
		m["mirror_last_file"] = file
		if err == nil {
			m["mirror_last_ok"] = "1"
			m["mirror_last_err"] = ""
		} else {
			m["mirror_last_ok"] = "0"
			m["mirror_last_err"] = msg
		}
	})
	db.save()
}

// mirrorPushWithin 把刚做好的这份送到别处，同步做完，返回一句给用户的话（成功返回空）。
//
// 为什么是同步：它本来就是备份这件事的最后一步，调用方（runBackupJob）自己已经在后台
// goroutine 里，再开一层没有收益，反而带来两个真问题——
//  1. 面板正在关停、或者备份目录刚被切走时，这个游离 goroutine 还在读全局配置；
//  2. 测试里更明显：主测试已经结束、清理已经开始，它还在跑，-race 直接报数据竞争。
//
// 放在这里同步做，备份"完成"这句话出口之前，另一份就已经送到了或者明确知道没送到。
func mirrorPushWithin(localPath string) (hint string) {
	cfg := loadMirror()
	if cfg.Mode == mirrorModeOff {
		return ""
	}
	// 后台任务出 panic 会把整个面板带走，这里必须自己兜住
	defer func() {
		if r := recover(); r != nil {
			log.Printf("异地备份推送 panic：%v", r)
			mirrorNote(filepath.Base(localPath), fmt.Errorf("推送时出了内部错，看面板日志"))
			hint = "另一份没送成：推送时出了内部错，看面板日志"
		}
	}()
	err := mirrorPush(localPath)
	mirrorNote(filepath.Base(localPath), err)
	if err != nil {
		log.Printf("异地备份没推成功（本地那份是好的）：%v", err)
		return "另一份没送成：" + err.Error()
	}
	log.Printf("异地备份已推送到%s：%s", mirrorDescribe(cfg), filepath.Base(localPath)) // #nosec G706 -- 只打 filepath.Base 的文件名，名字是面板生成的
	return ""
}

func mirrorDescribe(cfg mirrorCfg) string {
	switch cfg.Mode {
	case mirrorModeDir:
		return "目录 " + cfg.Dir
	case mirrorModeSSH:
		return "服务器 " + cfg.Host + ":" + cfg.RemoteDir
	case mirrorModeS3:
		return "对象存储 " + cfg.S3Bucket + "（" + cfg.S3Endpoint + "）"
	}
	return "（没开）"
}
