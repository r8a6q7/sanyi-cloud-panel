package panel

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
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
