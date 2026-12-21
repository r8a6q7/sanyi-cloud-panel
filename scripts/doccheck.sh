#!/bin/sh
# 文档跟不跟得上代码，靠这个脚本卡，不靠记性。
#
# 只做三件事，全是 grep/sort/comm，不跑 go、不编译，几毫秒，不占 CNB 核时：
#   1. 代码里新出现的 /api 路由，必须在《对外API说明》或 openapi.go 里有交代
#   2. web/templates 里新出现的页面，它的中文页标题必须能在《使用说明书》里找到
#   3. 改了代码或页面却没动 CHANGELOG，只提醒，不拦
#
# 想加接口又暂时不写文档？把它加进 scripts/routes_baseline.txt（本次提交里看得见，
# 是个明确的决定），别偷偷绕过去。删除接口同理：把基线里的那行删掉。
#
# 退出码：0 通过 / 1 有必须补的文档

set -u
cd "$(dirname "$0")/.." || exit 1

API_DOC="对外API说明.md"
MANUAL="使用说明书.md"
SPEC="openapi.go"
ROUTES_BASE="scripts/routes_baseline.txt"
PAGES_BASE="scripts/pages_baseline.txt"

fail=0

# ---------- 1. 路由 ----------
extract_routes() {
	{
		# 注册表里的：mux.HandleFunc("GET /api/xxx", ...)
		grep -E 'mux\.HandleFunc\("(GET|POST|PUT|DELETE|PATCH) /api' server.go \
			| sed -n 's/.*mux\.HandleFunc("[A-Z]* \(\/api[^"]*\)".*/\1/p'
		# 老式 if 分流里的：if method == GET && path == "/api/xxx"
		grep -E 'path == "/api' server.go \
			| sed -n 's/.*path == "\(\/api[^"]*\)".*/\1/p'
	} | sed 's:/*$::' | sort -u
}

extract_routes > /tmp/doccheck_routes_now.txt

