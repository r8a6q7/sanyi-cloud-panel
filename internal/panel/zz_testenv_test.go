package panel

import (
	"os"
	"path/filepath"
)

// 测试环境的基准目录修正。
//
// go test 运行时的当前目录是包目录（internal/panel），而页面模板和静态资源
// 还在仓库根的 web/ 下；config.go 的 init 只认"二进制旁边的 web"或当前目录，
// 所以这里把它拨回仓库根。生产完全不受影响：那边 BaseDir 就是二进制所在目录，
// web/ 一直放在它旁边。
//
// 文件名故意带 zz_ 前缀：同包多个 init 按文件名字母序执行，这样保证在
// config.go 的 init 之后覆盖掉它算出来的路径。
func init() {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(root, "web", "templates")); err == nil {
		TemplateDir = filepath.Join(root, "web", "templates")
	}
	if _, err := os.Stat(filepath.Join(root, "web", "static")); err == nil {
		StaticDir = filepath.Join(root, "web", "static")
	}
}
