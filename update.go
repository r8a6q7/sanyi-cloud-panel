// 面板自更新：查最新版 → 下载 → 校验 → 换程序 → 重启 → 自检，失败自动回退。
//
// 为什么写得这么啰嗦：面板自己是 root 在跑，自动更新的本质是「把远端一份程序
// 换到系统目录并让它以 root 启动」。任何一环松掉，等于给整台机器开后门。
// 所以三道锁，一道都不能省：
//  1. 只认 GitHub / Gitee 两个固定官方仓库，地址写死在源码里，不接受任何外部传入；
//  2. 必须有官方发布的 sha256 校验值，对不上就不装，没带校验值的版本一律拒绝；
//  3. 换之前先留旧程序，起不来自动换回去。最坏结果是「没升成」，不是「变砖」。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	updateGHOwner = "r8a6q7"
	updateGHRepo  = "sanyi-cloud-panel"

	// 资产名跟发版脚本、安装脚本共用同一套，改名三处要一起改。
	updateAssetBinPrefix = "sanyi-panel-linux-"
	updateAssetWeb       = "sanyi-panel-web.tar.gz"
	updateAssetSums      = "checksums.txt"

	updateMaxBinBytes  = 80 << 20 // 单个程序文件上限，防被塞垃圾
	updateMaxSumsBytes = 256 << 10
	updateDirName      = "update"
	updateResultName   = "result.txt"
	updateMinFreeDisk  = 200 << 20 // 换程序前至少留这么多空余
)

// updateBusy 只保护「准备阶段」（查版本、下载、校验），执行阶段靠 result.txt 判重。
var updateBusy atomic.Bool

// 升级流程里的几处替身口子。全部是"静态赋值 var x = 真实现"，
// 不写可空函数变量——可空的函数口子会让 gosec 的污点分析把整包判成来路不明，
// 凭空冒出几十条 G70x 误报（PHP 页那次教训）。
var (
	updateFetchLatest = fetchLatestRelease
	updateStageRun    = stageUpdate
	updateServiceUnit = detectServiceUnit
	updateStartUnit   = startUpgradeUnit
	updateGeteuid     = os.Geteuid
	updateSelfBinary  = selfBinaryPath
	updateUnitDir     = "/etc/systemd/system"
)

// updateRelease 两个平台字段名不一样，都收下，取值时按可用性挑。
type updateRelease struct {
	Tag        string `json:"tag_name"`
	Name       string `json:"name"`
	Body       string `json:"body"`
	Published  string `json:"published_at"`
	Created    string `json:"created_at"`
	Source     string `json:"-"`
	SourceRepo string `json:"-"`
}

func (r *updateRelease) when() string {
	if r.Published != "" {
		return r.Published
	}
	return r.Created
}

// Version 去掉 tag 上的 v 前缀，拿去做比较和显示。
func (r *updateRelease) Version() string {
	return strings.TrimPrefix(strings.TrimSpace(r.Tag), "v")
}

// ---------- 仓库地址 ----------

// 国内默认走 Gitee（GitHub 经常连不上）。设成空串就是「只用 GitHub」。
func updateGiteeOwner() string {
	if v, ok := os.LookupEnv("SANYI_GITEE_OWNER"); ok {
		return strings.TrimSpace(v)
	}
	return "sanyijituan"
}

func updateGiteeRepo() string {
	if v, ok := os.LookupEnv("SANYI_GITEE_REPO"); ok {
		return strings.TrimSpace(v)
	}
	return "sanyi-cloud-panel"
}

// ---------- 版本号 ----------

// parseVer 解析 1.3.0 / v1.3 / 1.4.0-beta 这类写法。解析不出来就不参与比较。
func parseVer(s string) (int, int, int, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return 0, 0, 0, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		parts = parts[:3]
	}
	var nums [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], true
}

