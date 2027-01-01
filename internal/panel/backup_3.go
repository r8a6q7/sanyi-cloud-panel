package panel

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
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

// ===== 原 backup_mirror.go =====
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

// ===== 原 backup_check.go 的文件头注释 =====
// 备份包体检（页面上叫「试恢复」）：只读地过一遍包，先说清楚"这份包恢复出来是什么样"，再让人决定要不要动手。
//
// 为什么要有这一步：恢复是整站往回倒，倒错了虽然留了快照也够折腾。用户手上多半不止一份包，
// 有的来自旧版本、有的当初只勾了一个站、有的传到一半断了，光看文件名和大小分不出来。
// 点一下体检：不解压、不落盘、不动任何文件，只顺着 tar 头数一遍，把结论说成人话。

// ===== 原 backup_check.go =====
// backupCheckResult 一次体检的结论。字段直接给前端用。
type backupCheckResult struct {
	ID          int      `json:"id"`
	Filename    string   `json:"filename"`
	Kind        string   `json:"kind"`      // full / selective / unknown
	KindText    string   `json:"kind_text"` // 人话：全量包 / 自选包 / 认不出
	Encrypted   bool     `json:"encrypted"`
	Entries     int      `json:"entries"`
	Files       int      `json:"files"`
	Dirs        int      `json:"dirs"`
	Links       int      `json:"links"`
	Bytes       int64    `json:"bytes"`
	BytesText   string   `json:"bytes_text"`
	Sites       []string `json:"sites"`
	Databases   []string `json:"databases"`
	Apps        []string `json:"apps"`
	Confs       int      `json:"confs"`
	CertKeys    int      `json:"cert_keys"`
	HasStore    bool     `json:"has_store"`
	HasManifest bool     `json:"has_manifest"`
	Free        int64    `json:"free"`
	FreeText    string   `json:"free_text"`
	Verdict     string   `json:"verdict"` // ok / warn / bad
	Text        string   `json:"text"`    // 一句话结论
	Notes       []string `json:"notes"`   // 恢复会发生什么、要注意什么

	// fileNames 包里 files/ 下那一层的目录名，还没归类（站点 or 应用）。
	fileNames []string
}

