package panel

// 装一个新的 PHP 版本：面板里点一下，从头装好并起起来。
//
// 为什么要有：建站时要选 PHP 版本，可选的那几个是 scanPHPVersions 探出来的——
// 机器上没装的版本，下拉里根本不会出现。以前想装只能 SSH 进去背包名，
// 新手连 php-fpm 叫什么都不知道。
//
// 三条硬规矩，跟装扩展那一套一个口径：
//  1. 只用机器现有的软件源，**绝不替用户加第三方源**。加错源会把系统默认 PHP 换掉，
//     连带整机所有 PHP 站一起挂。源里没有就如实说，把命令给出去让人自己决定。
//  2. 装包是后台任务，分步进度、结果落盘。页面关了、面板重启了，回来还能看到做到哪一步。
//  3. 装完不算完，必须真扫到 FPM socket 才算成——"包装上了但服务没起来"太常见，
//     那时候建站还是会白屏，等于没装。

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 四步。第二步可能跑好几分钟，页面上要显示已经跑了多久，
// 不能只给个转圈让人以为卡死了。
var phpInstallStepDefs = []struct{ Key, Title string }{
	{"check", "先问软件源里有没有这个版本"},
	{"install", "下载安装（最慢的一步，几分钟）"},
	{"start", "把 php-fpm 启起来"},
	{"verify", "确认真的能用了"},
}

// phpCand 一个候选版本：既能表示"已经装了"，也能表示"源里有、能装"。
type phpCand struct {
	Version   string   `json:"version"`
	Installed bool     `json:"installed"`
	Running   bool     `json:"running"`
	Available bool     `json:"available"`
	Source    string   `json:"source"`             // installed / apt / dnf / yum
	Packages  []string `json:"packages,omitempty"` // 装它要装的包，页面上可以摊开给人看
	Note      string   `json:"note,omitempty"`
}

type phpInstallStep struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
	At    string `json:"at,omitempty"`
}

type phpInstallJob struct {
	mu         sync.Mutex
	running    bool
	version    string
	stage      string
	step       int
	steps      []phpInstallStep
	ok         int // 1 成 / -1 败 / 0 还没结果
	fail       string
	startedAt  string
	finishedAt string
	taskID     string
	pkgs       []string
	socket     string // 装成功后探到的 socket，结果卡片直接显示
}

var phpInstall = &phpInstallJob{}

// 落盘用的结构。只存跨进程还有意义的东西。
type phpInstallFile struct {
	TaskID     string           `json:"task_id"`
	Running    bool             `json:"running"`
	Version    string           `json:"version"`
	Stage      string           `json:"stage"`
	Step       int              `json:"step"`
	Steps      []phpInstallStep `json:"steps"`
	OK         int              `json:"ok"`
	Fail       string           `json:"fail,omitempty"`
	StartedAt  string           `json:"started_at,omitempty"`
	FinishedAt string           `json:"finished_at,omitempty"`
	Pkgs       []string         `json:"pkgs,omitempty"`
	Socket     string           `json:"socket,omitempty"`
}

const phpInstallFileName = "php_install.json"

var phpPersistMu sync.Mutex

func phpInstallPath() string { return filepath.Join(DataDir, phpInstallFileName) }

func newPHPInstallSteps() []phpInstallStep {
	out := make([]phpInstallStep, 0, len(phpInstallStepDefs))
	for _, d := range phpInstallStepDefs {
		out = append(out, phpInstallStep{Key: d.Key, Title: d.Title, State: stepWait})
	}
	return out
}

func (j *phpInstallJob) persist() {
	j.mu.Lock()
	f := phpInstallFile{
		TaskID:     j.taskID,
		Running:    j.running,
		Version:    j.version,
		Stage:      j.stage,
		Step:       j.step,
		Steps:      append([]phpInstallStep(nil), j.steps...),
		OK:         j.ok,
		Fail:       j.fail,
		StartedAt:  j.startedAt,
		FinishedAt: j.finishedAt,
		Pkgs:       append([]string(nil), j.pkgs...),
		Socket:     j.socket,
	}
	j.mu.Unlock()

	phpPersistMu.Lock()
	defer phpPersistMu.Unlock()
	buf, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return
	}
	tmp := phpInstallPath() + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil { // #nosec G304 -- 路径由面板自己拼
		return
	}
	_ = os.Rename(tmp, phpInstallPath())
}