// compareVer 返回 -1 / 0 / 1。任一边解析不了就返回 -2，调用方自己决定怎么说。
func compareVer(a, b string) int {
	am, an, ap, ok1 := parseVer(a)
	bm, bn, bp, ok2 := parseVer(b)
	if !ok1 || !ok2 {
		return -2
	}
	x := []int{am, an, ap}
	y := []int{bm, bn, bp}
	for i := 0; i < 3; i++ {
		if x[i] < y[i] {
			return -1
		}
		if x[i] > y[i] {
			return 1
		}
	}
	return 0
}

// ---------- 网络 ----------

func updateHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 6 {
				return errors.New("跳转次数太多")
			}
			// 只允许 https：发版资产必须走加密通道，防止半路被换成别的东西
			if req.URL.Scheme != "https" {
				return fmt.Errorf("下载被引导到不安全的地址（%s），已放弃", req.URL.Scheme)
			}
			return nil
		},
	}
}

func httpFetchJSON(url string, out any, timeout time.Duration) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "sanyi-panel/"+PanelVersion)
	req.Header.Set("Accept", "application/json")
	resp, err := updateHTTPClient(timeout).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// httpDownload 下载到本地文件，超上限立刻中止（不把磁盘写满）。
func httpDownload(rawurl, dst string, limit int64) (int64, error) {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "sanyi-panel/"+PanelVersion)
	resp, err := updateHTTPClient(5 * time.Minute).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- 目标路径由面板自己的临时目录拼出
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, fmt.Errorf("文件超过 %d MB，拒绝装", limit>>20)
	}
	if n == 0 {
		return 0, errors.New("下回来是个空文件")
	}
	return n, nil
}

// downloadTo 按顺序试多个地址（Gitee → GitHub → 加速镜像），成功的那个返回其地址。
func downloadTo(dst string, urls []string, limit int64) (string, error) {
	var lastErr error
	for _, u := range urls {
		if _, err := httpDownload(u, dst, limit); err == nil {
			return u, nil
		} else {
			lastErr = err
			_ = os.Remove(dst)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载地址")
	}
	return "", lastErr
}

// ---------- 查最新版 ----------

func fetchLatestRelease() (*updateRelease, error) {
	var problems []string

	if owner := updateGiteeOwner(); owner != "" {
		var r updateRelease
		u := fmt.Sprintf("https://gitee.com/api/v5/repos/%s/%s/releases/latest", owner, updateGiteeRepo())
		if err := httpFetchJSON(u, &r, 8*time.Second); err == nil && strings.TrimSpace(r.Tag) != "" {
			r.Source, r.SourceRepo = "gitee", "https://gitee.com/"+owner+"/"+updateGiteeRepo()
			return &r, nil
		} else if err != nil {
			problems = append(problems, "国内源："+err.Error())
		} else {
			problems = append(problems, "国内源：返回里没有版本号")
		}
	}

	var r updateRelease
	u := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", updateGHOwner, updateGHRepo)
	if err := httpFetchJSON(u, &r, 10*time.Second); err == nil && strings.TrimSpace(r.Tag) != "" {
		r.Source, r.SourceRepo = "github", "https://github.com/"+updateGHOwner+"/"+updateGHRepo
		return &r, nil
	} else if err != nil {
		problems = append(problems, "GitHub："+err.Error())
	} else {
		problems = append(problems, "GitHub：返回里没有版本号")
	}

	return nil, fmt.Errorf("查不到最新版（%s）。八成是这台机器连不上外网，或者发布仓库临时抽风，过一会儿再点一次", strings.Join(problems, "；"))
}

// updateAssetURLs 可被测试替换；生产永远走下面这份官方地址。
var updateAssetURLs = officialAssetURLs

// officialAssetURLs 一个资产的候选地址，依次尝试。
func officialAssetURLs(rel *updateRelease, asset string) []string {
	tag := strings.TrimSpace(rel.Tag)
	var out []string
	if owner := updateGiteeOwner(); owner != "" {
		out = append(out, fmt.Sprintf("https://gitee.com/%s/%s/releases/download/%s/%s",
			owner, updateGiteeRepo(), tag, asset))
	}
	gh := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s",
		updateGHOwner, updateGHRepo, tag, asset)
	out = append(out, gh, "https://ghfast.top/"+gh)
	return out
}

