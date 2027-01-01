// 三亿控云 Sanyi Cloud Panel - Go 版启动入口
// 用法： go build -o sanyi-panel . && ./sanyi-panel --port 8888
//
// 启动逻辑都在 internal/panel（一个包）。这里只留一层薄壳：
// 二进制名、工作目录、命令行参数都不变，用户那边感觉不到任何区别。
package main

import "sanyi-cloud-panel/internal/panel"

func main() { panel.Main() }
