// 证书自动申请与续期：不自己实现 ACME 协议，全部调用 acme.sh。
// 安全口径：域名等用户输入一律作为独立参数传给进程，绝不拼进 shell 命令串。
package panel

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	acmeIssueTimeout = 100 * time.Second
	acmeOtherTimeout = 60 * time.Second
	acmeKeyType      = "ec-384"
)

// 严格的主机名校验：只允许正常域名，挡掉空格、路径分隔符、特殊符号。
var domainRe = regexp.MustCompile(`^(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+)$`)

func validDomain(d string) bool {
	d = strings.TrimSpace(d)
	if len(d) > 253 || !domainRe.MatchString(d) {
		return false
	}
	// 最后一段顶级域不能是纯数字（避免把 IP 或奇怪串当域名）
	last := d[strings.LastIndex(d, ".")+1:]
	if strings.Trim(strings.ToLower(last), "0123456789") == "" {
		return false
	}
	return true
}

// runArgs 用独立参数执行外部程序，不经过 shell，从根上杜绝命令注入。
// 返回合并输出、退出码和错误；超时由调用方通过 context 控制。
func runArgs(bin string, args []string, timeout time.Duration) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...) // #nosec G204,G702 -- 参数逐个传、不经过 shell；域名进参数前已过 validDomain 严格正则
	out := &capBuffer{limit: 128 << 10}
	c.Stdout = out
	c.Stderr = out
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil && ctx.Err() != nil {
		return strings.TrimSpace(out.String()), -1, fmt.Errorf("执行超时")
	}
	return strings.TrimSpace(out.String()), code, err
}

// acmeShHome acme.sh 正式的工作目录。面板是 systemd 拉起来的服务，环境里可能
// 没有 HOME；acme.sh 内部用 "${LE_WORKING_DIR:-$HOME/.acme.sh}" 算自己的地盘，
// HOME 空着就变成 "/.acme.sh"——装好的脚本在 /root 下，证书数据却写在根目录，
// cron 续期时按 /root 找又找不到，九十天后证书悄悄过期没人知道。
// 所以每次调用都把这两个变量钉死，不指望环境。
const (
	acmeShHome     = "/root"
	acmeWorkDir    = "/root/.acme.sh"
	acmeShBinaryAt = "/root/.acme.sh/acme.sh"
)

// acmeEnv 给 acme.sh 用的固定环境：在继承当前环境的基础上，把 HOME 和
// LE_WORKING_DIR 摆正。
func acmeEnv() []string {
	env := os.Environ()
	env = append(env, "HOME="+acmeShHome, "LE_WORKING_DIR="+acmeWorkDir)
	return env
}

// acmeRun 跑一次 acme.sh。所有签发、续期、装证书都得走这里——
// 直接 runArgs 会丢 HOME，证书会存到奇怪的地方去。
// acmeRun 跑一条 acme.sh 命令，超时就整组杀掉。
//
// 为什么要单独处理超时：acme.sh 自己会再 fork 一层（子 shell 里跑 curl），
// 只杀最外层的话，读输出用的管道还握在孙子进程手里，Run 会一直等下去。
// 实测后果是"正在申请证书"永远不结束，比没有进度还难受。
// 所以这里把进程放进独立进程组，超时直接 kill 整个组，并给管道 5 秒兜底关闭。
func acmeRun(bin string, args []string, timeout time.Duration) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...) // #nosec G204 G702 -- bin 来自 findAcmeBin，参数由程序内部拼
	c.Env = acmeEnv()
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		// 负号表示"整个进程组"，把 acme.sh 的子孙一起收掉
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil {
			return c.Process.Kill()
		}
		return nil
	}
	c.WaitDelay = 5 * time.Second
	out := &capBuffer{limit: 128 << 10}
	c.Stdout = out
	c.Stderr = out
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil && ctx.Err() != nil {
		return strings.TrimSpace(out.String()), -1, fmt.Errorf("执行超时")
	} else if err != nil && errors.Is(err, exec.ErrWaitDelay) {
		return strings.TrimSpace(out.String()), -1, fmt.Errorf("执行超时")
	}
	if ctx.Err() == context.DeadlineExceeded {
		return strings.TrimSpace(out.String()), -1, fmt.Errorf("执行超时")
	}
	return strings.TrimSpace(out.String()), code, err
}