// loadPHPInstall 启动时把上次的状态读回来。读坏了就当没有，不能因为一个坏文件起不来。
func loadPHPInstall() {
	buf, err := os.ReadFile(phpInstallPath()) // #nosec G304 -- 面板自己的数据目录
	if err != nil {
		return
	}
	var f phpInstallFile
	if json.Unmarshal(buf, &f) != nil {
		return
	}
	phpInstall.mu.Lock()
	phpInstall.taskID = f.TaskID
	phpInstall.version = f.Version
	phpInstall.stage = f.Stage
	phpInstall.step = f.Step
	phpInstall.steps = f.Steps
	phpInstall.ok = f.OK
	phpInstall.fail = f.Fail
	phpInstall.startedAt = f.StartedAt
	phpInstall.finishedAt = f.FinishedAt
	phpInstall.pkgs = f.Pkgs
	phpInstall.socket = f.Socket
	// 上次没跑完就退出（升级重启最常见）：不能装作还在跑，标成失败让人重来
	interrupted := f.Running
	if interrupted {
		phpInstall.running = false
		phpInstall.ok = -1
		phpInstall.fail = "上次装到一半面板重启了，这一步没做完。再点一次「装这个版本」会接着装，已经装好的包不会重下。"
		phpInstall.finishedAt = now()
		for i := range phpInstall.steps {
			if phpInstall.steps[i].State == stepRun {
				phpInstall.steps[i].State = stepFail
				phpInstall.steps[i].Note = "面板重启，这一步中断了"
			}
		}
	}
	phpInstall.mu.Unlock()

	if interrupted {
		// 同步写一次：启动阶段写个小文件不费事，用 goroutine 反而会在
		// 程序刚起来时和数据目录的初始化抢着读，得不偿失。注意必须出了锁再写，
		// persist 自己也要拿这把锁，抱着锁调用就是自己等自己。
		phpInstall.persist()
	}
}

func (j *phpInstallJob) begin(ver string, pkgs []string) bool {
	j.mu.Lock()
	if j.running {
		j.mu.Unlock()
		return false
	}
	j.running = true
	j.version = ver
	j.stage = "准备中"
	j.step = 1
	j.steps = newPHPInstallSteps()
	j.ok = 0
	j.fail = ""
	j.startedAt = now()
	j.finishedAt = ""
	j.taskID = randomToken()
	j.pkgs = pkgs
	j.socket = ""
	if len(j.steps) > 0 {
		j.steps[0].State = stepRun
		j.steps[0].At = j.startedAt
	}
	j.mu.Unlock()
	j.persist()
	return true
}

// setStep 推进到第几步。前面还在跑的步骤一并收成"成了"。
func (j *phpInstallJob) setStep(step int, stage string) {
	j.mu.Lock()
	j.step = step
	j.stage = stage
	for i := range j.steps {
		if j.steps[i].State == stepRun {
			j.steps[i].State = stepOK
			if j.steps[i].At == "" {
				j.steps[i].At = now()
			}
		}
	}
	if step >= 1 && step <= len(j.steps) && j.steps[step-1].State != stepOK {
		j.steps[step-1].State = stepRun
		j.steps[step-1].At = now()
	}
	j.mu.Unlock()
	j.persist()
}

func (j *phpInstallJob) markStep(step int, state, note string) {
	j.mu.Lock()
	if step >= 1 && step <= len(j.steps) {
		j.steps[step-1].State = state
		j.steps[step-1].Note = note
		if state == stepOK || state == stepFail {
			j.steps[step-1].At = now()
		}
	}
	j.mu.Unlock()
	j.persist()
}