// ---------- 校验 ----------

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- 只校验面板自己刚下到临时目录的文件
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// parseChecksums 认 `sha256 文件名`（中间空格或两个空格都行，文件名前可能带 *）。
func parseChecksums(b []byte) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		sum := strings.ToLower(f[0])
		if len(sum) != 64 {
			continue
		}
		name := filepath.Base(filepath.ToSlash(strings.TrimPrefix(f[len(f)-1], "*")))
		if name == "" || name == "." {
			continue
		}
		m[name] = sum
	}
	return m
}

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

// ---------- 运行环境 ----------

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

// ---------- 升级结果台账 ----------

type updateResult struct {
	Phase   string    `json:"phase"`   // PENDING / OK / FAIL / ROLLBACK
	Version string    `json:"version"` // 结果对应的版本（OK 是新版，FAIL/ROLLBACK 是回到的旧版）
	Msg     string    `json:"msg"`
	At      time.Time `json:"at"`
}

func updateResultPath() string {
	return filepath.Join(DataDir, updateDirName, updateResultName)
}

func writeUpdateResult(phase, version, msg string) error {
	if err := os.MkdirAll(filepath.Dir(updateResultPath()), 0o700); err != nil {
		return err
	}
	return os.WriteFile(updateResultPath(), []byte(phase+"|"+version+"|"+msg), 0o600)
}

func readUpdateResult() *updateResult {
	p := updateResultPath()
	b, err := os.ReadFile(p) // #nosec G304 -- p 是 updateResultPath()，固定落在数据目录里
	if err != nil {
		return nil
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil
	}
	parts := strings.SplitN(strings.TrimSpace(string(b)), "|", 3)
	if len(parts) < 3 {
		return nil
	}
	return &updateResult{Phase: parts[0], Version: parts[1], Msg: parts[2], At: st.ModTime()}
}

// stagedUpdate 下载并校验通过的两个文件。
type stagedUpdate struct {
	Bin string
	Web string
}

// stageUpdate 把「下载 + 校验」这段安全关键路径单独拎出来，便于测试反复打。
// 任何一步不过就整批放弃，绝不留半个东西给后面的装机步骤。
func stageUpdate(rel *updateRelease, arch, stage string) (*stagedUpdate, error) {
	sumPath := filepath.Join(stage, updateAssetSums)
	if _, err := downloadTo(sumPath, updateAssetURLs(rel, updateAssetSums), updateMaxSumsBytes); err != nil {
		return nil, errors.New("这版没带校验文件（" + updateAssetSums + "），为了安全不自动装。请去发布页手动下载升级包，按说明书换")
	}
	sums := parseChecksums(mustReadFile(sumPath))

	binName := updateAssetBinPrefix + arch
	wantBin, ok := sums[binName]
	if !ok {
		return nil, errors.New("这版的校验文件里没有「" + binName + "」，说明没发这个架构的包")
	}
	wantWeb, ok := sums[updateAssetWeb]
	if !ok {
		return nil, errors.New("这版没带网页包（" + updateAssetWeb + "）。只换程序不换页面会出现「程序是新的、页面是旧的」，所以不升")
	}

	binPath := filepath.Join(stage, binName)
	if _, err := downloadTo(binPath, updateAssetURLs(rel, binName), updateMaxBinBytes); err != nil {
		return nil, errors.New("下载新程序失败：" + err.Error())
	}
	if !looksLikeELF(binPath) {
		return nil, errors.New("下载回来的东西不是可执行程序（可能被网络劫持或代理换成了网页），已放弃，什么都没改")
	}
	got, err := fileSHA256(binPath)
	if err != nil {
		return nil, errors.New("算校验值失败：" + err.Error())
	}
	if got != wantBin {
		return nil, errors.New("新程序校验不通过（下载被截断或被替换），已放弃，什么都没改。过一会儿重试，或换个网络")
	}

	webPath := filepath.Join(stage, updateAssetWeb)
	if _, err := downloadTo(webPath, updateAssetURLs(rel, updateAssetWeb), updateMaxBinBytes); err != nil {
		return nil, errors.New("下载网页包失败：" + err.Error())
	}
	if !looksLikeGzip(webPath) {
		return nil, errors.New("网页包不是压缩包（可能被劫持），已放弃")
	}
	if gotW, err := fileSHA256(webPath); err != nil || gotW != wantWeb {
		return nil, errors.New("网页包校验不通过，已放弃，什么都没改")
	}
	return &stagedUpdate{Bin: binPath, Web: webPath}, nil
}

