package panel

// PHP 扩展的装与查。
//
// 为什么要做这个：WordPress 上传图片要 gd，连库要 mysqli，装插件要 zip。
// 真机上经常是"PHP 装了，但只装了半个"——网站跑着，一到传图就报错。
// 以前只能 SSH 进去 yum install，小白不知道包叫什么名。
//
// 但是——**装软件包是动系统，不能瞎猜**。所以这里的规矩是：
//   1. 只认下面这张表里的扩展，别的一律不认（不然等于给了个任意装包的口子）
//   2. 装之前先问包管理器"这个包在你现在的源里有吗"，没有就明说"你的源里没有"，
//      绝不硬装（硬装会拉进来不匹配的版本，把整个 PHP 搞坏）
//   3. 一次只装一个，装完 reload php-fpm，再重新探一遍确认真装上了
//
// 拿 OpenCloudOS 9 举例：php-gd / php-bcmath / php-intl / php-soap 源里有；
// php-pecl-redis / php-pecl-imagick 没有（那得加 EPEL 或 remi）。
// 页面会如实显示哪一种情况，不会假装修好了。

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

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