// reconcile 补登记「面板重启时后台其实已经把包装完了」这种。
//
// 真事：装包那一长条命令是面板的子进程，面板被 kill/重启，子进程不会跟着死，
// 它会接着把包装完、把 socket 建出来。可 job 里还停着"面板重启，这一步中断了"，
// 页面就一直挂红条说没装成，下面候选卡却写着这个版本「在用」——自己跟自己打架。
// 所以每次读状态时看一眼：这轮没成、但它那版本的 socket 已经在了，就按做完了收尾。
// sockFor 由调用方注入（正常是 phpSocketFor），这样测试不用真去 /run 下造文件。
func (j *phpInstallJob) reconcile(sockFor func(string) string) bool {
	j.mu.Lock()
	if j.running || j.ok == 1 || j.version == "" {
		j.mu.Unlock()
		return false
	}
	ver := j.version
	j.mu.Unlock()

	sock := sockFor(ver)
	if sock == "" {
		return false
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	// 松手这段时间里可能已经开了新的一轮，那就别乱改别人的状态
	if j.running || j.ok == 1 || j.version != ver {
		return false
	}
	for i := range j.steps {
		if j.steps[i].State == stepOK {
			continue
		}
		j.steps[i].State = stepOK
		j.steps[i].Note = "面板重启时这一步没登记完，后台其实已经做完了（socket 已经在 " + sock + "）"
		j.steps[i].At = now()
	}
	j.ok = 1
	j.fail = ""
	j.stage = "装好了"
	j.socket = sock
	j.step = len(j.steps)
	j.finishedAt = now()
	return true
}

func (j *phpInstallJob) finish(ok bool, msg, socket string) {
	j.mu.Lock()
	j.running = false
	j.finishedAt = now()
	j.socket = socket
	if ok {
		j.ok = 1
		j.stage = "装好了"
		for i := range j.steps {
			if j.steps[i].State == stepRun || j.steps[i].State == stepWait {
				j.steps[i].State = stepOK
				if j.steps[i].At == "" {
					j.steps[i].At = j.finishedAt
				}
			}
		}
	} else {
		j.ok = -1
		j.fail = msg
		j.stage = "没装成"
		for i := range j.steps {
			if j.steps[i].State == stepRun {
				j.steps[i].State = stepFail
				j.steps[i].Note = msg
			}
		}
	}
	j.mu.Unlock()
	j.persist()
}

// ---------- 探测：哪些版本能装 ----------

// 探测结果缓存。apt-cache / dnf 每次都要一秒上下，页面一刷就重查会很难受。
var phpCandCache struct {
	mu   sync.Mutex
	at   time.Time
	list []phpCand
}

const phpCandTTL = 30 * time.Second

func invalidatePHPCandCache() {
	phpCandCache.mu.Lock()
	phpCandCache.at = time.Time{}
	phpCandCache.mu.Unlock()
}

// phpFpmPkgRe apt 包名里提版本：php8.3-fpm
var phpFpmPkgRe = regexp.MustCompile(`^php(\d+\.\d+)-fpm($|\s)`)

// phpRpmFpmRe remi 风格包名：php83-php-fpm → 8.3（remi 的版本号是两位：74/80/81/83）
var phpRpmFpmRe = regexp.MustCompile(`^php(\d)(\d)-php-fpm($|\.)`)

// phpInstallableVersion 这个版本值不值得给用户装。
// 7.0 以下的 PHP 早就不维护了，装上去只会上线一个随时被打穿的站，
// 所以源里就算有 5.6、也不列出来。
func phpInstallableVersion(v string) bool {
	if !isPHPVersion(v) {
		return false
	}
	i := strings.Index(v, ".")
	if i <= 0 {
		return false
	}
	major := 0
	for _, c := range v[:i] {
		if c < '0' || c > '9' {
			return false
		}
		major = major*10 + int(c-'0')
	}
	return major >= 7
}

// parseAptFPMCandidates 从 `apt-cache search --names-only php-fpm` 的输出里提版本。
// 输出一行一个包：`php8.3-fpm - server-side...`。只认严格 phpX.Y-fpm 这个名字，
// php-fpm（无版本，Ubuntu 早年的虚包）不认——它装的不是某一个版本。
func parseAptFPMCandidates(out string) []string {
	seen := map[string]bool{}
	var vers []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name := line
		if i := strings.IndexAny(line, " \t"); i > 0 {
			name = line[:i]
		}
		m := phpFpmPkgRe.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		if !phpInstallableVersion(m[1]) || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		vers = append(vers, m[1])
	}
	return vers
}