// runArgsStdin 同 runArgs，但把指定文件作为标准输入（用于把 SQL 导回数据库）。
func runArgsStdin(bin string, args []string, stdinPath string, timeout time.Duration) (string, int, error) {
	f, err := os.Open(stdinPath) // #nosec G304 -- 证书私钥路径由程序内部元数据给出
	if err != nil {
		return "", -1, err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- 已人工复核
	c.Stdin = f
	out := &capBuffer{limit: 128 << 10}
	c.Stdout = out
	c.Stderr = out
	runErr := c.Run()
	code := 0
	if ee, ok := runErr.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return strings.TrimSpace(out.String()), code, runErr
}

// runRootStdinText 以 root 运行，并把一段文本从标准输入喂进去。
// 用于执行带密码的 SQL：命令行参数会出现在 ps 里，走 stdin 就不会暴露。
func runRootStdinText(bin string, args []string, stdin string, timeout time.Duration) (string, int, error) {
	if os.Geteuid() != 0 {
		bin, args = "sudo", append([]string{"-n", bin}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- 已人工复核
	c.Stdin = strings.NewReader(stdin)
	out := &capBuffer{limit: 128 << 10}
	c.Stdout = out
	c.Stderr = out
	runErr := c.Run()
	code := 0
	if ee, ok := runErr.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if runErr != nil && ctx.Err() != nil {
		return strings.TrimSpace(out.String()), -1, fmt.Errorf("执行超时")
	}
	return strings.TrimSpace(out.String()), code, runErr
}

// findAcmeBin 按顺序找 acme.sh：root 家目录、运行用户家目录、根目录下那个、PATH。
//
// "/.acme.sh" 这一条是给装歪的机器擦屁股的：面板以 root 身份、由 systemd 拉起时
// 环境里可能根本没有 HOME，acme.sh 官方安装脚本拿 $HOME 拼路径，HOME 是空串就
// 拼成 "/.acme.sh"，装完看着成功、面板却死活找不到，用户只看到"安装失败"。
// 现在安装时会显式给 HOME，这条只是兜底。
func findAcmeBin() string {
	candidates := acmeCandidates()
	for _, p := range candidates {
		if isExecutable(p) {
			return p
		}
	}
	if p, err := exec.LookPath("acme.sh"); err == nil {
		return p
	}
	return ""
}

// acmeCandidates 依次试试这些位置。
func acmeCandidates() []string {
	candidates := []string{"/root/.acme.sh/acme.sh"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if p := filepath.Join(home, ".acme.sh", "acme.sh"); p != "/root/.acme.sh/acme.sh" {
			candidates = append(candidates, p)
		}
	}
	return append(candidates, "/.acme.sh/acme.sh")
}

func isExecutable(p string) bool {
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return fi.Mode()&0o111 != 0
	}
	return false
}

// acmeInstallCmd 装 acme.sh 的命令，写死，不含任何用户输入。
//
// 开头的 export HOME 不是装饰：面板是 systemd 拉起来的系统服务，环境里可能
// 没有 HOME。acme.sh 的安装脚本用 "$HOME/.acme.sh"，HOME 空着就装到根目录
// "/.acme.sh"——脚本自己还说 "Install success!"，面板按 /root 去找就找不着，
// 报"安装失败"，用户完全没线索。真机上就是这么撞的，必须显式给。
const acmeInstallCmd = "export HOME=/root; curl -fsSL https://get.acme.sh | sh"

// acmeCronLine 这条 acme.sh 该有的续期任务。
func acmeCronLine(bin string) string {
	return "39 4,10,16,22 * * * \"" + bin + "\" --cron --home \"" + filepath.Dir(bin) + "\" > /dev/null"
}

// rewriteAcmeCron 只做文本处理，方便单独测。
// 规则：所有 acme.sh 的 --cron 行只留一条，且必须是当前这份 acme.sh；
// 指向别处的（老版本落到 "/.acme.sh" 那种）一律删掉。
func rewriteAcmeCron(cur, bin string) (string, bool) {
	want := acmeCronLine(bin)
	var keep []string
	seenWant := false
	changed := false
	for _, ln := range strings.Split(cur, "\n") {
		t := strings.TrimSpace(strings.ReplaceAll(ln, "\r", ""))
		if t == "" {
			continue
		}
		if strings.Contains(t, "acme.sh") && strings.Contains(t, "--cron") {
			if t == want {
				if seenWant {
					changed = true // 重复的也去掉
					continue
				}
				seenWant = true
				keep = append(keep, t)
				continue
			}
			changed = true // 指着别处，删
			continue
		}
		keep = append(keep, t)
	}
	if !seenWant {
		keep = append(keep, want)
		changed = true
	}
	return strings.Join(keep, "\n") + "\n", changed
}

// ensureAcmeCron 把续期任务校正到当前这份 acme.sh 上。
//
// 这件事必须做，因为它是"坏了也不吭声"的典型：旧版面板在 HOME 为空时装到了
// "/.acme.sh"，acme.sh 顺手往 crontab 写了一条指向那里的续期任务；后来那个目录
// 被清掉，cron 每 6 小时去跑一个不存在的脚本，不留任何报错。九十天后证书到期，
// 用户看到的是"网站突然打不开了"，根本想不到三个月前埋的雷。
func ensureAcmeCron(bin string) error {
	cur := runCmdTimeout("crontab -l 2>/dev/null || true", acmeOtherTimeout)
	if strings.HasPrefix(cur, "（") {
		cur = "" // 没有 crontab 时 runCmdTimeout 的占位文案，别当成内容写回去
	}
	next, changed := rewriteAcmeCron(cur, bin)
	if !changed {
		return nil
	}
	tmp := filepath.Join(os.TempDir(), "sanyi-crontab-"+randHex(4))
	if err := os.WriteFile(tmp, []byte(next), 0o600); err != nil {
		return err
	}
	defer os.Remove(tmp)
	out := runCmdTimeout("crontab "+tmp, acmeOtherTimeout)
	if strings.Contains(out, "error") || strings.Contains(out, "No such") {
		return fmt.Errorf("续期任务写不进去：%s", out)
	}
	return nil
}

// ensureAcmeBin 找不到就用官方脚本装一次；安装命令是写死的，不含任何用户输入。
func ensureAcmeBin() (string, error) {
	if p := findAcmeBin(); p != "" {
		_ = ensureAcmeCron(p) // 已经有 acme.sh 也可能带着旧版留下的哑炮 cron
		return p, nil
	}
	// 装的时候 acme.sh 会自己写好每日自动续期的 cron。
	out := runCmdTimeout(acmeInstallCmd, acmeOtherTimeout)
	if p := findAcmeBin(); p != "" {
		_ = ensureAcmeCron(p)
		return p, nil
	}
	return "", fmt.Errorf("acme.sh 安装失败：%s", out)
}

// webrootForDomain 找到域名对应站点的根目录；没有匹配站点就用统一的验证目录。
//
// 要给的是 nginx 真正在用的那个根（siteDocRoot），不是站点目录：
// 框架站的根在 public，验证文件写进站点目录的话 nginx 根本找不到，
// 证书会一直验证失败，而用户看到的是"签发失败"，摸不着头脑。
func webrootForDomain(domain string) string {
	for _, s := range db.Sites {
		if strings.EqualFold(strings.TrimSpace(s.Domain), domain) {
			if r := siteDocRoot(s); r != "" {
				return r
			}
		}
	}
	dir := filepath.Join(DataDir, "acme-webroot")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func sslDirFor(domain string) string {
	return filepath.Join(DataDir, "ssl", safeDomainDirName(domain))
}

// safeDomainDirName 把域名变成能安全当目录名的样子。
//
// 域名本该只由字母、数字、点、横线组成，正常都是直接过。这里再挡一道是兜底：
// 证书是按域名放进 DataDir/ssl/<域名>/ 的，而域名在这条路上是从前端填进来的。
// 万一哪个调用方漏了 validDomain，"../" 就顺着路径把 fullchain.pem / key.pem
// 写到别的目录去（文件名是固定的，危害不是任意写，但足够覆盖掉别人的证书）。
func safeDomainDirName(domain string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	var b strings.Builder
	for _, r := range d {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	clean := strings.Trim(b.String(), ".")
	if clean == "" || strings.Contains(clean, "..") {
		return "invalid"
	}
	return clean
}

// issueCertificate 走完整流程：申请 -> 安装证书到固定位置 -> 读证书信息 -> 更新台账。
// 失败时返回给人看的中文原因，不甩 acme.sh 英文原文。
// issueCertificateFiles 只负责跑 acme 签发、把文件装到固定路径、读证书信息，
// 不碰台账。拆出来是因为签发要连外网、跑十几到几十秒——这段时间必须放在
// 全局锁外面，不然申请证书期间整个面板都转圈。记账由调用方持锁做。
// certNames 申请时要带哪几个名字。第一个永远是主域名——证书按它存、按它续。
//
// 为什么要一次带两个：Let's Encrypt 一张证书可以放多个名字（SAN）。
// 只申请 examp.com 的话，用 www.example.com 打开会提示证书不对；
// 分两次申请就是两张证书、两份续期，还容易忘掉其中一张。
func certNames(primary string, withWWW bool) []string {
	p := strings.ToLower(strings.TrimSpace(primary))
	if p == "" {
		return nil
	}
	names := []string{p}
	if !withWWW {
		return names
	}
	// 本来就填的 www. 开头，就补上不带 www 的那个；反过来也一样。
	// 只剩个 "www." 的怪输入补不出东西，就原样交给后面校验去拦。
	var other string
	if strings.HasPrefix(p, "www.") {
		base := strings.TrimPrefix(p, "www.")
		if base == "" {
			return names
		}
		other = base
	} else {
		other = "www." + p
	}
	if other != p {
		names = append(names, other)
	}
	return names
}

func issueCertificateFiles(domain, email string) (*SSLCert, error) {
	return issueCertificateFilesMulti([]string{domain}, email)
}

// issueCertificateFilesMulti 一张证书带多个名字。names[0] 是主域名。
func issueCertificateFilesMulti(names []string, email string) (*SSLCert, error) {
	// 在签发之前把名字列表收拾干净：转 ASCII、去重、校验，一个不合法就整单停。
	clean := make([]string, 0, len(names))
	for _, raw := range names {
		d := strings.TrimSpace(raw)
		if ascii, derr := domainToASCII(d); derr == nil && ascii != "" {
			d = ascii
		}
		if !validDomain(d) {
			return nil, fmt.Errorf("域名不合法：%s", d)
		}
		dup := false
		for _, c := range clean {
			if strings.EqualFold(c, d) {
				dup = true
				break
			}
		}
		if !dup {
			clean = append(clean, d)
		}
	}
	if len(clean) == 0 {
		return nil, fmt.Errorf("没有可申请的域名")
	}
	if len(clean) > 20 {
		return nil, fmt.Errorf("一张证书最多带 20 个域名，先去掉一些")
	}
	domain := clean[0]
	if email = strings.TrimSpace(email); email != "" {
		if _, err := mail.ParseAddress(email); err != nil {
			return nil, fmt.Errorf("邮箱格式不对：%s", email)
		}
	}
	bin, err := ensureAcmeBin()
	if err != nil {
		return nil, err
	}
	webroot := webrootForDomain(domain)
	if err := os.MkdirAll(webroot, 0o755); err != nil {
		return nil, fmt.Errorf("验证目录建不起来：%s", webroot)
	}

	// 1) 申请（HTTP-01，验证文件由 nginx 通过 80 端口提供）
	// 每个名字一个 -d；acme.sh 会把它们放进同一张证书。
	issueArgs := []string{"--issue"}
	for _, d := range clean {
		issueArgs = append(issueArgs, "-d", d)
	}
	issueArgs = append(issueArgs, "-w", webroot,
		"--keylength", acmeKeyType, "--server", "letsencrypt")
	if email != "" {
		issueArgs = append(issueArgs, "--accountemail", email)
	}
	out, code, err := acmeRun(bin, issueArgs, acmeIssueTimeout)
	if err != nil {
		// 已签发过、证书仍有效时 acme.sh 返回非零提示“无需重复申请”，可继续走安装步骤
		if !acmeSaysSkip(out) && !strings.Contains(out, "Cert exists") {
			// 原始输出只进日志：里面混着 acme.sh 的记账信息、甚至 /root/.acme.sh 这种
			// 服务器内部路径，直接甩给用户既看不懂，也不该让他看见。
			log.Printf("证书申请失败（%s）：%s", strings.Join(clean, ","), tailLogRaw(out))
			return nil, fmt.Errorf("%s", acmeHumanHint(out))
		}
	}
	if code == -1 {
		return nil, fmt.Errorf("申请超时了，多半是 80 端口连不上，先确认安全组放行了 80 端口")
	}

	// 2) 安装到面板统一管理的固定路径（仍按主域名放，续期也按主域名找）
	dir := sslDirFor(domain)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("证书目录建不起来：%s", dir)
	}
	fullchain := filepath.Join(dir, "fullchain.pem")
	key := filepath.Join(dir, "key.pem")
	installArgs := []string{"--install-cert", "-d", domain, "--ecc",
		"--fullchain-file", fullchain, "--key-file", key}
	if out2, _, err2 := acmeRun(bin, installArgs, acmeOtherTimeout); err2 != nil {
		return nil, fmt.Errorf("证书文件没装上：%s", acmeHumanHint(out2))
	}

	// 3) 读证书真实信息
	issuer, validFrom, validTo, err := readCertMeta(fullchain)
	if err != nil {
		return nil, fmt.Errorf("证书读不出来：%s", err)
	}
	cert := SSLCert{
		Domain:    domain,
		Domains:   certSANOrNames(fullchain, clean),
		Issuer:    issuer,
		ValidFrom: validFrom,
		ValidTo:   validTo,
		Status:    certStatusByExpiry(validTo),
		CertPath:  fullchain,
		KeyPath:   key,
		Remark:    "acme.sh 自动申请",
		CreatedAt: now(),
	}
	return &cert, nil
}

// issueCertificate 同步版：签发 + 记账。给持锁的调用方用（比如后台任务里）。
func issueCertificate(domain, email string) (*SSLCert, error) {
	cert, err := issueCertificateFiles(domain, email)
	if err != nil {
		return nil, err
	}
	upsertCert(cert)
	return cert, nil
}

// renewCertificate 手动续期（同步版：续期 + 记账）。
func renewCertificate(domain string, force bool) error {
	if _, err := renewCertificateFiles(domain, force); err != nil {
		return err
	}
	return upsertRenewedCert(domain)
}

// upsertRenewedCert 续期之后把新证书信息记进台账（读文件，很快，调用方持锁）。
func upsertRenewedCert(domain string) error {
	fullchain := filepath.Join(sslDirFor(domain), "fullchain.pem")
	key := filepath.Join(sslDirFor(domain), "key.pem")
	if issuer, vf, vt, err := readCertMeta(fullchain); err == nil {
		// 名单以证书文件里的 SAN 为准：续期前填的可能是猜的，
		// 续期后文件里写的就是这张证书真正管的名字。
		names := readCertDNSNames(fullchain)
		upsertCert(&SSLCert{
			Domain: domain, Domains: names, Issuer: issuer, ValidFrom: vf, ValidTo: vt,
			Status: certStatusByExpiry(vt), CertPath: fullchain, KeyPath: key,
			Remark: "acme.sh 续期", CreatedAt: now(),
		})
	}
	return nil
}

// renewCertificateFiles 只跑 acme 续期和装文件，不记账——慢的一半放在锁外。
//
// 返回 skipped 表示"证书还没到该续的时候，acme 按规矩跳过了"。这**不是失败**：
// acme.sh 这时会打一句 "Skipping. Next renewal time is ..." 并以非零码退出，
// 早先面板把它当成签发失败，提示用户"去放行 80 端口、查域名解析"——用户照着
// 折腾一圈，其实什么都没坏。真机上撞到过，必须分开。
func renewCertificateFiles(domain string, force bool) (skipped bool, err error) {
	domain = strings.TrimSpace(domain)
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		return false, fmt.Errorf("域名不合法：%s", domain)
	}
	bin, err := ensureAcmeBin()
	if err != nil {
		return false, err
	}
	args := []string{"--renew", "-d", domain, "--ecc"}
	if force {
		args = append(args, "--force")
	}
	out, code, err := acmeRun(bin, args, acmeIssueTimeout)
	if err != nil && code != 0 {
		// "Skipping. Next renewal time is ..."：还没到续期时间，正常跳过
		if acmeSaysSkip(out) {
			return true, nil
		}
		log.Printf("证书续期失败（%s）：%s", domain, tailLogRaw(out))
		return false, fmt.Errorf("%s", acmeHumanHint(out))
	}
	// 续期后重新安装到固定路径，保证文件是最新的
	fullchain := filepath.Join(sslDirFor(domain), "fullchain.pem")
	key := filepath.Join(sslDirFor(domain), "key.pem")
	if out2, _, err2 := acmeRun(bin, []string{"--install-cert", "-d", domain, "--ecc",
		"--fullchain-file", fullchain, "--key-file", key}, acmeOtherTimeout); err2 != nil {
		if acmeSaysSkip(out2) {
			return true, nil
		}
		return false, fmt.Errorf("新证书没装上：%s", acmeHumanHint(out2))
	}
	return false, nil
}

// acmeSaysSkip 认出 acme.sh 那句"还没到续期时间，跳过"。
// 它同时用了几种说法，版本之间不太一样，能对上的都认。
func acmeSaysSkip(out string) bool {
	return strings.Contains(out, "Skipping") ||
		strings.Contains(out, "Skip, Next renewal time") ||
		strings.Contains(out, "Next renewal time is")
}

// readCertMeta 解析 fullchain 第一张证书，取签发机构和有效期。
func readCertMeta(path string) (issuer, validFrom, validTo string, err error) {
	data, err := os.ReadFile(path) // #nosec G304 -- 证书文件路径由程序内部元数据给出
	if err != nil {
		return "", "", "", err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return "", "", "", fmt.Errorf("不是 PEM 格式")
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", "", "", err
	}
	// 证书里存的是 UTC（GMT）。直接格式化会让人看到"早上 8 点签的"，
	// 实际是下午 4 点——换成本机时区再给人看。
	return issuerFriendly(c.Issuer),
		c.NotBefore.Local().Format("2006-01-02 15:04:05"),
		c.NotAfter.Local().Format("2006-01-02 15:04:05"), nil
}

// readCertDNSNames 从证书文件里读出它到底覆盖了哪几个名字。
//
// 为什么要有这个：续期、手工登记这些路径只知道"主域名"，写台账时
// 如果照着主域名重建一条记录，那张证书管着的 www 就丢了——绑 www 的站
//
//	Suddenly 找不到证书，https 直接失效。证书文件里的 SAN 才是真答案。
func readCertDNSNames(path string) []string {
	data, err := os.ReadFile(path) // #nosec G304 -- 路径由程序内部元数据给出
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(c.DNSNames)+1)
	seen := map[string]bool{}
	add := func(n string) {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		names = append(names, n)
	}
	add(c.Subject.CommonName)
	for _, n := range c.DNSNames {
		add(n)
	}
	return names
}

// certSANOrNames 证书文件里真实覆盖了哪几个名字，就以它为准；读不出来才退回申请名单。
//
// 为什么不能直接信申请名单：acme.sh 认已有有效证书就直接复用、不再重签，
// 名单里没解析到本机的那个名字（常见是 www）本来就签不下来。这时候台账写上
// 两个名字，用户以为 www 也有 https，一打开却是证书不匹配的红页面——
// 说错话比没签下来更糟，他连去哪儿查都不知道。
func certSANOrNames(certPath string, fallback []string) []string {
	if names := readCertDNSNames(certPath); len(names) > 0 {
		return names
	}
	return fallback
}

// certNameKey 比对、查 DNS 时用的写法：中文域名先转成 xn--。
//
// 证书文件里的 SAN、DNS 里记的都是 ASCII。申请名单是用户填的原样，
// 可能写着"测试.王强.中国"。两边直接比，会把签上的名字报成"没签上"；
// 直接拿中文去查 DNS，Go 的解析器也会当"没有这条记录"，白白剔掉。
func certNameKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if a, err := domainToASCII(s); err == nil && a != "" {
		return a
	}
	return s
}

