package panel

// 告警、体检、首页待办里那句「去处理」，点下去必须落在一个真页面上。
//
// 2027-01-01 自查抓到两处：应用相关的四处指到 <code>/apps</code>（那是「常用软件」页，
// 应用托管早就搬去 /hosting 了），连库的两处指到 <code>/database</code>（这个页面压根不存在，
// 点了直接 404）。这类错不崩、不报，只是让人点进去找不到东西，全靠人肉发现——
// 所以钉成测试：链接的目标必须是 web/templates 里有的页面。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestPageLinksPointToRealPages(t *testing.T) {
	// 页面清单就是模板清单：一个模板一个页面，路由名跟文件名一致。
	pages := map[string]bool{"/": true}
	tpls, err := filepath.Glob(filepath.Join("..", "..", "web", "templates", "*.html"))
	if err != nil || len(tpls) == 0 {
		t.Fatalf("读不到模板目录：%v", err)
	}
	for _, f := range tpls {
		base := strings.TrimSuffix(filepath.Base(f), ".html")
		pages["/"+base] = true
	}

	files, _ := filepath.Glob("*.go")
	re := regexp.MustCompile(`(?:Page|Href):\s*"(/[^"]*)"`)
	var bad []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			if !pages[m[1]] {
				bad = append(bad, f+"："+m[1])
			}
		}
	}
	if len(bad) > 0 {
		t.Fatalf("这些「去处理」指向的页面不存在，点了是 404：\n%s\n（页面清单来自 web/templates/*.html）",
			strings.Join(bad, "\n"))
	}
}
