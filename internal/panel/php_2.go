package panel

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ===== 原 php_settings.go =====
// 单测替身：给某个 PHP 版本指定假的配置路径、服务名，和"进程还活着吗"的结论，
// 免得测试去碰系统上的 php.ini。
// 这里用纯数据、不用函数口子：函数口子会让静态扫描看不清值从哪来，把全包都标成"来路不明"。
var (
	phpIniPathOverride = map[string]string{}
	phpFpmPoolOverride = map[string]string{}
	phpServiceOverride = map[string]string{}
	phpAliveOverride   = map[string]bool{}
)

func phpIniPathOf(ver string) string {
	if p, ok := phpIniPathOverride[ver]; ok {
		return p
	}
	return phpIniPathFor(ver)
}

func phpFpmPoolOf(ver string) string {
	if p, ok := phpFpmPoolOverride[ver]; ok {
		return p
	}
	return phpFpmPoolFor(ver)
}

func phpServiceOf(ver string) string {
	if p, ok := phpServiceOverride[ver]; ok {
		return p
	}
	return phpServiceFor(ver)
}

// phpAliveOf 这个 PHP 服务还活着吗（单测里可替）。
func phpAliveOf(svc string) bool {
	if v, ok := phpAliveOverride[svc]; ok {
		return v
	}
	return fpmAlive(svc)
}

// phpOpMu 改 PHP 配置的专用锁：两个请求同时改同一个 php.ini 会互相覆盖，
// 同时 reload 也会互相踩。用这把锁排队，不去占全局写锁。
var phpOpMu sync.Mutex

// phpField 页面上的一行设置。
type phpField struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Hint  string `json:"hint"`
	Type  string `json:"type"` // size / seconds / number / onoff / timezone / pm
	Value string `json:"value"`
}

// phpExt 一个 PHP 扩展。
type phpExt struct {
	Name   string `json:"name"`
	Loaded bool   `json:"loaded"`
}

// 这些都是 php.ini 里真正会影响"网站能不能用"的项，按用户能感知的顺序排。
// 默认值只是"取不到时的占位"，页面上永远显示文件里真实的值。
var phpIniFields = []phpField{
	{"upload_max_filesize", "单个文件最大能传多大", "传大图片、大附件失败，多半卡在这一项。写 64M 就是 64 兆", "size", "2M"},
	{"post_max_size", "一次提交总共能传多大", "这一项要比上面那项大一点，不然单个文件放开了、整包还是过不去", "size", "8M"},
	{"memory_limit", "一个网页最多能用多少内存", "程序报“内存不足 / Allowed memory size exhausted”就加这个", "size", "128M"},
	{"max_execution_time", "一个网页最多跑多少秒", "导入大数据、批量生成图片跑到一半被掐断，加这个", "seconds", "30"},
	{"max_input_time", "接收上传最多等多少秒", "传大文件传到一半就断，可以一起加大", "seconds", "60"},
	{"max_input_vars", "一个表单最多收几个字段", "表单字段多，保存后只存进去一半，加这个", "number", "1000"},
	{"date.timezone", "网站用的时区", "网站时间差 8 小时，多半是这儿没设。国内填 Asia/Shanghai", "timezone", "UTC"},
	{"display_errors", "出错时把错误显示在网页上", "正经站点建议 Off：打开会把报错细节暴露给访客，容易被利用", "onoff", "Off"},
}

// php-fpm 池参数：管的是"同时能接几个请求"。
var phpFpmFields = []phpField{
	{"pm", "进程怎么管", "dynamic 最省内存（按需增减），ondemand 更省但慢一点，static 一直占着内存但最快", "pm", "dynamic"},
	{"pm.max_children", "最多同时开几个进程", "网站一忙就 502 Bad Gateway，多半是这个数太小。1 核 1G 的机器给 5~10 就够", "number", "5"},
	{"pm.start_servers", "一开始先开几个", "别超过“最多几个”的四分之一", "number", "2"},
	{"pm.min_spare_servers", "至少留几个闲着", "空闲进程低于这个数就补", "number", "1"},
	{"pm.max_spare_servers", "最多留几个闲着", "空闲进程多于这个数就收掉", "number", "3"},
}