// missingCertNames 申请时要了、实际证书里却没有的名字。
// 用来在结果里如实说一句"这两个名字只签上一个"。
func missingCertNames(wanted, got []string) []string {
	has := map[string]bool{}
	for _, n := range got {
		has[certNameKey(n)] = true
	}
	out := []string{}
	for _, n := range wanted {
		k := certNameKey(n)
		if k == "" || has[k] {
			continue
		}
		out = append(out, n)
	}
	return out
}

// issuerFriendly 把证书里那串机构名换成用户看得懂的说法。
//
// Let's Encrypt 的中间证书 CN 是随机化的代号（YE1、YE2、E5、E6……），
// 直接把 CommonName 摆到"谁签的"那一列，用户看到的是一个"YE2"，
// 既不知道是哪家、也不知道是不是正经机构。这里挑人认的字段：
// 有 Organization 用 Organization，都没有才退回 CommonName。
func issuerFriendly(n pkix.Name) string {
	org := ""
	if len(n.Organization) > 0 {
		org = strings.TrimSpace(n.Organization[0])
	}
	cname := strings.TrimSpace(n.CommonName)
	switch {
	case strings.Contains(strings.ToLower(org), "let's encrypt"):
		return "Let's Encrypt（免费）"
	case org == "ZeroSSL":
		return "ZeroSSL（免费）"
	case org != "" && org != cname:
		return org
	case cname != "":
		return cname
	case org != "":
		return org
	}
	return "（没读到）"
}