// addUnique 往名单里加，重复的不加。
func addUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// analyzeBackupPackage 只读过一遍备份包，得出结论。
// 加密包在这里自动解开（openBackupPlain 负责）；钥匙不对、包坏了都返回人话错误。
func analyzeBackupPackage(path string) (*backupCheckResult, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("备份文件读不到：%s", filepath.Base(path))
	}
	res := &backupCheckResult{
		Filename:  filepath.Base(path),
		Encrypted: backupFileEncrypted(path),
		Sites:     []string{},
		Databases: []string{},
		Apps:      []string{},
	}
	res.Free = freeBytesAt(NginxWebRoot)
	res.FreeText = humanSize(res.Free)

	f, err := openBackupPlain(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		res.Verdict = "bad"
		// 加密包和明文包要分开说：加密包走到这里打不开，基本只有一个原因——
		// 包只传了一半，第一块密文都不完整。这时候说"开头不是压缩格式"，
		// 用户会以为自己拿错了文件，跑去重新找，其实只是没传完。
		if backupFileEncrypted(path) {
			res.Text = "这份加密包解到一半就断了（文件不完整），多半是下载或拷贝的时候没传完"
		} else {
			res.Text = "这份包开头不是正常的压缩格式，多半是传坏了或者根本不是备份包，恢复不了"
		}
		return res, nil
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	broken := ""
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			broken = "包读到一半断了，这份包不完整（下载或拷贝的时候没传完）"
			break
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "../") {
			res.Verdict = "bad"
			res.Text = "包里有越界路径（想写到网站目录外面去），这种包不能恢复"
			return res, nil
		}
		res.Entries++
		if res.Entries > maxArchiveEntries {
			res.Verdict = "bad"
			res.Text = fmt.Sprintf("这个包里有超过 %d 个条目，不像是正常备份，先别恢复", maxArchiveEntries)
			return res, nil
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			res.Dirs++
		case tar.TypeSymlink:
			res.Links++
		default:
			res.Files++
			if hdr.Size > 0 {
				res.Bytes += hdr.Size
				if res.Bytes < 0 {
					res.Bytes = 1 << 62
				}
			}
		}

		// 认结构：files/<站名>/…、sql/<库名>.sql、nginx/<站名>.conf、ssl/<域名>.key、store/store.json
		switch {
		case strings.HasPrefix(name, "files/"):
			rest := strings.TrimPrefix(name, "files/")
			if i := strings.IndexByte(rest, '/'); i > 0 {
				// 先都记下来，到底是站点还是应用要等清单说话——
				// 站点名也可以叫 app-xxx，光看前缀分不出来。
				res.fileNames = addUnique(res.fileNames, rest[:i])
			}
		case strings.HasPrefix(name, "sql/") && strings.HasSuffix(name, ".sql"):
			dbName := strings.TrimSuffix(strings.TrimPrefix(name, "sql/"), ".sql")
			if dbName != "" {
				res.Databases = addUnique(res.Databases, dbName)
			}
		case strings.HasPrefix(name, "nginx/") && strings.HasSuffix(name, ".conf"):
			res.Confs++
		case strings.HasPrefix(name, "ssl/") && strings.HasSuffix(name, ".key"):
			res.CertKeys++
		case name == "store/store.json":
			res.HasStore = true
		case name == "manifest.json":
			res.HasManifest = true
		}
	}
	sort.Strings(res.Databases)
	res.BytesText = humanSize(res.Bytes)

	// files/ 下那一层到底是站点还是应用，有清单就以清单为准；没清单（老包）一律当站点。
	if sites, apps, ok := manifestNamesFromPackage(path); ok {
		// 应用目录在包里叫 app-<名字>，先从"可能是站点"的名单里摘出去
		appDirs := map[string]bool{}
		for _, a := range apps {
			appDirs[appPackDir(a)] = true
			res.Apps = addUnique(res.Apps, a)
		}
		if len(sites) == 0 {
			// 清单里没有站点段（老包，或者只写了 kind 的包）：退回按目录名数，
			// 这是加应用之前的数法，老包不能因为新逻辑变成"0 个站点"
			for _, n := range res.fileNames {
				if !appDirs[n] {
					res.Sites = addUnique(res.Sites, n)
				}
			}
		} else {
			siteSet := map[string]bool{}
			for _, n := range sites {
				siteSet[n] = true
			}
			for _, n := range res.fileNames {
				if siteSet[n] {
					res.Sites = addUnique(res.Sites, n)
				}
			}
		}
	} else {
		for _, n := range res.fileNames {
			res.Sites = addUnique(res.Sites, n)
		}
	}
	sort.Strings(res.Sites)
	sort.Strings(res.Apps)

	switch {
	case res.HasStore:
		res.Kind, res.KindText = "full", "全量包（含面板台账）"
	case res.HasManifest:
		res.Kind, res.KindText = "selective", "自选包（只动包里那几个站和库）"
	default:
		res.Kind, res.KindText = "unknown", "认不出结构的老包"
	}

	// 空包、断包直接判死
	if broken != "" {
		res.Verdict = "bad"
		res.Text = broken
		return res, nil
	}
	if res.Files == 0 && res.Dirs == 0 {
		res.Verdict = "bad"
		res.Text = "这份包里一个文件都没有，恢复它等于把现在的文件清空，别恢复"
		return res, nil
	}

	// 恢复要占多少地方，先算清楚
	if res.Bytes > 0 && res.Free > 0 && res.Bytes > res.Free*9/10 {
		res.Verdict = "bad"
		res.Text = fmt.Sprintf("解开要占 %s，可网站所在的盘只剩 %s，现在恢复会写到一半没地方（一个文件都还没动）",
			res.BytesText, res.FreeText)
		res.Notes = append(res.Notes, "先腾出空间（清回收站、删旧备份），再来恢复")
		return res, nil
	}

	warn := false
	if res.Links > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("包里有 %d 个软链接，恢复时会照原样建回来", res.Links))
	}
	if res.Kind == "full" {
		res.Notes = append(res.Notes, "全量包：恢复会把面板台账（站点列表、账号、设置）一起换回备份时的样子；恢复前会自动留一份「恢复前快照」")
	} else if res.Kind == "selective" {
		res.Notes = append(res.Notes, "自选包不含面板台账：站还在这台机上就就地盖回去（旧文件进回收站），站没了才按清单新建；台账一个字段都不动")
	} else {
		warn = true
		res.Notes = append(res.Notes, "认不出清单（没有 manifest.json，多半是旧版本做的包）：恢复后要自己核对站点、证书是不是都回来了")
	}
	if len(res.Sites) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("会动 %d 个站点目录：%s（同名的先挪进回收站）", len(res.Sites), strings.Join(res.Sites, "、")))
	}
	if len(res.Databases) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("带 %d 个库的 SQL：%s", len(res.Databases), strings.Join(res.Databases, "、")))
	}
	if len(res.Apps) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("带 %d 个应用的台账：%s（恢复时重建反代配置和守护服务，守护服务的内存上限按这台机器重算）", len(res.Apps), strings.Join(res.Apps, "、")))
	}
	// 没带 nginx 配置这一条，只对「包里真有站点」的包有意义。
	// 真机验出来的（2026-12-29）：只勾了一个应用、没勾站点的包，体检结果也弹这句
	// 「站点绑定还得手动对一下」，还标成黄灯——可包里根本没有站点，应用那一套
	// 反代配置是恢复时按台账重新生成的，用户照着这句话去手动对，纯属白折腾。
	if res.Confs == 0 && res.Kind != "unknown" && len(res.Sites) > 0 {
		warn = true
		res.Notes = append(res.Notes, "包里没带 nginx 配置：恢复时按面板现在的记录重新生成，站点用的是哪个域名、哪个端口，以面板记录为准")
	}
	if res.CertKeys > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("包里有 %d 个证书私钥（.key）：这份包别外发，恢复后原证书直接能用", res.CertKeys))
	}
	if res.Encrypted {
		res.Notes = append(res.Notes, "这是加密包，本机钥匙对得上（解开了才数得出上面这些数）")
	}

	if warn {
		res.Verdict = "warn"
		res.Text = fmt.Sprintf("能恢复，但有要注意的地方：%d 个文件、解开占 %s，%d 个站点、%d 个库%s",
			res.Files, res.BytesText, len(res.Sites), len(res.Databases), appCountText(res.Apps))
		return res, nil
	}
	res.Verdict = "ok"
	res.Text = fmt.Sprintf("这份包能恢复：%d 个文件、解开占 %s，带 %d 个站点、%d 个库%s%s",
		res.Files, res.BytesText, len(res.Sites), len(res.Databases), appCountText(res.Apps),
		ternaryStr(res.Encrypted, "，加密包且钥匙对得上", ""))
	return res, nil
}

func ternaryStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// apiBackupCheck 体检一份备份（试恢复）。只读，不动文件、不改台账。
func apiBackupCheck(w http.ResponseWriter, r *http.Request) {
	// 体检要把整包顺着读一遍，跟备份/恢复错开，别抢盘
	if msg := beginHeavy(); msg != "" {
		failCode(w, codeStateConflict, msg)
		return
	}
	defer releaseHeavy()
	id := pathID(r, "id")
	// 只读一份快照出来，别攥着台账指针去跑几秒的解包：
	// 这条路径自己管锁，后面写回结论时会单独拿写锁。
	var item BackupItem
	have := false
	storeMu.RLock()
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			item = db.Backups[i]
			have = true
			break
		}
	}
	storeMu.RUnlock()
	if !have {
		failJSON(w, "没有这条备份", 1)
		return
	}
	if item.Kind == "dbexport" {
		failJSON(w, "这是数据库导出的 .sql，不是整站包：恢复请用 phpMyAdmin 导入，或者命令行 source，面板的「试恢复」看不了它", 1)
		return
	}
	archive, okName := backupArchivePath(item.Filename)
	if !okName {
		failJSON(w, "这条备份的记录里文件名不对劲（可能是旧包恢复带进来的），为防读到备份目录以外的东西，这次不体检。清理掉这条记录即可", 1)
		return
	}
	if _, err := os.Lstat(archive); err != nil {
		failJSON(w, "备份文件已经不在了（可能被清过），列表上这条点删除就行", 1)
		return
	}
	// 「恢复前快照」不是整站包：它只有台账 + 面板站点配置，没有 manifest.json。
	// 用整站包那套体检去看它，会得出"认不出清单，多半是旧版包"这种驴唇不对马嘴的结论，
	// 用户看了以为这份退路是坏的。所以单独按快照的标准判。
	if item.Kind == preRestoreKind {
		vs, vmsg := verifyPreRestoreSnapshot(archive)
		res := &backupCheckResult{
			ID:        item.ID,
			Filename:  item.Filename,
			Kind:      preRestoreKind,
			KindText:  "恢复前快照",
			HasStore:  true,
			Verdict:   "ok",
			Text:      "这是「恢复前快照」：台账加面板站点配置，能解开",
			Encrypted: backupFileEncrypted(archive),
		}
		res.Notes = append(res.Notes, "它不是整站包：网站文件在回收站里。恢复它只把台账和站点配置倒回恢复前那一刻，网站文件得自己去回收站取")
		if vs != backupVerifyOK {
			res.Verdict = "bad"
			res.Text = vmsg
		}
		writeBackVerifyResult(item.ID, res.Verdict == "bad", strings.TrimSpace(res.Text))
		okJSON(w, res, res.Text)
		return
	}

	res, err := analyzeBackupPackage(archive)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	res.ID = item.ID
	// 结论写回台账：验过一次就记下来，列表上「没验过」变成「能解开 / 打不开」。
	// 老包一键验完也走这条路——平时没人会主动去验，验完再不记，等于白验。
	// 写回只是改一行 + 落盘，单独拿一下写锁，不跟刚才几秒的解包绑在一起。
	writeBackVerifyResult(item.ID, res.Verdict == "bad", strings.TrimSpace(res.Text))
	okJSON(w, res, res.Text)
}