var (
	iniSizeRe  = regexp.MustCompile(`^-1$|^\d+[KMGkmg]?$`)
	iniNumRe   = regexp.MustCompile(`^-1$|^\d+$`)
	iniTZRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+\-/]{0,63}$`)
	iniOnOffRe = regexp.MustCompile(`(?i)^(on|off|1|0)$`)
	iniPmRe    = regexp.MustCompile(`(?i)^(dynamic|static|ondemand)$`)
)

// iniValue 取某个键最后一条生效的值（php.ini 里同一个键写多遍，后面的覆盖前面的）。
// 注释掉的行不算——php.ini 出厂时几乎全是注释，那不代表用户设过。
func iniValue(raw, key string) string {
	val := ""
	for _, line := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, ";") || strings.HasPrefix(t, "#") {
			continue
		}
		i := strings.IndexByte(t, '=')
		if i <= 0 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(t[:i]), key) {
			continue
		}
		v := strings.TrimSpace(t[i+1:])
		// 去掉行尾注释，注意引号里的分号不是注释
		if !strings.HasPrefix(v, `"`) && !strings.HasPrefix(v, `'`) {
			if j := strings.IndexByte(v, ';'); j >= 0 {
				v = strings.TrimSpace(v[:j])
			}
		}
		v = strings.TrimSpace(strings.Trim(v, `"'`))
		val = v
	}
	return val
}

// setIniValue 把 key 改成 val：有生效的那一行就就地改，一行都没有就追加到末尾。
// 追加到末尾是安全的——PHP 解析 ini 时后面的覆盖前面的，末尾那条一定生效。
func setIniValue(raw, key, val string) string {
	lines := strings.Split(raw, "\n")
	hit := -1
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, ";") || strings.HasPrefix(t, "#") {
			continue
		}
		j := strings.IndexByte(t, '=')
		if j <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(t[:j]), key) {
			hit = i // 继续往后找，改最后一条
		}
	}
	if hit >= 0 {
		lines[hit] = key + " = " + val
		return strings.Join(lines, "\n")
	}
	// 末尾可能本来就有空行，别越堆越多
	out := strings.TrimRight(raw, "\n")
	return out + "\n" + key + " = " + val + "\n"
}

// checkIniValue 按类型校验一个值，返回给人看的原因（空 = 通过）。
func checkIniValue(typ, v string) string {
	if v == "" {
		return "不能填空"
	}
	switch typ {
	case "size":
		if !iniSizeRe.MatchString(v) {
			return "这样填不对，要写成 64M、512M 或者 -1（不限）。别写 64MB、别带空格"
		}
	case "seconds", "number":
		if !iniNumRe.MatchString(v) {
			return "这里只能填数字"
		}
	case "onoff":
		if !iniOnOffRe.MatchString(v) {
			return "只能填 On 或 Off"
		}
	case "timezone":
		if !iniTZRe.MatchString(v) {
			return "时区长这样：Asia/Shanghai、UTC。别带空格"
		}
	case "pm":
		if !iniPmRe.MatchString(v) {
			return "只能填 dynamic、ondemand 或 static"
		}
	default:
		return "这项不支持在页面上改"
	}
	return ""
}

// phpIniPathFor 某个版本的 php.ini 在哪。
func phpIniPathFor(ver string) string {
	for _, v := range scanPHPVersions() {
		if v.Version == ver {
			return v.Ini
		}
	}
	return ""
}

