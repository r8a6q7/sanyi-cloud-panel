// 应用商店：一键装环境。
// 之前这一页是「预览版」——四个组件全是 covers=true 但点安装只弹一句「尚未接入」，
// 对小白的实际价值是零。现在每个组件都对应真实的包管理器安装 + 服务启动。
package panel

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

type marketComp struct {
	Key     string
	Name    string
	Desc    string
	Tips    string
	Icon    string
	Bin     string // 用它判断「装没装」
	AptPkgs []string
	RpmPkgs []string // dnf / yum 系（OpenCloudOS、Rocky、Alma、CentOS Stream）
	AptSvc  string
	RpmSvc  string
	Docker  bool // Docker 有专门的安装逻辑（多级兜底），走 dockerInstall
}

var marketComps = []marketComp{
	{
		Key: "nginx", Name: "Nginx", Bin: "nginx", Icon: "nginx",
		Desc:    "Web 服务器，负责跑网站、处理请求",
		Tips:    "Nginx 把访问请求交给你的网站，几乎所有站点都离不开它。装完就会自动启动。",
		AptPkgs: []string{"nginx"}, RpmPkgs: []string{"nginx"},
		AptSvc: "nginx", RpmSvc: "nginx",
	},
	{
		Key: "mysql", Name: "MariaDB（MySQL）", Bin: "mysqld", Icon: "mysql",
		Desc:    "数据库，存放网站数据",
		Tips:    "数据库存网站的正文、会员、订单。装完自动启动，接着去「数据库」页就能建库。",
		AptPkgs: []string{"mariadb-server"}, RpmPkgs: []string{"mariadb-server"},
		AptSvc: "mariadb", RpmSvc: "mariadb",
	},
	{
		Key: "php", Name: "PHP", Bin: "php", Icon: "php",
		Desc:    "脚本语言，跑 PHP 网站",
		Tips:    "WordPress 这类建站程序是 PHP 写的。装完会自动启动 PHP-FPM。",
		AptPkgs: []string{"php", "php-fpm"}, RpmPkgs: []string{"php", "php-fpm"},
		AptSvc: "php*fpm*", RpmSvc: "php*fpm*",
	},
	{
		Key: "redis", Name: "Redis", Bin: "redis-cli", Icon: "redis",
		Desc:    "缓存数据库，加速网站",
		Tips:    "Redis 把常用数据放内存里，网站打开更快。装完自动启动。",
		AptPkgs: []string{"redis-server"}, RpmPkgs: []string{"redis"},
		AptSvc: "redis-server", RpmSvc: "redis",
	},
	{
		Key: "docker", Name: "Docker", Bin: "docker", Icon: "docker",
		Desc:   "容器技术，装应用更简单",
		Tips:   "Docker 用小盒子装应用，互不干扰。装完自动启动，之后去「容器」页能看容器。",
		Docker: true,
	},
}

func marketComponents() []map[string]any {
	list := make([]map[string]any, 0, len(marketComps))
	for _, c := range marketComps {
		list = append(list, map[string]any{
			"key": c.Key, "name": c.Name, "desc": c.Desc, "tips": c.Tips,
			"icon": c.Icon, "installed": isInstalled(c.Bin), "implemented": true,
		})
	}
	return list
}

func apiMarketComponents(w http.ResponseWriter, r *http.Request) {
	okJSON(w, marketComponents(), "ok")
}

// marketInstall 真装一个组件：装包 → 起服务。任何一步没成，都如实说出来。
// 这一步要跑 apt/dnf（几分钟）、systemctl，以前整段占着全局写锁，
// 点一下「安装」，全站面板跟着等好几分钟。现在由 market_job.go 放到后台跑，
// 这里只留"干活"本身；stage 回调用来给页面报进度，nil 就是不要进度。
func marketInstall(key string) error {
	return marketInstallSteps(key, nil)
}

// marketInstallSteps 带进度回调的安装流程。stage 会在每一步开始时被调用，
// 传的是一句人话（"正在装系统包（这一步最慢，可能要几分钟）"）。
func marketInstallSteps(key string, stage func(string)) error {
	var comp *marketComp
	for i := range marketComps {
		if marketComps[i].Key == key {
			comp = &marketComps[i]
			break
		}
	}
	if comp == nil {
		return fmt.Errorf("没有这个组件：%s", key)
	}
	if isInstalled(comp.Bin) {
		return fmt.Errorf("%s 已经装好了，不用重复装", comp.Name)
	}
	if comp.Docker {
		say(stage, "正在装 Docker（要下一大包，慢一点）")
		if err := dockerInstall(func(s string) { say(stage, s) }); err != nil {
			return err
		}
		say(stage, "Docker 装好了，正在确认服务起来")
		return nil
	}
	pm := detectPkgManager()
	if pm == "" {
		return fmt.Errorf("认不出这台机器的系统（没有 apt / dnf / yum），装不了")
	}
	pkgs, svc := comp.AptPkgs, comp.AptSvc
	if pm.isRPM() {
		pkgs, svc = comp.RpmPkgs, comp.RpmSvc
	}
	if len(pkgs) == 0 {
		return fmt.Errorf("%s 在这台机器的系统上没有对应的包", comp.Name)
	}
	say(stage, "正在装系统包（这一步最慢，可能要几分钟，别关页面也别重启）")
	if err := pkgInstall(10*time.Minute, pkgs...); err != nil {
		return fmt.Errorf("装 %s 失败：%v", comp.Name, err)
	}
	// 服务名带版本号的（php8.3-fpm）先按通配查真实名字
	if strings.Contains(svc, "*") {
		if real := svcNameGlob(svc); real != "" {
			svc = strings.TrimSuffix(real, ".service")
		}
	}
	say(stage, "包装好了，正在启动 "+comp.Name+" 服务")
	if err := svcUp(svc); err != nil {
		return fmt.Errorf("%s 装好了，但自动启动没成功：%v。可以重跑一次，或重启服务器试试", comp.Name, err)
	}
	return nil
}

// say 只在调用方给了 stage 回调时才吭声。
func say(stage func(string), msg string) {
	if stage != nil {
		stage(msg)
	}
}