for f in web/templates/*.html; do
	[ -f "$f" ] || continue
	basename "$f" .html
done | sort -u > /tmp/doccheck_pages_now.txt


# ---------- 公开仓库只许放对外内容 ----------
# 这个仓库是公开的：任何人打开都能看见每一行。内部台账、内部约定、内部计划、
# 测试过程与结果，一律不许进 git（放仓库同级的「内部资料」目录，那是本机的事）。
# 这条检查故意做成硬失败：漏一次就是把内部记录又挂到公网上了。
INTERNAL=$(git ls-files 2>/dev/null | grep -E '^(待办清单\.md|AGENTS\.md|ROADMAP\.md|sanyi-live|sanyi-panel-linux-amd64|sanyi-panel-linux-arm64)$|^docs/(威胁建模|.*验收测试清单|.*计划-v1)' || true)
if [ -n "$INTERNAL" ]; then
	echo ""
	echo "! 这些内部文件进了公开仓库，必须删掉（移到同级「内部资料」目录）："
	echo "$INTERNAL" | sed 's/^/    /'
	fail=1
fi

# ---------- 生成基线 ----------
if [ "${1:-}" = "--baseline" ]; then
	mkdir -p scripts
	cp /tmp/doccheck_routes_now.txt "$ROUTES_BASE"
	cp /tmp/doccheck_pages_now.txt "$PAGES_BASE"
	echo "已重写基线：$ROUTES_BASE（$(wc -l < "$ROUTES_BASE") 条路由）、$PAGES_BASE（$(wc -l < "$PAGES_BASE") 个页面）"
	exit 0
fi

if [ ! -f "$ROUTES_BASE" ]; then
	echo "✗ 缺 $ROUTES_BASE（当前路由清单）。生成：sh scripts/doccheck.sh --baseline"
	exit 1
fi

sort -u "$ROUTES_BASE" > /tmp/doccheck_routes_base.txt
comm -23 /tmp/doccheck_routes_now.txt /tmp/doccheck_routes_base.txt > /tmp/doccheck_routes_new.txt
comm -13 /tmp/doccheck_routes_now.txt /tmp/doccheck_routes_base.txt > /tmp/doccheck_routes_gone.txt

if [ -s /tmp/doccheck_routes_new.txt ]; then
	missing=""
	while read -r p; do
		# 文档或 OpenAPI 里认了这条就算有交代。openapi 的键不带 /api 前缀。
		short=$(printf '%s' "$p" | sed 's:^/api::')
		if grep -Fq "$p" "$API_DOC" || grep -Fq "\"$short\"" "$SPEC"; then
			continue
		fi
		missing="$missing  $p
"
	done < /tmp/doccheck_routes_new.txt
	if [ -n "$missing" ]; then
		echo "✗ 新加了接口，但文档里没交代："
		printf '%s' "$missing"
		echo "  补法：写进 $API_DOC 的接口清单（顺手在 $SPEC 里加一条），"
		echo "        或者加进 $ROUTES_BASE 表示这次先不对外。"
		fail=1
	else
		echo "· 新接口都在文档里，过。"
	fi
fi

if [ -s /tmp/doccheck_routes_gone.txt ]; then
	echo "! 这些接口代码里没了，文档/基线里还留着，抽空清一下："
	sed 's/^/    /' /tmp/doccheck_routes_gone.txt
fi

# ---------- 2. 页面 ----------
if [ ! -f "$PAGES_BASE" ]; then
	echo "✗ 缺 $PAGES_BASE（当前页面清单）。生成：sh scripts/doccheck.sh --baseline"
	exit 1
fi

sort -u "$PAGES_BASE" > /tmp/doccheck_pages_base.txt

comm -23 /tmp/doccheck_pages_now.txt /tmp/doccheck_pages_base.txt > /tmp/doccheck_pages_new.txt

if [ -s /tmp/doccheck_pages_new.txt ]; then
	pagebad=""
	while read -r name; do
		f="web/templates/$name.html"
		title=$(sed -n 's/.*{{define "page_title"}}\(.*\){{end}}.*/\1/p' "$f" | head -1)
		# 少数页面的说明书叫法跟页标题不一样，这里对一下
		needle="$title"
		case "$name" in
			backup) needle="备份" ;;
		esac
		if [ -z "$title" ]; then
			pagebad="$pagebad  $name（没有中文页标题，没法自动对说明书）
"
			continue
		fi
		if ! grep -Fq "$needle" "$MANUAL"; then
			pagebad="$pagebad  $name（页标题「$title」在说明书里找不到）
"
		fi
	done < /tmp/doccheck_pages_new.txt
	if [ -n "$pagebad" ]; then
		echo "✗ 新加了页面，但说明书里没有它："
		printf '%s' "$pagebad"
		echo "  补法：在 $MANUAL 第 5 章补一节，标题里带上页面自己的名字。"
		fail=1
	else
		echo "· 新页面都在说明书里，过。"
	fi
fi

# ---------- 3. CHANGELOG（只提醒） ----------
if git rev-parse --verify HEAD~1 >/dev/null 2>&1; then
	changed=$(git diff --name-only HEAD~1 HEAD 2>/dev/null)
	code=0
	changelog=0
	for f in $changed; do
		case "$f" in
			*.go|web/templates/*.html) code=1 ;;
			CHANGELOG.md) changelog=1 ;;
		esac
	done
	if [ "$code" = "1" ] && [ "$changelog" = "0" ]; then
		echo "! 这次改了代码/页面，CHANGELOG 没动。用户看得到的变化最好记一笔。"
	fi
fi

# ---------- 生成基线 ----------
if [ "${1:-}" = "--baseline" ]; then
	cp /tmp/doccheck_routes_now.txt "$ROUTES_BASE"
	cp /tmp/doccheck_pages_now.txt "$PAGES_BASE"
	echo "已重写基线：$ROUTES_BASE（$(wc -l < "$ROUTES_BASE") 条路由）、$PAGES_BASE（$(wc -l < "$PAGES_BASE") 个页面）"
	exit 0
fi

if [ "$fail" = "1" ]; then
	echo ""
	echo "文档没跟上，这次先别推。补完再提。"
	exit 1
fi

echo "文档检查通过。"
exit 0