// phpFpmPoolFor 某个版本的 php-fpm 进程池配置（管并发那个文件）。
func phpFpmPoolFor(ver string) string {
	if ver == "" || !isPHPVersion(ver) {
		return ""
	}
	for _, p := range []string{
		"/etc/php/" + ver + "/fpm/pool.d/www.conf",
		"/etc/php-fpm.d/www.conf",
		"/etc/opt/remi/php" + strings.ReplaceAll(ver, ".", "") + "/php-fpm.d/www.conf",
	} {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

// phpServiceFor 版本对应的服务名，reload 时用。
func phpServiceFor(ver string) string {
	for _, v := range scanPHPVersions() {
		if v.Version == ver {
			return v.Service
		}
	}
	return ""
}

// readTextFile 读配置文件：属主 root 的文件直接读可能读不了，退回 sudo cat。
func readTextFile(path string) (string, error) {
	b, err := os.ReadFile(path) // #nosec G304 G703 -- path 只来自 phpIniPathFor / phpFpmPoolFor 的白名单拼装
	if err == nil {
		return string(b), nil
	}
	out, code, rerr := runRoot("cat", []string{path}, 10*time.Second)
	if rerr != nil || code != 0 {
		return "", fmt.Errorf("读不了这个文件：%s", path)
	}
	return out, nil
}

// writeTextFile 以 root 身份写配置文件。
// 用 tee 而不是重定向：走 runRoot 的统一封装，能拿到退出码，也不会被 shell 注入。
func writeTextFile(path, content string) error {
	_, code, err := runRootStdinText("tee", []string{path}, content, 15*time.Second)
	if err != nil || code != 0 {
		return fmt.Errorf("写不进去（多半是没有 root 权限）：%s", path)
	}
	return nil
}

// parsePHPModules 解析 php -m 的输出。
// 只跳过空行和小节标题（形如 [PHP Modules]）——千万别因为"带空格"就丢掉，
// php -m 里加速器叫「Zend OPcache」，丢掉它就会把装着的报成没装。
func parsePHPModules(raw string) []phpExt {
	list := []phpExt{}
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.HasPrefix(name, "[") {
			continue
		}
		k := extNormalize(name)
		if seen[k] {
			continue
		}
		seen[k] = true
		list = append(list, phpExt{Name: name, Loaded: true})
	}
	return list
}

// phpExtensions 列出某个版本装了哪些扩展。
func phpExtensions(ver string) []phpExt {
	bin := firstExisting("/usr/bin/php"+ver, "/usr/local/bin/php"+ver, "/usr/bin/php")
	if bin == "" {
		return nil
	}
	out, _, err := runArgs(bin, []string{"-m"}, 10*time.Second)
	if err != nil {
		return nil
	}
	return parsePHPModules(out)
}

// reserveIsolated 从"这个版本池能开几个"里扣掉独立身份的站占走的那份。
//
// 页面上给的建议值必须扣：独立站各有自己的池，占的进程是从同一块内存里出的。
// 不扣就是按两倍预算建议用户开进程，机器一忙就换页。
// PoolTotal 留着不扣，页面上要把总数和"谁占了多少"一起摊开给人看。
func reserveIsolated(c fpmCapacity, ver string, sites []Site) fpmCapacity {
	u := sisoUsageFor(ver, sites)
	c.PoolTotal = c.SuggestMax
	c.IsolatedChildren = u.Children
	c.IsolatedSites = u.Sites
	if u.Children <= 0 {
		return c
	}
	left := c.SuggestMax - u.Children
	if left < sisoMinChildren {
		left = sisoMinChildren
	}
	c.SuggestMax = left
	c.SuggestSpare = left / 4
	if c.SuggestSpare > 10 {
		c.SuggestSpare = 10
	}
	if c.SuggestSpare < 2 {
		c.SuggestSpare = 2
	}
	if c.SuggestSpare > left {
		c.SuggestSpare = left
	}
	return c
}

// apiPHPSettings 读一页设置。version 不传就用第一个在跑的版本。
func apiPHPSettings(w http.ResponseWriter, r *http.Request) {
	ver := strings.TrimSpace(r.URL.Query().Get("version"))
	if ver == "" {
		// 优先挑真在跑的那个；都只装没启动，也照样给出来——
		// 用户往往是"装了 PHP 但网站还是不行"，正需要这页帮他把参数调对
		ver = firstRunningPHPVersion()
		if ver == "" {
			if all := scanPHPVersions(); len(all) > 0 {
				ver = all[0].Version
			}
		}
	}
	if ver == "" {
		failJSON(w, "这台机器上没找到装好的 PHP。回这一页最上面那张「装一个新版本」点一下装上，或者去「常用软件」装，再回来调设置", 1)
		return
	}
	if !isPHPVersion(ver) {
		failJSON(w, "PHP 版本号不对："+ver, 1)
		return
	}
	iniPath := phpIniPathOf(ver)
	if iniPath == "" {
		failJSON(w, "PHP "+ver+" 的 php.ini 找不到，这个版本可能只装了一半", 1)
		return
	}
	raw, err := readTextFile(iniPath)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	resp := map[string]any{
		"version":  ver,
		"ini_path": iniPath,
		"service":  phpServiceFor(ver),
		// 「装了但没跑」要说出来：这种版本改了参数，没有任何站点会用到
		"running": phpSocketFor(ver) != "",
	}
	items := make([]phpField, 0, len(phpIniFields))
	for _, f := range phpIniFields {
		if v := iniValue(raw, f.Key); v != "" {
			f.Value = v
		}
		items = append(items, f)
	}
	resp["items"] = items

	// 进程池：文件可能不存在（有的发行版 php-fpm 是单池写死在主配置里），
	// 找不到就明确说没有，不要拿默认值糊弄成"已经设好了"
	if poolPath := phpFpmPoolFor(ver); poolPath != "" {
		if praw, perr := readTextFile(poolPath); perr == nil {
			fpm := make([]phpField, 0, len(phpFpmFields))
			for _, f := range phpFpmFields {
				if v := iniValue(praw, f.Key); v != "" {
					f.Value = v
				}
				fpm = append(fpm, f)
			}
			resp["fpm"] = fpm
			resp["fpm_path"] = poolPath
		}
	}

	// 顺手把"这台机器养得起几个进程"算出来给页面：用户填 200 之前就该看见账
	if iniRaw, ierr := readTextFile(iniPath); ierr == nil {
		cap := measureCapacity(parseIniSize(iniValue(iniRaw, "memory_limit")))
		// 内存账：按这台机器的真实内存把钱分给 系统/余量/PHP/数据库，再按装着的
		// 版本分池、算每池能开几个。页面上的"建议值"全部只认这一份，
		// 不再有第二套按 1 核 1G 写死的口径。
		if cap.TotalMB > 0 {
			// 这条请求不是"自己管锁"的（见 pathSelfLocked），storeGuard 已经替它拿着读锁，
			// 这里直接读就能保证一致。千万别在这儿 storeMu.Lock()：读锁还没放就去要写锁，
			// 是自锁，整个面板连同 /login 一起卡死——2026-12-22 真踩过一次。
			sites := append([]Site(nil), db.Sites...)
			// 每进程内存怎么来的要说实话：空载量出来 11M、真跑起来几十 M 的机器，
			// measureCapacity 会按 php.ini 内存上限的一半垫一个下限。这种既不是纯
			// 实测也不是纯估，含糊写成「实测」就是骗人。
			how := "估的（没有实测值，按偏大的值兜底）"
			if !cap.Estimated {
				if cap.IdleMB > 0 && cap.IdleMB*2 < cap.PerWorkerMB {
					how = "空载实测 " + mbText(cap.IdleMB) + "，真跑起网站会涨，按 php.ini 内存上限的一半垫到 " + mbText(cap.PerWorkerMB)
				} else {
					how = "空载实测中位数"
				}
			}
			plan := buildCapacityPlan(cap.TotalMB, runtime.NumCPU(), cap.PerWorkerMB,
				!cap.Estimated, how, poolDemandsFrom(sites, scanPHPVersions()), dockerInstalled())
			resp["budget"] = phpBudgetPayload(plan)
			// 这个版本自己的池子分到多少，就把额度换成它——页面上的"能给 PHP 多少"
			// 和保存时的拦截线是同一条，不再出现「这里说 18 个、存的时候只认 7 个」。
			if sh, ok := poolShareOf(plan.Pools, ver); ok && sh.BudgetMB > 0 {
				cap.BudgetMB = sh.BudgetMB
				if plan.PerProcMB > 0 {
					cap.PerWorkerMB = plan.PerProcMB
				}
				cap.fillSuggest()
				// 独立身份的站各有自己的池，它们占的进程要从这一版里扣掉，
				// 剩下的才是共享池能开的数——不然页面上会按两倍预算建议人开进程。
				cap = reserveIsolated(cap, ver, sites)
			}
		}
		resp["capacity"] = cap
	}

	resp["extensions"] = phpExtensions(ver)
	resp["versions"] = listPHPVersions()
	okJSON(w, resp, "ok")
}

// apiPHPSettingsSave 保存一页设置：先全部校验，一个不过就整页不写。
// 半截写进去最坑——用户以为改好了，实际只改了一半。
func apiPHPSettingsSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	ver := strings.TrimSpace(strVal(m, "version"))
	if !isPHPVersion(ver) {
		failJSON(w, "PHP 版本号不对："+ver, 1)
		return
	}
	iniPath := phpIniPathOf(ver)
	if iniPath == "" {
		failJSON(w, "PHP "+ver+" 的 php.ini 找不到", 1)
		return
	}

	// 改 php.ini / 进程池、再 reload、再等 1.2 秒看进程活没活——以前整段占着全局写锁，
	// 改一次配置全站等两秒。现在跟别的改 PHP 的请求在这把专用锁上排队，
	// 全局写锁只在最后记一条操作日志时短暂拿一下。
	phpOpMu.Lock()
	defer phpOpMu.Unlock()

	iniBody, _ := m["items"].(map[string]any)
	fpmBody, _ := m["fpm"].(map[string]any)

	// 1) 先把要改的挑出来，逐项校验；白名单外的键直接无视
	type kv struct {
		key   string
		value string
		typ   string
	}
	var iniChanges []kv
	for _, f := range phpIniFields {
		if _, ok := iniBody[f.Key]; !ok {
			continue
		}
		s := strings.TrimSpace(strVal(iniBody, f.Key))
		if why := checkIniValue(f.Type, s); why != "" {
			failJSON(w, "「"+f.Label+"」"+why, 1)
			return
		}
		iniChanges = append(iniChanges, kv{f.Key, s, f.Type})
	}
	var fpmChanges []kv
	for _, f := range phpFpmFields {
		if _, ok := fpmBody[f.Key]; !ok {
			continue
		}
		s := strings.TrimSpace(strVal(fpmBody, f.Key))
		if why := checkIniValue(f.Type, s); why != "" {
			failJSON(w, "「"+f.Label+"」"+why, 1)
			return
		}
		fpmChanges = append(fpmChanges, kv{f.Key, s, f.Type})
	}

	if len(iniChanges) == 0 && len(fpmChanges) == 0 {
		failJSON(w, "什么都没改", 1)
		return
	}

	// 2) 写 php.ini（先备份）
	changed := []string{}
	var bakPaths []string // 改了哪些文件、备份在哪，后面 PHP 起不来时靠它回滚
	if len(iniChanges) > 0 {
		raw, err := readTextFile(iniPath)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		next := raw
		for _, c := range iniChanges {
			next = setIniValue(next, c.key, c.value)
			changed = append(changed, c.key+"="+c.value)
		}
		if next != raw {
			// 备份只留一份，别每次保存都堆一个文件出来
			_, _, _ = runRoot("cp", []string{"-f", iniPath, iniPath + ".sanyi-bak"}, 10*time.Second)
			bakPaths = append(bakPaths, iniPath)
			if err := writeTextFile(iniPath, next); err != nil {
				failJSON(w, err.Error(), 1)
				return
			}
		}
	}

	// 3) 写进程池。写之前先算账：这么设，这台机器养得起吗
	var warnings []string
	if len(fpmChanges) > 0 {
		poolPath := phpFpmPoolOf(ver)
		if poolPath == "" {
			failJSON(w, "这个版本的进程池配置文件找不到，进程数没改", 1)
			return
		}
		raw, err := readTextFile(poolPath)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		// 拿"改完以后的样子"去算，不是拿现在的样子算
		nums := fpmNumbers(raw)
		for _, c := range fpmChanges {
			switch c.key {
			case "pm":
				nums.PM = strings.ToLower(c.value)
			case "pm.max_children":
				nums.Children = atoiDefault(c.value, nums.Children)
			case "pm.start_servers":
				nums.Start = atoiDefault(c.value, nums.Start)
			case "pm.min_spare_servers":
				nums.Spare = atoiDefault(c.value, nums.Spare)
			case "pm.max_spare_servers":
				nums.MaxSpare = atoiDefault(c.value, nums.MaxSpare)
			}
		}
		// 先看这几个数之间讲不讲得通，再算内存
		if why := checkFpmRelations(nums); why != "" {
			failJSON(w, why+" 这次没保存。", 1)
			return
		}
		memLimit := int64(0)
		if ir, e := readTextFile(iniPath); e == nil {
			memLimit = parseIniSize(iniValue(ir, "memory_limit"))
		}
		for _, c := range iniChanges { // 这次顺手改了内存上限，就按新值算
			if c.key == "memory_limit" {
				memLimit = parseIniSize(c.value)
			}
		}
		before := fpmNumbers(raw)
		// 判定口径跟着页面上那本账走：系统、应急余量、应用先扣掉，PHP 只拿自己
		// 池里分到的那份。早先这里按整机可用内存单算一套，就出现"账本说最多 16，
		// 手填 20 也照样存下去"——两套数摆在一个页面上，用户只会觉得面板胡说。
		capNow := measureCapacity(memLimit)
		if capNow.TotalMB > 0 {
			storeMu.Lock()
			sites := append([]Site(nil), db.Sites...)
			storeMu.Unlock()
			plan := buildCapacityPlan(capNow.TotalMB, runtime.NumCPU(), capNow.PerWorkerMB,
				!capNow.Estimated, "", poolDemandsFrom(sites, scanPHPVersions()), dockerInstalled())
			if plan.PerProcMB > 0 {
				capNow.PerWorkerMB = plan.PerProcMB
			}
			if sh, ok := poolShareOf(plan.Pools, ver); ok && sh.BudgetMB > 0 {
				capNow.BudgetMB = sh.BudgetMB
			}
			// 建议值要按"覆盖后的额度"重算。不重算就会出现最气人的那种提示：
			// 明明账本说这个池最多 7 个，拦下来那句却写"建议改成 18 以内"。
			capNow.fillSuggest()
			// 判定线必须跟页面上建议的是同一条：独立站占走的份额也得扣，
			// 否则页面说 9、存的时候按 28 放行，等于没拦。
			capNow = reserveIsolated(capNow, ver, sites)
		}
		if v := judgeFPM(nums.PM, nums.Children, nums.Start, nums.Spare, capNow); v.Level == "block" {
			failJSON(w, v.Message+" 这次没保存，配置文件一个字节都没动。", 1)
			return
		} else if v.Level == "warn" {
			// "上限比机器能撑的大"这种毛病，出厂默认值就常常如此。
			// 用户没往上调还唠叨一遍，只会让人觉得这面板爱管事。
			if !(v.Kind == "peak" && nums.Children <= before.Children) {
				warnings = append(warnings, v.Message)
			}
		}

		next := raw
		for _, c := range fpmChanges {
			next = setIniValue(next, c.key, c.value)
			changed = append(changed, c.key+"="+c.value)
		}
		if next != raw {
			_, _, _ = runRoot("cp", []string{"-f", poolPath, poolPath + ".sanyi-bak"}, 10*time.Second)
			bakPaths = append(bakPaths, poolPath)
			if err := writeTextFile(poolPath, next); err != nil {
				failJSON(w, err.Error(), 1)
				return
			}
		}
	}

	// 4) 让改动生效。php.ini 是进程启动时读的，不 reload 等于白改。
	svc := phpServiceOf(ver)
	if svc == "" {
		okJSON(w, map[string]any{"changed": changed, "reloaded": false,
			"message": "改好了，但没找到 PHP " + ver + " 的服务名，重启一下 php-fpm 才会生效"}, "")
		return
	}
	if _, code, err := runRoot("systemctl", []string{"reload", svc}, 20*time.Second); err != nil || code != 0 {
		rollbackFiles(bakPaths)
		okJSON(w, map[string]any{"changed": changed, "reloaded": false, "warnings": warnings,
			"message": "改好了，但 " + svc + " 没重载成功（是不是没在运行？）。配置文件已经退回原样，先把这个服务起起来再来改"}, "")
		return
	}
	// 5) reload 不报错，不等于进程真起来了。撑不住内存的配置常常表现为
	//    reload 成功、进程一个个接着死。所以直接看它还活着吗，不活就退回去。
	time.Sleep(1200 * time.Millisecond)
	if !phpAliveOf(svc) {
		rollbackFiles(bakPaths)
		_, _, _ = runRoot("systemctl", []string{"restart", svc}, 30*time.Second)
		failJSON(w, "改完 "+svc+" 起不来了（多半是进程数太大，内存撑不住）。配置已经自动退回原来的，网站照常跑着。"+
			"要调的话按页面上的建议值来，别一次拉太大。", 1)
		return
	}
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "改PHP设置", "PHP "+ver+"："+strings.Join(changed, "，"))
	storeMu.Unlock()
	msg := "改好了，已经生效"
	if len(warnings) > 0 {
		msg = "改好了，已经生效。但有一句得提醒你：" + warnings[0]
	}
	okJSON(w, map[string]any{"changed": changed, "reloaded": true, "warnings": warnings,
		"message": msg}, "")
}