// parseRpmFPMCandidates 从 `dnf list --available php*-php-fpm php-fpm` 输出里提版本。
// 两种包名都要：
//   - php83-php-fpm.x86_64   （remi 源，带版本）
//   - php-fpm.x86_64         （系统源，不带版本，版本号得另问）
//
// 返回的 plain 表示"里头有不带版本的那个包"，调用方再去查它的版本号。
func parseRpmFPMCandidates(out string) (vers []string, plain bool) {
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Last metadata") || strings.HasPrefix(line, "Available") {
			continue
		}
		name := line
		if i := strings.IndexAny(line, " \t"); i > 0 {
			name = line[:i]
		}
		if m := phpRpmFpmRe.FindStringSubmatch(name); m != nil {
			v := m[1] + "." + m[2]
			if phpInstallableVersion(v) && !seen[v] {
				seen[v] = true
				vers = append(vers, v)
			}
			continue
		}
		if strings.HasPrefix(name, "php-fpm.") || name == "php-fpm" {
			plain = true
		}
	}
	return vers, plain
}

// parseRpmVersionField 从 `dnf info php-fpm` 的输出里抠 Version。
// 8.3.37-1.oc9 → 8.3
func parseRpmVersionField(out string) string {
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToLower(l), "version") {
			continue
		}
		parts := strings.SplitN(l, ":", 2)
		if len(parts) != 2 {
			continue
		}
		v := strings.TrimSpace(parts[1])
		bits := strings.Split(v, ".")
		if len(bits) < 2 {
			continue
		}
		cand := bits[0] + "." + bits[1]
		if isPHPVersion(cand) {
			return cand
		}
	}
	return ""
}

// phpInstallPkgList 装某个版本要装哪些包。
// 只放"网站真会用到、装了不打架"的：fpm 本体 + CLI + 常用扩展。
// prefixed 表示包名带版本（remi 的 php83-php-*、Debian 的 php8.3-*）。
func phpInstallPkgList(ver string, pm pkgManager, prefixed bool) []string {
	exts := []string{"gd", "mbstring", "xml", "opcache", "zip", "curl"}
	if pm == pmApt {
		out := []string{"php" + ver + "-fpm", "php" + ver + "-cli", "php" + ver + "-common", "php" + ver + "-mysql"}
		for _, e := range exts {
			out = append(out, "php"+ver+"-"+e)
		}
		return out
	}
	// RHEL 系
	squash := strings.ReplaceAll(ver, ".", "")
	var out []string
	add := func(base string) {
		if prefixed {
			out = append(out, "php"+squash+"-"+base)
		} else {
			out = append(out, base)
		}
	}
	add("php-fpm")
	add("php-cli")
	add("php-common")
	add("php-mysqlnd")
	add("php-gd")
	add("php-mbstring")
	add("php-xml")
	add("php-opcache")
	if prefixed {
		out = append(out, "php"+squash+"-php-pecl-zip")
	} else {
		out = append(out, "php-pecl-zip")
	}
	return out
}

// phpServiceName 某个版本装好之后服务该叫什么。
// Debian：php8.3-fpm；remi：php83-php-fpm；系统源：php-fpm
func phpServiceName(ver string, pm pkgManager, prefixed bool) string {
	if pm == pmApt {
		return "php" + ver + "-fpm"
	}
	if prefixed {
		return "php" + strings.ReplaceAll(ver, ".", "") + "-php-fpm"
	}
	return "php-fpm"
}

// detectAvailablePHP 问包管理器"你源里有哪些 php-fpm"。只查，不装，也不改源。
func detectAvailablePHP() (map[string]string, string) {
	res := map[string]string{}
	pm := detectPkgManager()
	if pm == "" {
		return res, ""
	}
	if pm == pmApt {
		out, _, _ := runRoot("apt-cache", []string{"search", "--names-only", "php-fpm"}, 20*time.Second)
		for _, v := range parseAptFPMCandidates(out) {
			res[v] = string(pmApt)
		}
		return res, string(pmApt)
	}
	out, _, _ := runRoot(pm.cmd(), []string{"-q", "list", "--available", "php*-php-fpm", "php-fpm"}, 60*time.Second)
	vers, plain := parseRpmFPMCandidates(out)
	for _, v := range vers {
		res[v] = string(pm)
	}
	if plain {
		info, _, _ := runRoot(pm.cmd(), []string{"-q", "info", "php-fpm"}, 60*time.Second)
		if v := parseRpmVersionField(info); v != "" {
			res[v] = string(pm)
		}
	}
	return res, string(pm)
}

