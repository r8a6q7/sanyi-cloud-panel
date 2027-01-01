#!/bin/sh
# 文档跟不跟得上代码，靠这个脚本卡，不靠记性。
#
# 只做三件事，全是 grep/sort/comm，不跑 go、不编译，几毫秒，不占 CNB 核时：
#   1. 代码里新出现的 /api 路由，必须在《对外API说明》或 openapi.go 里有交代
#   2. web/templates 里新出现的页面，它的中文页标题必须能在《使用说明书》里找到
#   3. 改了代码或页面却没动 CHANGELOG，只提醒，不拦
#   4. 文档里的相对链接必须点得开（搬目录最容易漏这个，编译和测试都不报）
#
# 想加接口又暂时不写文档？把它加进 scripts/routes_baseline.txt（本次提交里看得见，
# 是个明确的决定），别偷偷绕过去。删除接口同理：把基线里的那行删掉。
#
# 退出码：0 通过 / 1 有必须补的文档

set -u
cd "$(dirname "$0")/.." || exit 1

API_DOC="对外API说明.md"
MANUAL="internal/panel/assets/使用说明书.md"
CHANGELOG_DOC="CHANGELOG.md"
SPEC="internal/panel/openapi.go"
ROUTES_BASE="scripts/routes_baseline.txt"
PAGES_BASE="scripts/pages_baseline.txt"
STYLE_BASE="scripts/style_baseline.txt"

fail=0

