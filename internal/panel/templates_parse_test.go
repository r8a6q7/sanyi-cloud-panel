package panel

import (
	"os"
	"path/filepath"
	"testing"
	"text/template"
)

// 改模板时的第一道保险：至少每个文件都能被 Go 模板引擎读进去。
// 这一条拦不住 HTML 标签不配平（模板语法对，HTML 可能是坏的），
// 但能拦住 {{if 少了 end}}、函数名打错、{{end}} 多一个这类一改就白页的错。
// 上一轮在 backup.html 里漏过一个 </details>，靠正则数标签才发现；
// 这一轮在 settings.html 里差点把 <table> 开头删掉，靠肉眼回看才发现。
// 函数表跟 render 那边保持一致，少了就报"function not defined"。
func TestTemplatesParse(t *testing.T) {
	funcs := template.FuncMap{
		"upper":        func(s string) string { return s },
		"len":          func(v any) int { return 0 },
		"userName":     func() string { return "" },
		"customerName": func() string { return "" },
		"hasWP":        func() bool { return false },
	}
	files, err := filepath.Glob(filepath.Join("..", "..", "web", "templates", "*.html"))
	if err != nil || len(files) == 0 {
		t.Fatalf("没找到模板文件：err=%v", err)
	}
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读不了 %s：%v", f, err)
		}
		if _, err := template.New(filepath.Base(f)).Funcs(funcs).Parse(string(body)); err != nil {
			t.Errorf("%s 模板解析不过：%v", f, err)
		}
	}
}