// phpFpmPkgInstalled 这个版本的 fpm 包真装着吗。用来确认"这套包名在这个系统上是对的"，
// 不装、不改，只查。
func phpFpmPkgInstalled(ver string, pm pkgManager) string {
	squash := strings.ReplaceAll(ver, ".", "")
	cands := []string{"php" + ver + "-fpm", "php" + squash + "-php-fpm", "php-fpm"}
	for _, p := range cands {
		var out string
		var code int
		var err error
		if pm == pmApt {
			out, code, err = runRoot("dpkg", []string{"-s", p}, 15*time.Second)
		} else {
			out, code, err = runRoot("rpm", []string{"-q", p}, 15*time.Second)
		}
		if err != nil || code != 0 {
			continue
		}
		// 不带版本的那个包得核对版本号，否则会拿 php8.3 的包去证明"源里有 php8.2"
		if p == "php-fpm" {
			if v := parseRpmVersionField(out); v != "" && v != ver {
				continue
			}
		}
		return p
	}
	return ""
}

// phpCandidates 给页面用的完整候选表：已装的 + 源里能装的，按版本号从新到旧。
func phpCandidates() []phpCand {
	phpCandCache.mu.Lock()
	if !phpCandCache.at.IsZero() && time.Since(phpCandCache.at) < phpCandTTL && phpCandCache.list != nil {
		out := append([]phpCand(nil), phpCandCache.list...)
		phpCandCache.mu.Unlock()
		return out
	}
	phpCandCache.mu.Unlock()

	pm := detectPkgManager()
	installed := map[string]phpVersion{}
	for _, v := range scanPHPVersions() {
		installed[v.Version] = v
	}
	avail, _ := detectAvailablePHP()

	byVer := map[string]*phpCand{}
	for ver, v := range installed {
		c := &phpCand{
			Version:   ver,
			Installed: true,
			Running:   v.Socket != "",
			Available: true,
			Source:    "installed",
		}
		if !c.Running {
			c.Note = "装了，但 php-fpm 没在跑，选中它的站会白屏。点「装这个版本」会把服务启起来"
		}
		byVer[ver] = c
	}
	for ver, src := range avail {
		if c, ok := byVer[ver]; ok {
			c.Available = true
			if c.Source == "installed" {
				c.Source = src
			}
			continue
		}
		byVer[ver] = &phpCand{
			Version:   ver,
			Available: true,
			Source:    src,
			Packages:  phpInstallPkgList(ver, pm, phpPrefixedPackages(ver, pm)),
		}
	}

	out := make([]phpCand, 0, len(byVer))
	for _, c := range byVer {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return versionLess(out[j].Version, out[i].Version) })

	phpCandCache.mu.Lock()
	phpCandCache.at = time.Now()
	phpCandCache.list = out
	phpCandCache.mu.Unlock()
	// 复制一份给调用方，页面拿到的永远是数组（不能是 null，前端要遍历）
	cp := make([]phpCand, len(out))
	copy(cp, out)
	return cp
}

// ---------- 接口 ----------