// ===== 原 php_ext.go =====
// phpExtPkg 一个可以代装的扩展。
// Deb/Rpm 里 %s 会被替换成版本号（Debian 的包名带版本，RHEL 的通常不带）。
type phpExtPkg struct {
	Name  string `json:"name"`  // 扩展名，跟 php -m 里的名字一致
	Label string `json:"label"` // 这个扩展是干什么的，白话
	Deb   string `json:"deb"`   // Debian/Ubuntu 包名
	Rpm   string `json:"rpm"`   // RHEL/CentOS/OpenCloudOS 包名
}

// 只收"网站真会用到、而且装了不会互相打架"的这些。
// 顺序按"新手最可能缺"排：gd、mysqli 是 WordPress 的硬需求，排最前。
var phpExtCatalog = []phpExtPkg{
	{"gd", "处理图片：生成缩略图、加水印。WordPress 后台上传图片就靠它", "php%s-gd", "php-gd,php%s-php-gd"},
	{"mysqli", "连 MySQL 数据库。WordPress、大多数建站程序都要", "php%s-mysql", "php-mysqlnd,php%s-php-mysqlnd"},
	{"zip", "解压 .zip。WordPress 后台上传插件、主题要用", "php%s-zip", "php-pecl-zip,php%s-php-pecl-zip"},
	{"mbstring", "中文、日文这类字符不乱码", "php%s-mbstring", "php-mbstring,php%s-php-mbstring"},
	{"curl", "访问别的网站、调别人的接口（支付、短信、地图）", "php%s-curl", "php-curl,php%s-php-curl"},
	{"xml", "读写 XML。很多插件、支付回调要", "php%s-xml", "php-xml,php%s-php-xml"},
	{"intl", "多语言、日期和货币格式（做外贸站常要）", "php%s-intl", "php-intl,php%s-php-intl"},
	{"bcmath", "高精度计算。商城、财务类插件要", "php%s-bcmath", "php-bcmath,php%s-php-bcmath"},
	{"soap", "对接老式接口（不少物流、支付还在用）", "php%s-soap", "php-soap,php%s-php-soap"},
	{"opcache", "PHP 加速器，装上网站快 2~3 倍", "php%s-opcache", "php-opcache,php%s-php-opcache"},
	{"redis", "缓存，能明显提速。系统源里一般没有，要另加源", "php%s-redis", "php-pecl-redis,php%s-php-pecl-redis"},
}

