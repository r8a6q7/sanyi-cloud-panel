#!/bin/sh
# 要动目录、改名、搬文件之前，先跑这个。
#
# 它不拦人，只把「这次会碰到哪些编译器看不见的引用」列出来，列完再动手。
#
# 为什么要有它：搬源码时真正会坏的从来不是代码本身——编译器会当场喊。
# 坏的是那些「指向文件的字符串」：embed 进来的资源、运行期按当前目录算的路径、
# 测试里读仓库文件的相对路径、流水线和脚本里写死的路径、文档里的图片链接。
# 这些编译器一个都看不见，只有真跑起来才炸，而且炸得很晚。
#
# 用法：sh scripts/premove.sh
# 退出码：一律 0。这是清单工具，不是闸门；死链的硬检查在 scripts/doccheck.sh。

set -u
cd "$(dirname "$0")/.." || exit 1

LINE=40

sec() {
	echo ""
	echo "=============== $1 ==============="
}

# 每段都排除 vendor/：那是第三方代码，搬自己的目录碰不到它。
g() {
	grep -rn --exclude-dir=vendor --exclude-dir=.git "$@" . 2>/dev/null
}

sec "1. 编进二进制的资源（go:embed 只能引用同目录及子目录，不许 ..）"
g --include=*.go 'go:embed' | head -$LINE
echo "（搬走这些文件时必须连带搬资源，否则编译直接失败）"

sec "2. 运行期按当前工作目录算的路径（只看非测试文件）"
# 测试里那种 DataDir = t.TempDir() 是一次性的，不是参照点，会把真正的初始化逻辑淹掉。
g --include=*.go -E '(BaseDir|TemplateDir|StaticDir|DataDir)[[:space:]]*=' \
	| grep -v '_test\.go:' | head -$LINE
echo "（这类路径跟着进程的 cwd 走，测试和生产的 cwd 不一样，搬目录会换掉参照点）"

sec "3. 测试里按包名或文件名解析源码的地方"
g --include=*_test.go -E 'ParseDir|parser\.ParseFile|pkgs\[' | head -$LINE
echo "（包名一改，pkgs[\"main\"] 这种取法就取不到，测试会静默跳过或直接失败）"

sec "4. 测试里把字面量路径直接交给读文件函数"
g --include=*_test.go -E '(ReadFile|Open|ReadDir|WalkDir|Stat)\("' | head -$LINE
echo "（只列字面量；写成 filepath.Join 拼出来的抓不到，靠第 5 条的流程兜）"

sec "5. 仓库外的写死路径：脚本、流水线、装机脚本"
grep -n -E '\.go\b|web/|screenshots|internal/' \
	scripts/*.sh *.sh .cnb.yml .github/workflows/*.yml 2>/dev/null | head -$LINE
echo "（这些不在 go 的视野里，改名或搬目录后要手工跟着改）"

sec "动手前先记住这两条"
cat <<'TIP'
- 别一次搬完。按子系统分四到五批，每批搬完立刻跑一遍：
      go test -count=1 ./...
  红了范围就锁死在这一批里。第 4 条抓不到的情况全靠这个兜底。
- 每批搬完再跑一遍：sh scripts/doccheck.sh
  文档里的死链是硬失败，搬目录最容易漏的就是 README 里的图。
TIP
echo ""
exit 0