// apiPHPInstallGet 页面初始化：候选版本 + 当前任务状态。
func apiPHPInstallGet(w http.ResponseWriter, r *http.Request) {
	// 先补登记：上一轮被打断、但后台已经装出 socket 的，这一眼就该看到"成了"，
	// 而不是红条和"在用"并存
	if phpInstall.reconcile(phpSocketFor) {
		phpInstall.persist()
		invalidatePHPCandCache()
	}
	phpInstall.mu.Lock()
	steps := make([]phpInstallStep, len(phpInstall.steps))
	copy(steps, phpInstall.steps)
	pkgs := make([]string, len(phpInstall.pkgs))
	copy(pkgs, phpInstall.pkgs)
	sta := map[string]any{
		"running":     phpInstall.running,
		"version":     phpInstall.version,
		"stage":       phpInstall.stage,
		"step":        phpInstall.step,
		"steps":       steps,
		"ok":          phpInstall.ok,
		"fail":        phpInstall.fail,
		"started_at":  phpInstall.startedAt,
		"finished_at": phpInstall.finishedAt,
		"pkgs":        pkgs,
		"socket":      phpInstall.socket,
		"task_id":     phpInstall.taskID,
	}
	phpInstall.mu.Unlock()

	pm := detectPkgManager()
	okJSON(w, map[string]any{
		"candidates":  phpCandidates(),
		"job":         sta,
		"pkg_manager": string(pm),
		"source_hint": phpSourceHint(pm),
	}, "ok")
}

// phpSourceHint 源里只有一两个版本时，告诉用户想要别的版本该怎么办。
// 只给命令，不替人加源——加错源能把这台机器上所有 PHP 站一起弄挂。
func phpSourceHint(pm pkgManager) string {
	if pm == pmApt {
		return "想要源里没有的版本，得先加 ondrej 的软件源，命令（Ubuntu/Debian）：\n" +
			"  apt-get install -y software-properties-common\n" +
			"  add-apt-repository -y ppa:ondrej/php && apt-get update"
	}
	if pm == "" {
		return ""
	}
	return "想要源里没有的版本，得先加 remi 软件源，命令（OpenCloudOS/Rocky/Alma/CentOS）：\n" +
		"  dnf install -y https://rpms.remirepo.net/enterprise/remi-release-9.rpm\n" +
		"  dnf module reset php -y\n" +
		"加完回来刷新这一页，新版本就会出现在上面。"
}

// apiPHPInstallStart 开始装一个版本。
func apiPHPInstallStart(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	ver := strings.TrimSpace(strVal(m, "version"))
	if !isPHPVersion(ver) {
		failCode(w, codeBadParam, "PHP 版本号不对（要长这样：8.3）")
		return
	}
	pm := detectPkgManager()
	if pm == "" {
		failJSON(w, "这台机器上没找到 apt / dnf / yum，装不了软件包。得手动装", 1)
		return
	}

	phpInstall.mu.Lock()
	busy := phpInstall.running
	busyVer := phpInstall.version
	phpInstall.mu.Unlock()
	if busy {
		failCode(w, codeStateConflict, "正在装 PHP "+busyVer+"，等这一轮跑完再点。装包不能两路同时来")
		return
	}

	// 已经装了而且在跑，就没必要重装——重装会顺带升级，可能把站点弄停
	if sock := phpSocketFor(ver); sock != "" {
		failJSON(w, "PHP "+ver+" 已经装好并且在跑了（"+sock+"），不用再装。要给网站换版本，去网站列表改", 1)
		return
	}

	// 动系统的事过三档保护
	if !sysGuardGate(w, r, "装 PHP "+ver) {
		return
	}

	// 源里到底有没有：这是唯一的准入闸。没有就到此为止，绝不硬装
	avail, _ := detectAvailablePHP()
	if _, ok := avail[ver]; !ok {
		failJSON(w, "你的软件源里没有 PHP "+ver+" 的 fpm 包。\n"+
			"面板不会替你加第三方源——加错源会把系统默认 PHP 换掉，整机所有 PHP 站一起挂。\n"+
			"要装的话，先照着下面的命令加源，回来刷新页面再试：\n"+phpSourceHint(pm), 1)
		return
	}

	prefixed := phpPrefixedPackages(ver, pm)
	pkgs := phpInstallPkgList(ver, pm, prefixed)

	if !phpInstall.begin(ver, pkgs) {
		failCode(w, codeStateConflict, "有另一轮正在装，稍等")
		return
	}
	user := sessionOf(r).Username
	go phpInstallRun(user, ver, pm, prefixed, pkgs)

	okJSON(w, map[string]any{"version": ver, "packages": pkgs},
		"开始了。装包要几分钟，这页可以关，回来看进度就行")
}