// extPkgNames 某个扩展在本机该试哪些包名，按可能性排。
// Debian 一定要带版本号：直接装 php-gd 会去装系统默认那个 PHP 的 gd，
// 跟机器上装着 8.3 的话就对不上，装完 php -m 里还是看不见。
func extPkgNames(e phpExtPkg, ver string, rpm bool) []string {
	if !rpm {
		// 只给带版本号的那个。退回 php-gd 看似保险，其实会去装系统默认版本的 PHP 扩展，
		// 跟机器上跑着的 8.3 对不上——装完 php -m 里照样看不见，白折腾
		return []string{strings.ReplaceAll(e.Deb, "%s", ver)}
	}
	out := []string{}
	for _, p := range strings.Split(e.Rpm, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.ReplaceAll(p, "%s", strings.ReplaceAll(ver, ".", "")))
		}
	}
	return out
}

// pkgKnown 问包管理器"这些包在你现在的源里能装吗"，返回第一个能装的。
// 只查，不装——这是整套里最重要的一道闸：源里没有的包，绝不往下走。
// 传多个是因为同一个扩展在不同源里叫法不一样（系统源 php-gd，remi 源 php83-php-gd）。
// 单测替身：给某个扩展指定"源里有没有包"的结论（"*" 通吃），真查要跑包管理器。
// 用纯数据不用函数口子，静态扫描才看得清这个值从哪来。
// 只回"第几个候选装得上"：包名仍然从白名单里取，不把外部字符串带进装包命令。
var pkgKnownOverride = map[string]bool{}