func certStatusByExpiry(validTo string) string {
	t := parseCertDate(validTo)
	if t.IsZero() {
		return "unknown"
	}
	if time.Now().After(t) {
		return "expired"
	}
	return "valid"
}

// upsertCert 同域名覆盖更新，否则新增。
func upsertCert(c *SSLCert) {
	for i := range db.Certs {
		if strings.EqualFold(db.Certs[i].Domain, c.Domain) {
			// 只带主域名回来的调用（续期、手工登记、搬迁）不能把
			// "这张证书还管哪些名字"抹掉——抹掉就等于 www 那边突然没证书了。
			if len(c.Domains) == 0 && len(db.Certs[i].Domains) > 0 {
				c.Domains = append([]string(nil), db.Certs[i].Domains...)
			}
			if c.ID == 0 {
				c.ID = db.Certs[i].ID
			}
			db.Certs[i] = *c
			db.save()
			return
		}
	}
	c.ID = db.next("ssl_certs")
	db.Certs = append(db.Certs, *c)
	db.save()
}

// acmeHumanHint 把 acme.sh 常见报错翻译成“怎么办”，不直接甩英文。
func acmeHumanHint(out string) string {
	s := strings.ToLower(out)
	switch {
	case strings.Contains(s, "rate") && strings.Contains(s, "limit"):
		return "申请太频繁被发证机构限流了，过一个小时再试，别反复点"
	case strings.Contains(s, "verify error") || strings.Contains(s, "challenge") ||
		strings.Contains(s, "timeout") || strings.Contains(s, "connection refused"):
		return "80 端口验证没通过：先确认云服务器安全组放行了 80 端口、本机防火墙没拦，再确认域名已经解析到这台服务器"
	case strings.Contains(s, "nxdomain") || strings.Contains(s, "no such host") ||
		strings.Contains(s, "domain name not found") || strings.Contains(s, "does not exist"):
		// 这种是"这个域名压根不存在"，让用户去改解析等于让他白忙。
		return "这个域名查不到：先确认没把名字打错，而且域名是真注册过的。刚注册的域名要等一会儿才生效"
	case strings.Contains(s, "rejectedidentifier") || strings.Contains(s, "invalid domain") ||
		strings.Contains(s, "not a valid domain"):
		return "发证机构不认这个域名：多半是没注册，或者名字写错了。先确认这个域名本身能正常打开，再来申请"
	case strings.Contains(s, "no valid ip") || strings.Contains(s, "not resolve") ||
		strings.Contains(s, "dns"):
		return "域名解析还没指过来：到域名管理里把 A 记录改成这台服务器的公网 IP，改完等几分钟再试"
	case strings.Contains(s, "unauthorized"):
		return "验证没通过，多半是域名没解析对，或 80 端口外面访问不到"
	case strings.Contains(s, "nginx") || strings.Contains(s, "webroot"):
		return "验证目录访问不到，确认网站在 80 端口正常打开后再申请"
	default:
		return "证书没申请成功，按「安全组放行 80 → 域名解析到本机 → 再试一次」的顺序排查"
	}
}