// phpPrefixedPackages 这个版本的包名带不带前缀（只有 remi 带）。
func phpPrefixedPackages(ver string, pm pkgManager) bool {
	if pm == pmApt {
		return true // Debian 一律带 8.3
	}
	// RHEL：系统源那个 php-fpm 不带版本；remi 是 php83-php-fpm
	info, _, _ := runRoot(pm.cmd(), []string{"-q", "info", "php-fpm"}, 30*time.Second)
	plain := parseRpmVersionField(info)
	if plain == "" {
		return true // 系统源里没有不带版本的包，那只能是 remi 那种带前缀的
	}
	return plain != ver
}

// phpInstallRun 后台装。全程在锁外跑（storeMu 不碰），只在首尾记一笔操作日志。
func phpInstallRun(user, ver string, pm pkgManager, prefixed bool, pkgs []string) {
	phpInstall.setStep(1, "问软件源")
	avail, _ := detectAvailablePHP()
	if _, ok := avail[ver]; !ok {
		msg := "软件源里已经找不到 PHP " + ver + " 了（可能源被改过）。这次没装"
		phpInstall.markStep(1, stepFail, msg)
		phpInstall.finish(false, msg, "")
		phpInstallLog(user, ver, false)
		return
	}
	phpInstall.markStep(1, stepOK, "源里有，可以装")

	phpInstall.setStep(2, "下载安装 "+strings.Join(pkgs, " ")+"（最慢的一步）")
	installStart := time.Now()
	if err := pkgInstall(15*time.Minute, pkgs...); err != nil {
		msg := "装包失败了。系统给的原话：" + err.Error()
		phpInstall.markStep(2, stepFail, msg)
		phpInstall.finish(false, msg, "")
		phpInstallLog(user, ver, false)
		return
	}
	phpInstall.markStep(2, stepOK, "装完了，花了 "+humanDuration(time.Since(installStart)))

	svc := phpServiceName(ver, pm, prefixed)
	phpInstall.setStep(3, "启 "+svc)
	if err := svcUp(svc); err != nil {
		// 包装上了、服务没起来：把真实报错带出来，别只说"失败"
		msg := "包装上了，但 " + svc + " 没起来：" + err.Error() +
			"\n常见原因：配置写了但端口/socket 被占、或者这个版本的池文件有问题。"
		phpInstall.markStep(3, stepFail, msg)
		phpInstall.finish(false, msg, "")
		phpInstallLog(user, ver, false)
		return
	}
	phpInstall.markStep(3, stepOK, "服务已起来，开机也设了自启")

	phpInstall.setStep(4, "探 socket")
	// 服务刚起来，socket 可能要一两秒才落盘
	var sock string
	for i := 0; i < 10; i++ {
		if sock = phpSocketFor(ver); sock != "" {
			break
		}
		time.Sleep(time.Second)
	}
	if sock == "" {
		msg := "服务说起来了，但没找到 PHP " + ver + " 的 FPM socket。\n" +
			"这样建站还是会白屏，所以这次不算成。可以去「网站日志」或服务器上看一眼 " + svc + " 的报错。"
		phpInstall.markStep(4, stepFail, msg)
		phpInstall.finish(false, msg, "")
		phpInstallLog(user, ver, false)
		return
	}
	phpInstall.markStep(4, stepOK, sock)
	invalidatePHPCandCache()
	phpInstall.finish(true, "", sock)
	phpInstallLog(user, ver, true)
}

func phpInstallLog(user, ver string, ok bool) {
	action := "装PHP版本"
	detail := "PHP " + ver
	if !ok {
		action = "装PHP版本失败"
	}
	storeMu.Lock()
	db.logOp(user, action, detail)
	db.save()
	storeMu.Unlock()
}

// humanDuration 白话时长：75 秒 → "1 分 15 秒"。进度里那句"花了多久"靠它。
func humanDuration(d time.Duration) string {
	sec := int(d.Seconds())
	if sec < 60 {
		return itoa(sec) + " 秒"
	}
	if sec < 3600 {
		return itoa(sec/60) + " 分 " + itoa(sec%60) + " 秒"
	}
	return itoa(sec/3600) + " 小时 " + itoa(sec%3600/60) + " 分"
}