func pkgKnownIdx(pm pkgManager, pkgs []string, extName string) (int, bool) {
	if known, ok := pkgKnownOverride[extName]; ok {
		if !known {
			return -1, false
		}
		return 0, true
	}
	got, ok := pkgKnown(pm, pkgs)
	if !ok {
		return -1, false
	}
	for i, p := range pkgs {
		if p == got {
			return i, true
		}
	}
	return -1, false
}

func pkgKnown(pm pkgManager, pkgs []string) (string, bool) {
	for _, pkg := range pkgs {
		var bin string
		var args []string
		switch pm {
		case pmApt:
			bin, args = "apt-cache", []string{"show", pkg}
		default:
			bin, args = pm.cmd(), []string{"info", "-q", pkg}
		}
		out, code, err := runRoot(bin, args, 30*time.Second)
		if err != nil || code != 0 {
			continue
		}
		// dnf info 找不到包时退出码有时也是 0，得看输出里有没有这个包名
		if pm != pmApt && !strings.Contains(out, pkg) {
			continue
		}
		if strings.TrimSpace(out) != "" {
			return pkg, true
		}
	}
	return "", false
}

// phpExtByName 白名单里按名字找。
func phpExtByName(name string) (phpExtPkg, bool) {
	for _, e := range phpExtCatalog {
		if e.Name == name {
			return e, true
		}
	}
	return phpExtPkg{}, false
}

