// 证书自动申请与续期：不自己实现 ACME 协议，全部调用 acme.sh。
// 安全口径：域名等用户输入一律作为独立参数传给进程，绝不拼进 shell 命令串。
package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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
	c := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- 已人工复核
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

// findAcmeBin 按顺序找 acme.sh：运行用户家目录、root 家目录、PATH。
func findAcmeBin() string {
	candidates := []string{}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".acme.sh", "acme.sh"))
	}
	candidates = append(candidates, "/root/.acme.sh/acme.sh")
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

func isExecutable(p string) bool {
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return fi.Mode()&0o111 != 0
	}
	return false
}

// ensureAcmeBin 找不到就用官方脚本装一次；安装命令是写死的，不含任何用户输入。
func ensureAcmeBin() (string, error) {
	if p := findAcmeBin(); p != "" {
		return p, nil
	}
	// 固定命令：下载官方安装脚本并执行；acme.sh 安装时会自己装好每日自动续期的 cron。
	install := "curl -fsSL https://get.acme.sh | sh"
	out := runCmdTimeout(install, acmeOtherTimeout)
	if p := findAcmeBin(); p != "" {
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
	return filepath.Join(DataDir, "ssl", strings.ToLower(domain))
}

// issueCertificate 走完整流程：申请 -> 安装证书到固定位置 -> 读证书信息 -> 更新台账。
// 失败时返回给人看的中文原因，不甩 acme.sh 英文原文。
// issueCertificateFiles 只负责跑 acme 签发、把文件装到固定路径、读证书信息，
// 不碰台账。拆出来是因为签发要连外网、跑十几到几十秒——这段时间必须放在
// 全局锁外面，不然申请证书期间整个面板都转圈。记账由调用方持锁做。
func issueCertificateFiles(domain, email string) (*SSLCert, error) {
	domain = strings.TrimSpace(domain)
	// 中文域名先转 ASCII：acme.sh 和证书里都只认 xn-- 形态。
	// 转不了就原样往下走，让 validDomain 去报错，别在这儿改错误措辞。
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		return nil, fmt.Errorf("域名不合法：%s", domain)
	}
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
	issueArgs := []string{"--issue", "-d", domain, "-w", webroot,
		"--keylength", acmeKeyType, "--server", "letsencrypt"}
	if email != "" {
		issueArgs = append(issueArgs, "--accountemail", email)
	}
	out, code, err := runArgs(bin, issueArgs, acmeIssueTimeout)
	if err != nil {
		// 已签发过、证书仍有效时 acme.sh 返回非零提示“无需重复申请”，可继续走安装步骤
		if !strings.Contains(out, "Skip, Next renewal time") && !strings.Contains(out, "Cert exists") {
			return nil, fmt.Errorf("%s：%s", acmeHumanHint(out), tailLog(out))
		}
	}
	if code == -1 {
		return nil, fmt.Errorf("申请超时了，多半是 80 端口连不上，先确认安全组放行了 80 端口")
	}

	// 2) 安装到面板统一管理的固定路径
	dir := sslDirFor(domain)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("证书目录建不起来：%s", dir)
	}
	fullchain := filepath.Join(dir, "fullchain.pem")
	key := filepath.Join(dir, "key.pem")
	installArgs := []string{"--install-cert", "-d", domain, "--ecc",
		"--fullchain-file", fullchain, "--key-file", key}
	if out2, _, err2 := runArgs(bin, installArgs, acmeOtherTimeout); err2 != nil {
		return nil, fmt.Errorf("证书文件没装上：%s", acmeHumanHint(out2))
	}

	// 3) 读证书真实信息
	issuer, validFrom, validTo, err := readCertMeta(fullchain)
	if err != nil {
		return nil, fmt.Errorf("证书读不出来：%s", err)
	}
	cert := SSLCert{
		Domain:    domain,
		Issuer:    issuer,
		ValidFrom: validFrom,
		ValidTo:   validTo,
		Status:    certStatusByExpiry(validTo),
		CertPath:  fullchain,
		KeyPath:   key,
		Remark:    "acme.sh 自动申请",
		CreatedAt: now(),
	}
	upsertCert(&cert)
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
	if err := renewCertificateFiles(domain, force); err != nil {
		return err
	}
	return upsertRenewedCert(domain)
}

// upsertRenewedCert 续期之后把新证书信息记进台账（读文件，很快，调用方持锁）。
func upsertRenewedCert(domain string) error {
	fullchain := filepath.Join(sslDirFor(domain), "fullchain.pem")
	key := filepath.Join(sslDirFor(domain), "key.pem")
	if issuer, vf, vt, err := readCertMeta(fullchain); err == nil {
		upsertCert(&SSLCert{
			Domain: domain, Issuer: issuer, ValidFrom: vf, ValidTo: vt,
			Status: certStatusByExpiry(vt), CertPath: fullchain, KeyPath: key,
			Remark: "acme.sh 续期", CreatedAt: now(),
		})
	}
	return nil
}

// renewCertificateFiles 只跑 acme 续期和装文件，不记账——慢的一半放在锁外。
func renewCertificateFiles(domain string, force bool) error {
	domain = strings.TrimSpace(domain)
	if ascii, derr := domainToASCII(domain); derr == nil && ascii != "" {
		domain = ascii
	}
	if !validDomain(domain) {
		return fmt.Errorf("域名不合法：%s", domain)
	}
	bin, err := ensureAcmeBin()
	if err != nil {
		return err
	}
	args := []string{"--renew", "-d", domain, "--ecc"}
	if force {
		args = append(args, "--force")
	}
	out, code, err := runArgs(bin, args, acmeIssueTimeout)
	if err != nil && code != 0 {
		return fmt.Errorf("%s：%s", acmeHumanHint(out), tailLog(out))
	}
	// 续期后重新安装到固定路径，保证文件是最新的
	fullchain := filepath.Join(sslDirFor(domain), "fullchain.pem")
	key := filepath.Join(sslDirFor(domain), "key.pem")
	if out2, _, err2 := runArgs(bin, []string{"--install-cert", "-d", domain, "--ecc",
		"--fullchain-file", fullchain, "--key-file", key}, acmeOtherTimeout); err2 != nil {
		return fmt.Errorf("新证书没装上：%s", acmeHumanHint(out2))
	}
	return nil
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
	return c.Issuer.CommonName,
		c.NotBefore.Format("2006-01-02 15:04:05"),
		c.NotAfter.Format("2006-01-02 15:04:05"), nil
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
	case strings.Contains(s, "no valid ip") || strings.Contains(s, "not resolve") ||
		strings.Contains(s, "dns") || strings.Contains(s, "nxdomain"):
		return "域名解析有问题：到域名管理里确认 A 记录指向了这台服务器的公网 IP，改完等几分钟再试"
	case strings.Contains(s, "unauthorized"):
		return "验证没通过，多半是域名没解析对，或 80 端口外面访问不到"
	case strings.Contains(s, "nginx") || strings.Contains(s, "webroot"):
		return "验证目录访问不到，确认网站在 80 端口正常打开后再申请"
	default:
		return "证书没申请成功，按「安全组放行 80 → 域名解析到本机 → 再试一次」的顺序排查"
	}
}

// tailLog 只保留输出末尾一小段，方便排查又不刷屏。
func tailLog(out string) string {
	out = strings.TrimSpace(out)
	if len(out) > 300 {
		out = "…" + out[len(out)-300:]
	}
	return strings.ReplaceAll(out, "\n", " ")
}
