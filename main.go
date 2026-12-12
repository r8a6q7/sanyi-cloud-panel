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
	"syscall"
	"time"
)

func main() {
	// 子命令：安装体检，不加载台账、不启动服务，保持只读
	if len(os.Args) > 1 && os.Args[1] == "precheck" {
		os.Exit(runPrecheck(os.Args[2:]))
	}

	port := flag.Int("port", Port, "面板监听端口")
	host := flag.String("host", Host, "监听地址（默认 0.0.0.0）")
	resetPw := flag.Bool("reset-password", false, "把管理员密码重置为默认密码后退出（忘了密码时用）")
	flag.Parse()

	if *port > 0 {
		Port = *port
	}
	if *host != "" {
		Host = *host
	}

	db = loadStore()
	// 清掉回收站里过期的东西
	purgeExpiredTrash()

	// 忘了密码的救命开关：只能在服务器上以 root 执行，
	// 重置成出厂密码并把“默认密码”提醒重新打开。
	if *resetPw {
		if len(db.Users) == 0 {
			fmt.Println("没有找到管理员账号，已退出")
			os.Exit(1)
		}
		u := &db.Users[0]
		u.Password = hashPassword(DefaultAdminPass)
		u.SessToken = randomToken() // 旧登录一并失效
		u.Status = 1
		db.Settings["default_password_in_use"] = "1"
		db.save()
		fmt.Printf("已重置：账号 %s 密码 %s（登录后请立刻改掉）\n", u.Username, DefaultAdminPass)
		fmt.Println("提示：如果面板服务正在运行，它内存里还是旧数据，请先重启服务（systemctl restart sanyi-panel）再用新密码登录")
		return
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

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("服务启动失败: %v", err)
	}
	log.Printf("服务已停止")
}
