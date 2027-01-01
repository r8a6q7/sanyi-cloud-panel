// 三亿控云 Sanyi Cloud Panel - Go 版启动入口
// 用法： go build -o sanyi-panel . && ./sanyi-panel --port 8888
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	// 子命令：安装体检，不加载台账、不启动服务，保持只读
	if len(os.Args) > 1 && os.Args[1] == "precheck" {
		os.Exit(runPrecheck(os.Args[2:]))
	}
	// 子命令：数据库连接自检，只说两条路通不通、要不要切模式
	if len(os.Args) > 1 && os.Args[1] == "db-check" {
		os.Exit(runDBCheck(os.Args[2:]))
	}
	// 子命令：开机把面板记着的 iptables 规则补回来（只有那个 oneshot 服务会调它）
	if len(os.Args) > 1 && os.Args[1] == "restore-firewall" {
		os.Exit(runFirewallRestore())
	}

	port := flag.Int("port", Port, "面板监听端口")
	host := flag.String("host", Host, "监听地址（默认 0.0.0.0）")
	resetPw := flag.Bool("reset-password", false, "把管理员密码重置为默认密码后退出（忘了密码时用）")
	flag.Parse()

	// 命令行显式给了 --host 的优先级最高，专门用来救急：
	// 万一哪天 HTTPS 配坏了连不上，加 --host 0.0.0.0 就能从 IP 直连进来。
	explicitHost := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "host" {
			explicitHost = true
		}
	})

	if *port > 0 {
		Port = *port
	}
	if *host != "" {
		Host = *host
	}

	db = loadStore()

	// 上一轮开机如果靠服务把 iptables 规则补回来了，这里把开机标识对齐，
	// 否则页面会把这些刚补回来的规则报成"重启后丢了"。
	fwPersistApplyMarker()
	// 补规则的服务跟面板是并行起来的，上面这一下很可能早于结果文件落盘。
	// 后台再盯一会儿：一旦看到"这一轮开机"的结果就补一次对账。
	go fwPersistWatchMarker()

	// 临时文件挪到数据目录：上传大包、还原数据库时先把 /tmp 撑满的坑，
	// 在这里一次性堵上。要在任何上传/还原动作之前接好。
	setupPanelTmp()

	// 「整机只读」开关读回内存：中间件在每个请求上都要判断，不能每次都去台账里翻。
	readonlyLoad()

	// 上次证书申请的结果读回来：用户关掉页面再进来，或者面板重启过，
	// 也得能看见"上次成没成、卡在哪一步"。
	loadSSLJob()
	// 一条龙那边也一样：跑一半被重启，回来得看得见"停在哪一步"。
	loadOnboardJob()
	// 装 PHP 版本的进度同理：装包要几分钟，用户很可能中途关页面甚至重启面板。
	loadPHPInstall()

	// 日志同时写一份到 data/logs/panel.log。要在别的启动动作之前接上，
	// 后面那些"没摆上、被修正了"的提醒才留得下来。
	setupPanelLog()

	// 上一次跑出来的错误记录读回来，设置页一开就有东西看。
	loadFeedback()
	startFeedbackFlusher()

	// 开过面板 HTTPS 之后面板只监听回环，公网只能从 nginx 的 443 进来，
	// 避免有人绕过 HTTPS 直连 8888 把密码裸传出去。
	if v := panelListenSetting(explicitHost); v != "" {
		Host = v
	}
	// 清掉回收站里过期的东西
	purgeExpiredTrash()
	// 站点日志的轮转规则：升级上来的老机器也要补齐，不然日志会一直长到撑满盘
	if err := ensureLogrotateConf(); err != nil {
		log.Printf("站点日志轮转规则没摆上（%v），日志会一直长，建议手动看一眼 %s", err, logrotateConfPath())
	} else {
		log.Printf("站点日志轮转已就位：单文件超 %dM 或每天换新，最多留 %d 份", logrotateSizeM, logrotateKeep)
	}

	// 上次 AI 部署要是赶上重启、断电，目录可能停在“旧的挪走了、新的没就位”
	// 这种半天吊状态。趁还没接请求，先按恢复记录收尾。
	aiRecoverInterrupted()
	// 等人确认的发布单放太久就作废，别让一个陈年按钮还能点。
	aiExpireWaitingDeployments()

	// 忘了密码的救命开关：只能在服务器上以 root 执行，
	// 重置成出厂密码并把“默认密码”提醒重新打开。
	if *resetPw {
		if len(db.Users) == 0 {
			fmt.Println("没有找到管理员账号，已退出")
			os.Exit(1)
		}
		u := &db.Users[0]
		newPw := randomPassword(16)
		u.Password = hashPassword(newPw)
		u.SessToken = randomToken() // 旧登录一并失效
		u.Status = 1
		settingSet("default_password_in_use", "1")
		db.save()
		pwFile := filepath.Join(DataDir, "initial_password.txt")
		_ = os.WriteFile(pwFile, []byte("账号："+u.Username+"\n密码："+newPw+
			"\n\n这是重置后的临时密码，登录后必须先改掉。\n"), 0o600)
		fmt.Printf("已重置：账号 %s，临时密码 %s\n", u.Username, newPw)
		fmt.Printf("密码也写在了 %s（改完密码自动删除）\n", pwFile)
		fmt.Println("提示：如果面板服务正在运行，它内存里还是旧数据，请先重启服务（systemctl restart sanyi-panel）再用新密码登录")
		return
	}
	// 上次切 HTTPS 如果没站稳（nginx 没起来、配置被删），这里会自动退回 HTTP，
	// 免得用户被永久锁在门外。
	panelHTTPSBootCheck()
	// 面板自己的端口如果被某个站点配置占着，先把它挪开。
	// 不然接下来 listen 会失败、进程直接退出，用户连界面都进不去。
	rescuePanelPort()
	// 老版本生成的站点配置可能缺 .php 拦截段。趁还没接请求，先补一遍，
	// 这样不会和"正在改站"的操作撞车。
	repairSiteConfsOnBoot()
	// 老版本写的定时任务文件里没有"跑完记个时间"这一句，页面上的上次执行会一直空着。
	// 启动时统一重写一遍，用户不用挨个点开编辑才恢复。
	// 上次清理隔离残留时池删了、php-fpm 却没 reload 成的，启动时补一次：
	// 不补的话那份池会在 php-fpm 内存里一直跑到下次重启。
	if n := sisoReloadPending(); n > 0 {
		log.Printf("补上了 %d 个 PHP 版本的重新加载", n)
	}
	if n := resyncCronFiles(); n > 0 {
		log.Printf("已刷新 %d 个系统定时任务文件（补上执行时间记录）", n)
	}
	// 站点配置和证书对一遍账：证书文件被手工清了、或证书加了配置没跟上，
	// 都会导致 https 打不开、甚至 nginx -t 失败把整机站点带下来。
	if n := syncSiteConfsWithCerts(); n > 0 {
		log.Printf("按证书现状修正了 %d 份站点配置", n)
	}

	log.Printf("三亿控云 Go 版 v%s 启动，监听 %s:%d（演示模式=%v，数据目录=%s）",
		PanelVersion, Host, Port, DemoMode, DataDir)

	// 生产必备：设置各类超时，避免慢连接（slowloris）把连接池占死。
	srv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", Host, Port),
		Handler:           buildHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	log.Printf("访问地址: http://服务器IP:%d", Port)
	// 面板走的是明文 HTTP，登录密码、会话 Cookie 都是裸传。
	// 只要监听在非回环地址上就明确提醒，别让人以为默认就是安全的。
	if Host != "127.0.0.1" && Host != "localhost" && Host != "::1" {
		log.Printf("【安全提醒】面板正在明文 HTTP 上对公网提供服务（监听 %s）。建议：", Host)
		log.Printf("  1) 用 Nginx 反代并配 SSL 证书，只把 127.0.0.1:%d 暴露给本机；", Port)
		log.Printf("  2) 或在云服务器安全组/防火墙里只放行你自己的 IP；")
		log.Printf("  3) 上线后第一件事就是改掉初始密码，别用安装时那个。")
	}

	// 优雅退出：收到 SIGINT/SIGTERM 时等待在途请求结束再停，
	// 避免执行中的写操作被打断导致数据只写了一半。
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		log.Printf("收到退出信号，正在停止服务…")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("优雅退出超时: %v", err)
		}
	}()

	// 服务起来之后再验一次完整链路（nginx → 面板），过了才算 HTTPS 真的可用。
	// 这一步必须在开始监听之后，否则验的是"监听之前的面板"，必然不通。
	startPanelHTTPSVerify()

	// 告警在后台自己转：五分钟看一次，出事才叫人，没事不吵。
	startAlertLoop()

	// 回收站"30 天到期自动清"也要真的自动，不能只在重启时才清。
	startTrashJanitor()

	// 数据库定时备份：按每个库配的周期自己跑，不用系统 cron 掺和。
	startDBBackupLoop()

	// 站点自动备份：给网站文件兜底，到点自己备一份，只留最近几份。
	startSiteAutoBackupLoop()

	// 到期巡检：到期自动换提示页、续费自动恢复。
	startExpiryLoop()

	// 整机负载：CPU 占用与网卡速率后台每秒采一次存着，
	// 页面来问就直接给，不在全局锁里各等 250ms / 500ms。
	startSysRateLoop()

	// 流量账：每分钟记一次这台机器往外发了多少，用来建议档位。
	startTrafficLoop()

	// 邮件提醒：到期前、停站、续费、证书、每日巡检摘要。
	// 只发不收，接现成的邮箱发信口子，不开 25 端口。
	startMailLoop()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("服务启动失败: %v", err)
	}
	log.Printf("服务已停止")
}