// writeBackVerifyResult 把"验过一次"的结论记进台账。
// 平时没人会主动去验，验完再不记，等于白验。
func writeBackVerifyResult(id int, bad bool, msg string) {
	vstate, vmsg := backupVerifyOK, ""
	if bad {
		vstate, vmsg = backupVerifyBad, msg
	}
	storeMu.Lock()
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			db.Backups[i].VerifyState = vstate
			db.Backups[i].VerifyMsg = vmsg
			db.Backups[i].VerifiedAt = now()
			break
		}
	}
	db.save()
	storeMu.Unlock()
}

// appCountText "、N 个应用" 这种后缀，没有应用就不提。
func appCountText(apps []string) string {
	if len(apps) == 0 {
		return ""
	}
	return fmt.Sprintf("、%d 个应用", len(apps))
}

// manifestNamesFromPackage 为了分站点和应用，再读一遍包，只挑 manifest.json。
// 体检本来就要把包整个读一遍，这里多读一遍的代价能接受：分不清站点和应用，
// 结论里说"3 个站点"就会把应用也算进去，用户看了对不上数。
func manifestNamesFromPackage(path string) (sites, apps []string, ok bool) {
	f, err := openBackupPlain(path)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, false
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err != nil {
			return nil, nil, false
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if name != "manifest.json" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(tr, 8<<20))
		if rerr != nil {
			return nil, nil, false
		}
		var man backupManifest
		if uerr := json.Unmarshal(raw, &man); uerr != nil {
			return nil, nil, false
		}
		for _, x := range man.Sites {
			sites = append(sites, x.Name)
		}
		for _, x := range man.Apps {
			apps = append(apps, x.Name)
		}
		return sites, apps, true
	}
}
