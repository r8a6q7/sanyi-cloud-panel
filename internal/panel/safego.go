package panel

import "log"

// safeGo 启动一个带 panic 保护的后台 goroutine。
//
// Go 里任何 goroutine 只要没接住 panic，整个进程都会崩——面板是常驻服务，
// 一个后台小任务（告警、清理、自检…）出意外就把整个面板带翻，代价太大。
// 所有脱离 HTTP 请求的后台活都走这里，panic 只记日志、不崩进程。
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("后台任务「%s」panic，已拦下未影响面板：%v", name, r)
			}
		}()
		fn()
	}()
}