// extNormalize 把 php -m 里的写法归一到扩展名。
// php -m 里加速器叫「Zend OPcache」，而包名和用户嘴里都叫 opcache，
// 不归一就会把已经装好的 opcache 报成没装。
func extNormalize(n string) string {
	n = strings.ToLower(strings.TrimSpace(n))
	n = strings.TrimPrefix(n, "zend ")
	return strings.ReplaceAll(n, " ", "")
}

// phpExtInstalled 这个扩展现在真的可用吗（重新跑一次 php -m，不信缓存）。
func phpExtInstalled(ver, name string) bool {
	want := extNormalize(name)
	for _, e := range phpExtensions(ver) {
		if extNormalize(e.Name) == want {
			return true
		}
	}
	return false
}

// apiPHPExtList 列出"能装什么、装没装"。
// 注意：不在这里查"源里有没有"——每个包查一次要跑一次包管理器，
// 十来个包能把页面拖到十几秒。放到用户点"装"的时候再查。
func apiPHPExtList(w http.ResponseWriter, r *http.Request) {
	ver := strings.TrimSpace(r.URL.Query().Get("version"))
	if !isPHPVersion(ver) {
		failJSON(w, "PHP 版本号不对："+ver, 1)
		return
	}
	installed := map[string]bool{}
	for _, e := range phpExtensions(ver) {
		installed[extNormalize(e.Name)] = true
	}
	pm := detectPkgManager()
	list := make([]map[string]any, 0, len(phpExtCatalog))
	for _, e := range phpExtCatalog {
		names := extPkgNames(e, ver, pm.isRPM())
		list = append(list, map[string]any{
			"name":      e.Name,
			"label":     e.Label,
			"package":   names[0],
			"installed": installed[extNormalize(e.Name)],
		})
	}
	resp := map[string]any{
		"version":     ver,
		"items":       list,
		"pkg_manager": string(pm),
	}
	if pm == "" {
		resp["message"] = "这台机器上没找到 apt / dnf / yum，装不了软件包。可以手动装。"
	}
	okJSON(w, resp, "ok")
}

// apiPHPExtInstall 装一个扩展。一次只装一个。
var phpExtJob = &bgJobState{}

// phpExtInstallRun 真干活那一段。抽成变量：测试里换成假的，
// 免得点一下真去 apt 装包（几十秒到几分钟）。
var phpExtInstallRun = phpExtInstallSteps