// stripCertNoise 把发证机构吐回来的 JSON、方括号时间戳揉掉，只留下能看懂的那几句英文。
//
// acme.sh 失败时最后会甩一大坨结构化数据，比如
//
//	... "identifier": { "type": "dns", "value": "www.x.com" } } ] } [Thu Dec 17 11:15:31 AM CST 2026]
//
// 用户一眼看过去全是引号大括号，等于没说。人话那半句已经在前面了，
// 这里剩下的只要有 "Challenge failed" 这类关键句就够排查。
// 按行处理：acme.sh 是一条日志一行，压成一个长串反而更看不懂。
func stripCertNoise(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		var b strings.Builder
		depth := 0
		for i := 0; i < len(ln); i++ {
			c := ln[i]
			switch c {
			case '{', '[':
				depth++
			case '}', ']':
				if depth > 0 {
					depth--
				}
			default:
				if depth == 0 {
					b.WriteByte(c)
				}
			}
		}
		clean := strings.Join(strings.Fields(b.String()), " ")
		if clean != "" {
			out = append(out, clean)
		}
	}
	return strings.Join(out, "\n")
}

// tailLog 只挑出真正能说明问题的几句留给用户看，其余（URL、参数、进度条）全丢掉。
func tailLog(out string) string {
	out = strings.TrimSpace(stripCertNoise(out))
	var picks []string
	for _, ln := range strings.Split(out, "\n") {
		l := strings.ToLower(ln)
		if strings.Contains(l, "http") {
			continue
		}
		// 这两类行是 acme.sh 的记账信息，夹杂域名参数，留着只会让人以为又出错
		if strings.Contains(l, "multi domain") || strings.Contains(l, "domain=") || strings.Contains(l, "dns:") {
			continue
		}
		// 跨行 JSON 被切开后剩下的键值残渣（"type": "urn:ietf:..."），肉眼没用
		if strings.Contains(l, "urn:") || strings.Contains(l, `"type"`) || strings.HasPrefix(l, "\"") {
			continue
		}
		if strings.Contains(l, "error") || strings.Contains(l, "fail") || strings.Contains(l, "invalid") ||
			strings.Contains(l, "timeout") || strings.Contains(l, "refused") || strings.Contains(l, "denied") ||
			strings.Contains(l, "unauthorized") || strings.Contains(l, "rate") {
			picks = append(picks, ln)
		}
	}
	res := strings.Join(picks, " / ")
	if res == "" {
		res = out
	}
	if len(res) > 200 {
		res = res[:200] + "…"
	}
	return res
}