# ---------- 1. 路由 ----------
extract_routes() {
	{
		# 注册表里的：mux.HandleFunc("GET /api/xxx", ...)
		grep -E 'mux\.HandleFunc\("(GET|POST|PUT|DELETE|PATCH) /api' internal/panel/server.go \
			| sed -n 's/.*mux\.HandleFunc("[A-Z]* \(\/api[^"]*\)".*/\1/p'
		# 老式 if 分流里的：if method == GET && path == "/api/xxx"
		grep -E 'path == "/api' internal/panel/server.go \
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

# ---------- 7. 模板里的行内 style 只许少、不许多 ----------
# 界面是怎么一点点乱掉的：每次只多加一句 style="font-size:12px"，没人拦，
# 攒到 700 处，改一次配色要翻二十多个文件、还不知道哪个文件覆盖了哪个。
# 这里把每页当前的处数记成基线：降下去可以，涨回来直接失败。
# 规矩写在 style.css「界面结构规范」段：颜色用变量，字号/间距用 --fs-*/--sp-*，
# 重复出现的组合收成工具类（.text-muted / .mt-2 / .row / .help-text …）。
: > /tmp/doccheck_style_now.txt
for f in web/templates/*.html; do
	n=$(basename "$f" .html)
	c=$(grep -o 'style="' "$f" | wc -l | tr -d ' ')
	echo "$n $c" >> /tmp/doccheck_style_now.txt
done
if [ ! -f "$STYLE_BASE" ]; then
	echo "✗ 缺 $STYLE_BASE（每页行内样式处数基线）。生成：sh scripts/doccheck.sh --baseline"
	fail=1
else
	grew=""
	while read -r page base; do
		[ -n "$page" ] || continue
		case $page in \#*) continue;; esac
		now=$(awk -v p="$page" '$1==p{print $2}' /tmp/doccheck_style_now.txt)
		[ -n "$now" ] || now=0
		[ "$now" -gt "$base" ] && grew="$grew  $page.html：$base → $now\n"
	done < "$STYLE_BASE"
	if [ -n "$grew" ]; then
		echo "✗ 这些页面的行内 style 又变多了（只许少，不许多）："
		printf "$grew"
		echo "  补法：颜色/间距/字号别写在页面上，用 style.css 里的工具类和变量；"
		echo "       真要加新组合，先在「界面结构规范」段加一个类，再在页面里写类名。"
		fail=1
	fi
	# 新页面一处都不许有：老页面是历史欠账，新欠账不收
	while read -r page c; do
		[ "$c" -gt 0 ] || continue
		grep -q "^$page " "$STYLE_BASE" && continue
		echo "✗ 新页面 $page.html 里有 $c 处行内 style。新页面一处都不许有。"
		fail=1
	done < /tmp/doccheck_style_now.txt
fi

# ---------- 生成基线 ----------
if [ "${1:-}" = "--baseline" ]; then
	mkdir -p scripts
	cp /tmp/doccheck_routes_now.txt "$ROUTES_BASE"
	cp /tmp/doccheck_pages_now.txt "$PAGES_BASE"
	cp /tmp/doccheck_style_now.txt "$STYLE_BASE"
	echo "已重写基线：$ROUTES_BASE（$(wc -l < "$ROUTES_BASE") 条路由）、$PAGES_BASE（$(wc -l < "$PAGES_BASE") 个页面）、$STYLE_BASE（$(awk '{s+=$2} END{print s+0}' "$STYLE_BASE") 处行内样式）"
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

# ---------- 3. 页面 ↔ 左侧导航 一一对应 ----------
# 页面加了、导航没加，用户就永远找不到它；导航里指到一个不存在的页面，点了就 404。
# 这两头都靠这一条卡住，不靠谁记得去补。
# customers：入口按 D-20261223-14 摘了（页面与接口封存，等有付费客户再开），
# 它现在"页面在、菜单不在"是故意的，别当成漏配。
NO_NAV="login agree 404 500 base client_base client_sites client_renewals client_help customers"
grep -o 'href="/[a-z0-9_-]*" class="nav-item' web/templates/base.html \
	| sed 's|href="/||; s|" class="nav-item$||' | sort -u > /tmp/doccheck_nav.txt

orphan=""
for name in $(cat /tmp/doccheck_pages_now.txt); do
	case " $NO_NAV " in *" $name "*) continue ;; esac
	grep -qx "$name" /tmp/doccheck_nav.txt || orphan="$orphan  web/templates/$name.html（左侧导航里没有入口）
"
done
dangling=""
while read -r key; do
	[ -f "web/templates/$key.html" ] || dangling="$dangling  /$key（导航指向的页面不存在）
"
done < /tmp/doccheck_nav.txt

if [ -n "$orphan" ] || [ -n "$dangling" ]; then
	echo "✗ 页面和导航对不上："
	printf '%s' "$orphan"
	printf '%s' "$dangling"
	echo "  补法：在 web/templates/base.html 里给它归到某个分组下（分组只许这六个："
	echo "        网站、文件与备份、安全与域名、更多工具、面板，外加排第一的首页）。"
	fail=1
else
	echo "· 页面和导航对得上，过。"
fi

# ---------- 4. CHANGELOG 别写成流水账 ----------
# 版本标题重复过（v1.11.0 曾经写了三段），用户看到的是乱码一样的目录；
# 「未发布」段越滚越长也是老毛病。这两个卡死，长段只提醒。
dup=$(grep -E '^## v[0-9]' "$CHANGELOG_DOC" | sort | uniq -d || true)
if [ -n "$dup" ]; then
	echo "✗ CHANGELOG 里同一个版本号写了好几段："
	printf '%s\n' "$dup" | sed 's/^/    /'
	echo "  补法：合成一段，各自的内容用三级标题分开。"
	fail=1
fi

UNREL=$(awk 'BEGIN{n=0} /^## /{n++} n==1{c++} END{print c+0}' "$CHANGELOG_DOC")
if [ "${UNREL:-0}" -gt 90 ]; then
	echo "✗ CHANGELOG 的「未发布」段已经 $UNREL 行，发版说明不该长成这样。"
	echo "  补法：只留「用户能看见的变化」，一条一句；过程细节写进内部资料/决策记录.md。"
	fail=1
fi

awk 'BEGIN{name="";c=0} /^## /{if(name!="" && c>150) printf "%s：%d 行\n", name, c; name=$0; c=0; next} {c++} END{if(name!="" && c>150) printf "%s：%d 行\n", name, c}' "$CHANGELOG_DOC" > /tmp/doccheck_long.txt
if [ -s /tmp/doccheck_long.txt ]; then
	echo "! 这些版本段太长了，下次整理时挑一遍（只提醒）："
	sed 's/^/    /' /tmp/doccheck_long.txt
fi

# ---------- 5. 说明书别出现重复小节 ----------
dupm=$(grep -E '^#{2,4} ' "$MANUAL" | sort | uniq -d || true)
if [ -n "$dupm" ]; then
	echo "✗ 使用说明书里有重复的小节标题："
	printf '%s\n' "$dupm" | sed 's/^/    /'
	echo "  补法：并到同一节里，或者改成不同的名字。"
	fail=1
fi

# ---------- 6. 说明书小节编号必须连号 ----------
# 目的：不许再出现 5.2 → 5.2.5 这种「跳号」，也不许 5.4.1、5.4.2、5.4.5 中间空两格。
# 规则：二级（5.1、5.2…）按章内顺序 +1；三级（5.2.1、5.2.2…）在每个二级下面从 1 开始 +1。
badnum=$(awk '
  match($0, /^### ([0-9]+)\.([0-9]+)(\.([0-9]+))? /, a) {
    ch=a[1]; lv2=a[2]; lv3=a[4];
    if (ch!=lastch) { lastch=ch; last2=0; last3prefix=""; last3=0 }
    if (lv3=="") {
      if (last2 && lv2 != last2+1) printf "  %d 行：%s.%s 应接着上一个写 %s.%d\n", NR, ch, lv2, ch, last2+1
      last2=lv2; last3prefix=""; last3=0
    } else {
      p=ch"."lv2;
      if (p!=last3prefix) { last3prefix=p; last3=0; if (last2==0) last2=lv2 }
      if (lv3 != last3+1) printf "  %d 行：%s.%s 应写成 %s.%d\n", NR, p, lv3, p, last3+1
      last3=lv3
    }
  }' "$MANUAL")
if [ -n "$badnum" ]; then
	echo "✗ 使用说明书的小节编号跳号或乱序："
	printf '%s\n' "$badnum"
	echo "  补法：同一个上级下面的小节从 1 连下来，别插空号；插新节要把后面的顺着改一遍。"
	fail=1
fi

# ---------- 3. CHANGELOG（只提醒） ----------
if git rev-parse --verify HEAD~1 >/dev/null 2>&1; then
	# 上一次提交 + 还没提交的改动一起看：改到一半跑检查时也要提醒到
	changed=$(git diff --name-only HEAD~1 HEAD 2>/dev/null; git status --porcelain 2>/dev/null | awk '{print $NF}')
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

# ---------- 8. 变量：引用了就得有定义，不许靠兜底糊过去 ----------
# 栽过一次：--text-1、--bg-2、--danger、--line 这些从没定义过，
# 页面上写 var(--line, #e3e6ee) 看着没事，其实一直走那个写死的浅灰兜底，
# 暗色主题下白底浅边贴在暗色页面上，很久没人发现。
# 所以：引用必须对得上定义；带兜底的写法一律不许——兜底就是在掩盖变量缺失。
if [ -f web/static/css/style.css ]; then
	grep -o -- '--[a-zA-Z0-9_-]*:' web/static/css/style.css | tr -d ':' | sort -u > /tmp/doccheck_vars_def.txt
	grep -roh -- 'var(--[a-zA-Z0-9_-]*' web/templates web/static/js web/static/css \
		| sed 's/^var(//' | sort -u > /tmp/doccheck_vars_use.txt
	undef=$(comm -23 /tmp/doccheck_vars_use.txt /tmp/doccheck_vars_def.txt)
	if [ -n "$undef" ]; then
		echo "✗ 这些变量在用，但 style.css 里从来没定义过："
		echo "$undef" | sed 's/^/     /'
		echo "  补法：在 :root（和亮色主题）里补定义，或者改用已有的变量。"
		fail=1
	fi
	fb=$(grep -rn -- 'var(--[a-zA-Z0-9_-]*,' web/templates web/static/js web/static/css 2>/dev/null | head -5)
	if [ -n "$fb" ]; then
		echo "✗ 不许写 var(--x, 兜底值)：兜底会把变量不存在这件事盖住："
		echo "$fb" | sed 's/^/     /'
		echo "  补法：变量存在就别兜底；不存在就去补定义或换已有变量。"
		fail=1
	fi
fi

# ---------- 9. 样式只许在 style.css：模板里不许再出现 <style> ----------
# 说明书两页曾各在模板里塞一段 <style> 自造 --line/--card/--sub，
# 跟主站两套变量平行，切主题时只有主站跟着变，这两页还是白底浅灰边。
inline_style=$(grep -l '<style' web/templates/*.html 2>/dev/null)
if [ -n "$inline_style" ]; then
	echo "✗ 模板里又出现 <style> 块了（样式只许写在 style.css）："
	echo "$inline_style" | sed 's/^/     /'
	fail=1
fi

# ---------- 生成基线 ----------
if [ "${1:-}" = "--baseline" ]; then
	cp /tmp/doccheck_routes_now.txt "$ROUTES_BASE"
	cp /tmp/doccheck_pages_now.txt "$PAGES_BASE"
	echo "已重写基线：$ROUTES_BASE（$(wc -l < "$ROUTES_BASE") 条路由）、$PAGES_BASE（$(wc -l < "$PAGES_BASE") 个页面）"
	exit 0
fi

# ---------- 8. 文档里的相对链接必须点得开 ----------
# 搬过目录之后最容易漏的就是 README 里的图：路径是写在正文里的字符串，文件一挪
# 就变成裂图，而编译、vet、测试一个都不报。这里直接去磁盘上找目标。
# 没装 python3 就跳过——不因为环境缺个工具把流水线判红。
if command -v python3 >/dev/null 2>&1; then
	python3 - > /tmp/doccheck_deadlinks.txt 2>/dev/null <<'PYEOF'
import os, re, glob
bad = []
files = [f for f in sorted(glob.glob('**/*.md', recursive=True)) if not f.startswith('vendor/')]
for f in files:
    d = os.path.dirname(f)
    txt = open(f, encoding='utf-8', errors='ignore').read()
    cands = re.findall(r'!?\[[^\]]*\]\(([^)\s]+)\)', txt)
    cands += re.findall(r'src="([^"]+)"', txt)
    for ss in re.findall(r'srcset="([^"]+)"', txt):
        for one in ss.split(','):
            one = one.strip().split(' ')[0]
            if one:
                cands.append(one)
    for l in cands:
        if l.startswith(('http://', 'https://', 'mailto:', '#', 'data:')):
            continue
        l = l.split('#')[0].split('?')[0]
        if not l:
            continue
        if not os.path.exists(os.path.normpath(os.path.join(d, l))):
            bad.append('%s -> %s' % (f, l))
if bad:
    print('文档里有链接点不开（搬过目录就该回头改这些）：')
    for b in bad:
        print('   ' + b)
PYEOF
	if [ -s /tmp/doccheck_deadlinks.txt ]; then
		echo ""
		cat /tmp/doccheck_deadlinks.txt
		fail=1
	fi
else
	echo "! 没装 python3，跳过文档链接检查"
fi

# ---------- 5. 路径操作 ----------
# 直接碰文件的调用（os.ReadFile/os.RemoveAll/...）只许出现在 scripts/path_baseline.txt
# 里登记过的位置。新增一处就要先想一句"这个路径从哪来、过没过 safefs"，想清楚了
# 跑 scripts/pathcheck.sh --update 登记。为什么不用 CodeQL 干这件事：见 pathcheck.sh 开头。
if [ -f scripts/pathcheck.sh ]; then
	if ! sh scripts/pathcheck.sh; then
		fail=1
	fi
fi

if [ "$fail" = "1" ]; then
	echo ""
	echo "闸门没过，这次先别推。上面列的补完再提。"
	exit 1
fi

echo "文档检查通过。"
exit 0
