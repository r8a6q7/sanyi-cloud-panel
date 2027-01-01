package panel

// 对外文字里不点别家面板的名号。
//
// 面板能接管别的面板已经装好的站，这是兼容迁移，法律上站得住；但把别人的
// 品牌名成片写在界面、说明书、公开文档里，观感上像借人家的名头，也容易被人
// 揪字眼。所以统一口径：只说"其他面板/旧面板"，技术路径照旧按目录结构走
// （功能一点没少，用户该看到的信息也还在）。
//
// 这条测试是防回退：以后谁再往这些文件里写那几个字，闸门当场红。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoOtherPanelBrandInPublicText(t *testing.T) {
	forbidden := "\u5b9d\u5854" // 别家面板的品牌名，拆成码点写，免得这个文件自己成为漏网的

	// 代码搬到 internal/panel 了，对外资料和模板还在仓库根，往上两级去找。
	root := filepath.Join("..", "..")
	docs := []string{
		"README.md", "internal/panel/assets/使用说明书.md", "SECURITY.md", "ROADMAP.md", "CHANGELOG.md",
		"LICENSE.zh.md", "对外API说明.md", "手动安装教程.md",
		"bt-export.sh", "install.sh",
	}
	files := make([]string, 0, len(docs)+8)
	for _, f := range docs {
		files = append(files, filepath.Join(root, f))
	}
	if tpls, err := filepath.Glob(filepath.Join(root, "web", "templates", "*.html")); err == nil {
		files = append(files, tpls...)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue // 有的文件可能不在这个环境里，跳过
		}
		if strings.Contains(string(b), forbidden) {
			t.Errorf("%s 里还写着别家面板的名字，统一改成「其他面板/旧面板」", f)
		}
	}
}

// 迁移页该有的东西一个都不能少（这次改文案最容易顺手删掉一块）。
func TestMigratePageStillComplete(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "templates", "migrate.html"))
	if err != nil {
		t.Fatalf("读不到迁移页模板：%v", err)
	}
	s := string(b)
	for _, want := range []string{
		"从其他面板搬过来",                                       // 页面标题
		"result-wrap", "rescan-btn", "pkg-wrap", "btcmd", // 扫描结果、重扫、上传包、迁移命令
		"copyCmd", "pickPkg", // 复制命令、选包
		"sanyi-migrate-", // 打包出来的文件名
	} {
		if !strings.Contains(s, want) {
			t.Errorf("迁移页少了 %q", want)
		}
	}
}