// tailLogRaw 给面板日志用：把 acme.sh 的输出挑出能说明问题的几行，**不过滤含 URL 的行**。
//
// 为什么要有两个 tailLog：tailLog 是给用户看的，URL、参数、进度一律丢掉，
// 免得把服务器内部路径甩到界面上；但写进面板日志时那些被丢掉的恰恰是最有用的——
// "Verify error:Invalid response from http://x/.well-known/acme-challenge/AbC"
// 是唯一能说清"80 端口到底返回了什么"的一句，滤掉之后日志里只剩
// "Signing failed:"，等于什么都没记，出问题只能靠猜。
// 面板日志只有管理员能看，不存在把内部信息暴露给普通用户的问题。
func tailLogRaw(out string) string {
	s := strings.TrimSpace(stripCertNoise(out))
	var picks []string
	for _, ln := range strings.Split(s, "\n") {
		l := strings.ToLower(ln)
		if strings.Contains(l, "error") || strings.Contains(l, "fail") || strings.Contains(l, "invalid") ||
			strings.Contains(l, "verify") || strings.Contains(l, "timeout") || strings.Contains(l, "refused") ||
			strings.Contains(l, "denied") || strings.Contains(l, "problem") || strings.Contains(l, "unauthorized") {
			picks = append(picks, ln)
		}
	}
	if len(picks) == 0 {
		lines := strings.Split(s, "\n")
		if len(lines) > 6 {
			lines = lines[len(lines)-6:]
		}
		picks = lines
	}
	res := strings.Join(picks, " / ")
	if len(res) > 800 {
		res = res[:800] + "…"
	}
	return strings.TrimSpace(res)
}