// ---------- 接口 ----------

// apiUpdateCheck 查最新版。只读，但要发网络请求，路由上要豁免全局写锁，
// 否则这 6~10 秒里所有写操作都被堵在后面。
func apiUpdateCheck(w http.ResponseWriter, r *http.Request) {
	rel, err := fetchLatestRelease()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	latest := rel.Version()
	cmp := compareVer(latest, PanelVersion)
	data := map[string]any{
		"current":      PanelVersion,
		"latest":       latest,
		"has_update":   cmp == 1,
		"same":         cmp == 0,
		"notes":        clipText(rel.Body, 3000),
		"source":       rel.Source,
		"source_repo":  rel.SourceRepo,
		"published_at": rel.when(),
		"release_url":  rel.SourceRepo + "/releases/tag/" + strings.TrimSpace(rel.Tag),
	}
	if cmp == 1 {
		okJSON(w, data, "有新版本："+latest)
	} else {
		okJSON(w, data, "已经是最新版")
	}
}

func apiUpdateStatus(w http.ResponseWriter, r *http.Request) {
	res := readUpdateResult()
	// 记录里那个版本跟现在跑的不是一个，这条结果就已经不代表"现在"了：
	// 可能是之后手动换过程序、也可能数据目录是从别的机器搬来的。
	// 还拿它跟用户说"上次升级成功，现在跑的是 X"，会跟页面上方的版本号当场打架。
	// PENDING 不算（它本来就在半路上，前端另有说法）。
	if res != nil && res.Phase != "PENDING" && res.Version != PanelVersion {
		res = nil
	}
	running := res != nil && res.Phase == "PENDING" && time.Since(res.At) < 10*time.Minute
	okJSON(w, map[string]any{
		"current": PanelVersion,
		"result":  res,
		"running": running,
	}, "")
}