// phpExtInstallSteps 装包 → reload PHP → 再真探一遍"扩展到底有没有"。
// stage 用来给页面报进度，nil 就是不要进度。
func phpExtInstallSteps(ver string, ext phpExtPkg, pkg string, stage func(string)) error {
	say(stage, "正在装 "+pkg+"（这一步要下一会儿，别关页面）")
	if err := pkgInstall(4*time.Minute, pkg); err != nil {
		return fmt.Errorf("装 %s 失败了。系统给的提示：%v", pkg, err)
	}

	// 装完 reload，让新扩展立刻生效
	reloaded := false
	if svc := phpServiceFor(ver); svc != "" {
		say(stage, "包装好了，正在让 PHP 读一遍")
		if _, code, rerr := runRoot("systemctl", []string{"reload", svc}, 30*time.Second); rerr == nil && code == 0 {
			reloaded = true
		}
	}

	// 不光看"装完了"，还要真探一遍：包装上了但没启用（有些系统要 phpenmod）也会白忙
	if !phpExtInstalled(ver, ext.Name) {
		msg := "包装上了，但 PHP 里还是看不到「" + ext.Name + "」。\n" +
			"多半是这个扩展要单独启用（Debian 系用 phpenmod），或者装的包跟当前 PHP 版本对不上。"
		if reloaded {
			msg += "建议到服务器上看一眼 php-fpm 的日志。"
		}
		return fmt.Errorf("%s", msg)
	}
	if reloaded {
		phpExtJob.setFinal("「" + ext.Name + "」装好了，已经生效")
	} else {
		phpExtJob.setFinal("「" + ext.Name + "」装好了，但 PHP 服务没重载成功，重启 php-fpm 之后才生效")
	}
	return nil
}

// apiPHPExtInstall 点「安装扩展」。
//
// 以前这里同步跑到底：查源、apt/dnf 装包（几分钟）、reload，全程还占着全局写锁。
// 现在只把"能当场判断的"放在请求里（版本、扩展名、装没装、源里有没有），
// 真正装包丢后台，页面轮询 /api/php/extensions/job 看进度。
func apiPHPExtInstall(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	ver := strings.TrimSpace(strVal(m, "version"))
	name := strings.TrimSpace(strVal(m, "name"))
	if !isPHPVersion(ver) {
		failJSON(w, "PHP 版本号不对："+ver, 1)
		return
	}
	ext, ok := phpExtByName(name)
	if !ok {
		failJSON(w, "这个扩展不在能代装的名单里："+name+"。要装别的，用命令行装", 1)
		return
	}
	pm := detectPkgManager()
	if pm == "" {
		failJSON(w, "这台机器上没找到 apt / dnf / yum，装不了。请手动装", 1)
		return
	}
	if phpExtInstalled(ver, ext.Name) {
		failJSON(w, "「"+ext.Name+"」已经装好了，不用再装", 1)
		return
	}

	// 装软件包属于"动系统"，要过三档保护（只看不动 / 改前确认 / 完全放开）
	if !sysGuardGate(w, r, "给 PHP "+ver+" 装扩展「"+ext.Name+"」") {
		return
	}

	names := extPkgNames(ext, ver, pm.isRPM())

	// 第一道闸：源里有这个包吗？没有就到此为止，绝不硬装。
	// 硬装的后果是拉进不匹配的版本，把机器上整个 PHP 换掉——那不是修，是砸。
	idx, found := pkgKnownIdx(pm, names, ext.Name)
	if !found {
		failJSON(w, "你的软件源里没有「"+ext.Name+"」对应的包（试过："+strings.Join(names, "、")+"）。\n"+
			"这种情况要先给系统加软件源（比如 remi、EPEL），再回来装。面板不替你乱加源——加错源会把整个 PHP 换掉。\n"+
			"要装的话，把这条命令拿去服务器上跑：\n  "+installHint(pm, names[0]), 1)
		return
	}

	pkg := names[idx]

	key := "php" + ver + ":" + ext.Name
	label := "PHP " + ver + " 扩展「" + ext.Name + "」"
	if !startBGJob(phpExtJob, key, label, sessionOf(r).Username, "装PHP扩展", func(stage func(string)) error {
		return phpExtInstallRun(ver, ext, pkg, stage)
	}) {
		failJSON(w, "正在装另一个扩展（"+phpExtJob.runningKey()+"），等它装完再点这个", 1)
		return
	}
	okJSON(w, map[string]any{"started": true, "name": ext.Name, "package": pkg},
		"开始装了，页面会显示进度，关掉页面也不影响安装")
}

// apiPHPExtJob 前台轮询：这个扩展现在装到哪一步了、成没成。
func apiPHPExtJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, phpExtJob.snapshot(), "ok")
}

// installHint 给用户一条能直接复制去跑的命令。装不上的时候有这条比干瞪眼强。
func installHint(pm pkgManager, pkg string) string {
	if pm == pmApt {
		return "apt-get update && apt-get install -y " + pkg
	}
	return pm.cmd() + " install -y " + pkg
}