// tailLog 只保留输出末尾一小段，方便排查又不刷屏。

// certCoverMismatch 台账里记的名字，跟证书文件里真正覆盖的名字对不上时，
// 返回一句给人看的说明和"文件里实际覆盖的那几个"。
//
// 为什么要有这个：26 年 12 月那批证书是照"申请名单"记的台账，名单里带着
// www，而 acme.sh 复用已有证书、www 当时根本没解析到本机——签是签了，
// 纸上写着两个名字，实际只覆盖一个。访客拿 www 打开就是证书不匹配的红页。
// 读不出证书文件（搬机器、手删过）就什么都不说：那种情况该修的是文件，
// 在这里吓唬人没用。
func certCoverMismatch(c SSLCert) (note string, actual []string) {
	actual = readCertDNSNames(c.CertPath)
	if len(actual) == 0 {
		return "", nil
	}
	has := map[string]bool{}
	for _, n := range actual {
		has[certNameKey(n)] = true
	}
	wanted := c.Domains
	if len(wanted) == 0 {
		wanted = []string{c.Domain}
	}
	extra := []string{}
	for _, n := range wanted {
		if !has[certNameKey(n)] {
			extra = append(extra, n)
		}
	}
	if len(extra) == 0 {
		return "", actual
	}
	shownExtra := make([]string, len(extra))
	for i, n := range extra {
		shownExtra[i] = domainDisplay(n)
	}
	shownActual := make([]string, len(actual))
	for i, n := range actual {
		shownActual[i] = domainDisplay(n)
	}
	return "台账里记着 " + strings.Join(shownExtra, "、") + "，证书文件实际只覆盖 " +
		strings.Join(shownActual, "、") + "（多半是它当时没解析到这台机器）", actual
}