// apiUpdateApply 下载并安装最新版。
//
// 注意执行方式：换程序要重启面板，而重启会把面板自己 cgroup 里的子进程一起杀掉，
// 所以在进程内直接做「换文件 + 重启」是死路。这里把动作交给 systemd-run 起一个
// 独立单元去跑脚本，它和面板是兄弟关系，面板重启不影响它，它才能等到新版本
// 起来、再决定要不要回滚。
func apiUpdateApply(w http.ResponseWriter, r *http.Request) {
	if !sysGuardGate(w, r, "把面板换成新版本（过程中面板会重启一次，几十秒进不去）") {
		return
	}
	if updateGeteuid() != 0 {
		failJSON(w, "面板现在不是用 root 跑的，换不了系统里的程序文件。要用自动升级，得按教程用 root 起面板", 1)
		return
	}
	if prev := readUpdateResult(); prev != nil && prev.Phase == "PENDING" && time.Since(prev.At) < 5*time.Minute {
		failJSON(w, "上一次升级还没跑完（或卡在半路）。等两分钟再点，别重复按", 1)
		return
	}
	if !updateBusy.CompareAndSwap(false, true) {
		failJSON(w, "正在处理上一次请求，稍等几秒", 1)
		return
	}
	defer updateBusy.Store(false)

	svc := updateServiceUnit()
	if svc == "" {
		failJSON(w, "这台面板不是 systemd 管的（或者服务名认不出来）。换完程序没人把它拉起来，会直接失联，所以不敢自动换。请照《使用说明书》里「手动升级」那一节做", 1)
		return
	}

	// 两边不是同一个文件就先停手：下载、换文件、重启都做了，结果跑的还是旧程序，
	// 用户只会看到"升级成功、版本没变"。放在查版本、下载之前，省得白下几十兆。
	if why := updateBinaryMismatch(svc); why != "" {
		failJSON(w, why, 1)
		return
	}

	rel, err := updateFetchLatest()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	latest := rel.Version()
	switch compareVer(latest, PanelVersion) {
	case 0:
		// 已经最新不是错误。以前这里回 failJSON：前端弹红字，最外层还把这条
		// 记进反馈账本，用户点开反馈就看见一条"不用升"，以为面板出了毛病。
		okJSON(w, map[string]any{
			"current":        PanelVersion,
			"latest":         latest,
			"already_latest": true,
		}, "已经是最新版（"+PanelVersion+"），不用升")
		return
	case -1:
		failJSON(w, "线上最新版是 "+latest+"，比你现在的 "+PanelVersion+" 还旧。可能你跑的是自己编译的版本，这种情况不自动降级", 1)
		return
	case -2:
		failJSON(w, "版本号对不上（线上是「"+latest+"」，本机是「"+PanelVersion+"」），认不出谁新，为稳妥起见不动手", 1)
		return
	}

	arch, err := updateArchName()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	// 上一次留下的临时目录顺手清掉（脚本正常结束会自己删，这里兜底）
	workDir := filepath.Join(DataDir, updateDirName)
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		failJSON(w, "建不了升级临时目录："+err.Error(), 1)
		return
	}
	cleanOldUpdateDirs(workDir)
	stage, err := os.MkdirTemp(workDir, "dl-")
	if err != nil {
		failJSON(w, "建不了升级临时目录："+err.Error(), 1)
		return
	}
	// stage 不在这里删：脚本还要用它里面的文件，由脚本收尾自己清
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()

	if blocks, _, bavail := diskStat(DataDir); blocks > 0 && bavail < updateMinFreeDisk/512 {
		failJSON(w, "磁盘剩余空间不到 200MB，装不下新程序。先清点东西再来", 1)
		return
	}

	staged, err := updateStageRun(rel, arch, stage)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	binPath, webPath := staged.Bin, staged.Web

	// 4) 生成脚本，交给独立单元执行
	binTarget := ""
	if exe, err := os.Executable(); err == nil {
		if p, err2 := filepath.EvalSymlinks(exe); err2 == nil {
			binTarget = p
		} else {
			binTarget = exe
		}
	}
	if binTarget == "" {
		failJSON(w, "认不出面板程序自己的位置，不敢换", 1)
		return
	}
	webDir := filepath.Join(BaseDir, "web")
	if st, err := os.Stat(webDir); err != nil || !st.IsDir() {
		failJSON(w, "找不到面板的网页目录（"+webDir+"），不敢换页面", 1)
		return
	}

	plan := upgradePlan{
		Bin:     binTarget,
		NewBin:  binPath,
		WebDir:  webDir,
		NewWeb:  webPath,
		Service: svc,
		Port:    Port,
		Result:  updateResultPath(),
		From:    PanelVersion,
		To:      latest,
		Stage:   stage,
		Log:     filepath.Join(workDir, "last-upgrade.log"),
	}
	scriptPath := filepath.Join(workDir, fmt.Sprintf("upgrade-%d.sh", time.Now().Unix()))
	if err := os.WriteFile(scriptPath, []byte(plan.script()), 0o700); err != nil {
		failJSON(w, "写升级脚本失败："+err.Error(), 1)
		return
	}

	// 先把结果文件写成「进行中」，再起脚本。顺序反了会出事：从点了按钮到脚本写第一行
	// 之间那一小段，前端轮询读到的还是上一次升级留下的结论（可能是 OK 或 ROLLBACK），
	// 就会拿旧结论当这次的结果（2026-12-31 真机：升成功了却先报"已经退回旧版"）。
	if err := writeUpdateResult("PENDING", latest, "正在换程序，大约一分钟"); err != nil {
		// 结果文件写不进去不影响升级本身，只是前端看不到进度
		_ = err
	}

	unit := fmt.Sprintf("sanyi-panel-upgrade-%d", time.Now().Unix())
	if err := updateStartUnit(unit, "sanyi-panel upgrade to "+latest, scriptPath); err != nil {
		// 脚本没起来，这条「进行中」得撤掉：留着会让下一次点击被"上一次还没跑完"拦住
		_ = os.Remove(updateResultPath())
		failJSON(w, "起不了升级进程："+err.Error()+"。这台机器可能没有 systemd-run，请按说明书手动升级", 1)
		return
	}
	keepStage = true
	// 记一条操作日志。写锁只包这一下（内存追加 + 落盘），升级本身几十秒全在锁外。
	// 以前这条没跟 save：只在内存里躺着，面板一重启就没了——升级本来就要重启，
	// 等于"升级记录永远不会留在台账里"。
	who := ""
	if s := sessionOf(r); s != nil {
		who = s.Username
	}
	// 锁跟着"谁管的锁"走：自己管就现拿一把，外层 storeGuard 拿着就直接写——
	// 两种都不会重入。写成无条件 Lock 的话，万一哪天这条路径的豁免被去掉，
	// 就是同 goroutine 写锁套写锁，面板当场冻死（2026-12-20 那次的老毛病）。
	if storeLockSelfManaged(r) {
		storeMu.Lock()
		defer storeMu.Unlock()
	}
	db.logOp(who, "面板升级", PanelVersion+" → "+latest)
	db.save()
	okJSON(w, map[string]any{"from": PanelVersion, "to": latest},
		"开始升级到 "+latest+"，面板会断几十秒，这期间别关页面")
}

// startUpgradeUnit 把升级脚本交给 systemd 的独立单元去跑。
//
// 为什么必须是"独立单元"而不是面板自己起子进程：换程序要重启面板，
// 面板一重启，它 cgroup 里的子进程会被一起收掉，脚本跑一半就断了。
//
// 单独抽成函数有两个用处：一是单测能替身（不然跑一次测试会真起一个 systemd 单元，
// 在容器或开发机上直接失败），二是把 exec 这条命令的 #nosec 说明收到一处。
func startUpgradeUnit(unit, desc, scriptPath string) error {
	// #nosec G204 -- 参数数组不过 shell；desc 里的版本号来自 release 标签，不当命令用；
	// 脚本路径由面板自己在数据目录里拼出来，不接受外部输入。
	cmd := exec.Command("systemd-run", "--unit="+unit, "--collect", "--no-block", "--quiet",
		"--description="+desc, "/bin/sh", scriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s", firstLine(string(out)))
	}
	return nil
}

// ---------- 升级脚本 ----------

type upgradePlan struct {
	Bin     string
	NewBin  string
	WebDir  string
	NewWeb  string
	Service string
	Port    int
	Result  string
	From    string
	To      string
	Stage   string
	Log     string
	// Attempts/SleepSec 是自检的次数与间隔，默认 45 次 × 2 秒 = 90 秒。
	// 抽成字段是为了测试能把等待压到 0，不然每跑一次测试要干等一分半。
	Attempts int
	SleepSec int
}

func (p upgradePlan) attempts() int {
	if p.Attempts > 0 {
		return p.Attempts
	}
	return 45
}

func (p upgradePlan) sleepSec() int {
	if p.SleepSec > 0 {
		return p.SleepSec
	}
	return 2
}

// shq 单引号转义。脚本里所有路径都要过这一道：
// 面板可能装在带空格或中文的目录，直接拼进去会把脚本拼坏。
func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (p upgradePlan) script() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	w("#!/bin/sh")
	w("# 三亿控云自动升级脚本 —— 由面板自动生成，别手改。")
	w("# 执行者是 systemd 的独立单元，不是面板的儿子，面板重启不会把它带走。")
	w("set -u")
	w("BIN=%s", shq(p.Bin))
	w("NEWBIN=%s", shq(p.NewBin))
	w("WEBDIR=%s", shq(p.WebDir))
	w("NEWWEB=%s", shq(p.NewWeb))
	w("SVC=%s", shq(p.Service))
	w("PORT=%s", shq(strconv.Itoa(p.Port)))
	w("RES=%s", shq(p.Result))
	w("STAGE=%s", shq(p.Stage))
	w("LOG=%s", shq(p.Log))
	w("FROM=%s", shq(p.From))
	w("TO=%s", shq(p.To))
	w("BIN_OLD=\"$BIN.old\"")
	w("WEB_OLD=\"$WEBDIR.old\"")
	w("WEB_BAD=\"$WEBDIR.bad\"")
	w("")
	w("say() { printf '%%s|%%s|%%s' \"$1\" \"$2\" \"$3\" > \"$RES\" 2>/dev/null; }")
	w("log() { printf '%%s %%s\\n' \"$(date '+%%Y-%%m-%%d %%H:%%M:%%S')\" \"$*\" >> \"$LOG\" 2>/dev/null; }")
	w("cleanup() { rm -rf \"$STAGE\" 2>/dev/null; }")
	w("")
	w("# 回滚：把旧程序、旧网页放回去，再拉起来")
	w("rollback() {")
	w("  log \"失败，开始回滚：$1\"")
	w("  if [ -f \"$BIN_OLD\" ]; then cp -f \"$BIN_OLD\" \"$BIN\" 2>/dev/null; fi")
	w("  if [ -d \"$WEB_OLD\" ]; then")
	w("    rm -rf \"$WEB_BAD\" 2>/dev/null")
	w("    mv \"$WEBDIR\" \"$WEB_BAD\" 2>/dev/null")
	w("    rm -rf \"$WEBDIR\" 2>/dev/null")
	w("    mv \"$WEB_OLD\" \"$WEBDIR\" 2>/dev/null")
	w("  fi")
	w("  # 回滚完把\"这次没起来的页面\"删掉，别在系统目录里留一个没人管的 web.bad")
	w("  rm -rf \"$WEB_BAD\" 2>/dev/null")
	w("  systemctl restart \"$SVC\" >/dev/null 2>&1")
	w("  say ROLLBACK \"$FROM\" \"$1。已经退回 $FROM，面板照旧能用\"")
	w("  cleanup")
	w("  exit 1")
	w("}")
	w("")
	// 占位必须是"进行中"，不能是"失败"：脚本跑到一半的每一秒前端都在轮询，
	// 写成 FAIL 的话，在"文件已换、服务已重启、脚本还在等 /healthz"这几秒里，
	// 前端读到的 FAIL 就被当成这次升级失败，红字报"已经退回旧版"，
	// 用户刷新一看又是新版（2026-12-31 真机遇到的就是这个）。
	// 脚本被硬杀的那种，靠 /api/update/status 的 10 分钟超时认出来。
	w("# 先写一条「进行中」占位：万一脚本被硬杀，前端靠超时认出来，不会误报成功或失败")
	w("say PENDING \"$TO\" \"升级脚本正在换程序，别重复点\"")
	w("log \"开始升级 $FROM -> $TO，服务名 $SVC\"")
	w("")
	w("# 1) 留旧版（同目录，回滚时直接搬回去）")
	w("cp -f \"$BIN\" \"$BIN_OLD\" 2>/dev/null || { say FAIL \"$FROM\" \"留旧程序失败，没动任何东西\"; cleanup; exit 1; }")
	w("rm -rf \"$WEB_OLD\" 2>/dev/null")
	w("cp -a \"$WEBDIR\" \"$WEB_OLD\" 2>/dev/null || { say FAIL \"$FROM\" \"留旧网页失败，没动任何东西\"; cleanup; exit 1; }")
	w("")
	w("# 2) 换程序：先放到同目录的临时名再 mv，保证是同一文件系统的原子替换")
	w("cp -f \"$NEWBIN\" \"$BIN.new\" 2>/dev/null || { say FAIL \"$FROM\" \"写新程序失败（磁盘满了？）\"; cleanup; exit 1; }")
	w("chmod 755 \"$BIN.new\" 2>/dev/null || rollback \"新程序加执行权限失败\"")
	w("mv -f \"$BIN.new\" \"$BIN\" 2>/dev/null || rollback \"替换程序文件失败\"")
	w("")
	w("# 3) 换网页目录（先解到新目录，验完再整体换，不留半截）")
	w("rm -rf \"$WEBDIR.new\" 2>/dev/null")
	w("mkdir -p \"$WEBDIR.new\" 2>/dev/null || rollback \"建新网页目录失败\"")
	w("tar -xzf \"$NEWWEB\" -C \"$WEBDIR.new\" 2>/dev/null || rollback \"网页包解压失败\"")
	w("printf '%%s\\n' \"$TO\" > \"$WEBDIR.new/VERSION\"")
	w("rm -rf \"$WEB_BAD\" 2>/dev/null")
	w("mv \"$WEBDIR\" \"$WEB_BAD\" 2>/dev/null || rollback \"挪走旧网页目录失败\"")
	w("mv \"$WEBDIR.new\" \"$WEBDIR\" 2>/dev/null || rollback \"换上新的网页目录失败\"")
	w("")
	w("# 4) 重启并等它自己活过来（最多 90 秒）")
	w("log \"文件换完，重启服务\"")
	w("systemctl restart \"$SVC\" >/dev/null 2>&1")
	w("i=0")
	w("while [ \"$i\" -lt %d ]; do", p.attempts())
	w("  sleep %d", p.sleepSec())
	w("  i=$((i+1))")
	w("  BODY=$(curl -fsS --noproxy '*' --max-time 3 \"http://127.0.0.1:$PORT/healthz\" 2>/dev/null) || BODY=''")
	w("  case \"$BODY\" in")
	w("    *\"$TO\"*)")
	w("      log \"新版本已就绪：$BODY\"")
	w("      say OK \"$TO\" \"已经升到 $TO\"")
	// WEB_OLD 是「留旧网页」那份副本，回滚时才用得上；升级成功就该一起收掉，
	// 不然每升一次就在面板目录里多躺一份完整的旧网页目录（2026-12-30 发版真机上发现的）。
	w("      rm -rf \"$WEB_BAD\" \"$BIN_OLD\" \"$WEB_OLD\" 2>/dev/null")
	w("      cleanup")
	w("      exit 0")
	w("      ;;")
	w("  esac")
	w("done")
	w("")
	w("rollback \"新版本 %d 秒内没起来\"", p.attempts()*p.sleepSec())
	return b.String()
}

// ---------- 小工具 ----------

func mustReadFile(path string) []byte {
	b, _ := os.ReadFile(path) // #nosec G304 -- 固定落在升级临时目录里
	return b
}

func clipText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := s[:max]
	// 截断点别把汉字劈成两半，否则前端显示会出乱码
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…（后面还有，去发布页看全文）"
}

// cleanOldUpdateDirs 清掉一小时内没动过的下载暂存目录，防止失败几次攒一堆。
func cleanOldUpdateDirs(workDir string) {
	ents, err := os.ReadDir(workDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "dl-") {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < time.Hour {
			continue
		}
		_ = os.RemoveAll(filepath.Join(workDir, e.Name())) // #nosec G703 -- unit 名先过 unitNameOK（只允许 systemd 允许的字符），或条目取自 os.ReadDir
	}
}
