#!/bin/sh
# 直接碰文件的调用，有没有新增，靠这个脚本卡住，不靠记性。
#
# 管的是什么：internal/panel 下所有 os.ReadFile / os.WriteFile / os.Open /
# os.RemoveAll / os.Rename / os.Chmod 这类调用。这些地方一旦拿错路径，
# 面板是 root 身份，后果不是报错而是把别人的东西读走或删掉。
#
# 为什么不用 CodeQL 挡这件事（2027-01-01 的结论，留着免得以后再走一遍）：
# 本项目的路径净化全在自己写的封装里——safefs.go 的 relIn/withRootAt/os.Root，
# files_scope.go 的 pathIn/within。CodeQL 不认这些函数，也不认 Go 1.24 才有的
# os.Root，于是一律当"没净化"，一次报出三百多条路径注入，真正该看的那几条
# 就淹在噪音里了。自己写个脚本反而准：它只说一句"这处调用是新的，登记过没有"。
#
# 机制照搬 scripts/routes_baseline.txt：基线 = 现状冻结。新增的调用要先登记，
# 登记这个动作本身逼着人想一句"这个路径从哪来、过没过 safefs"。
# 删掉调用不用改基线，脚本会提示基线里有已经消失的条目（可以顺手清）。
#
#   sh scripts/pathcheck.sh            # 检查：有新增就退出 1
#   sh scripts/pathcheck.sh --update   # 把当前现状写回基线（提交里要说清为什么）
#
# 退出码：0 通过 / 1 有未登记的新调用

set -u
cd "$(dirname "$0")/.." || exit 1

BASE="scripts/path_baseline.txt"
CUR="/tmp/pathcheck_current.txt"
DEL="/tmp/pathcheck_gone.txt"

if ! command -v python3 >/dev/null 2>&1; then
	echo "! 没装 python3，跳过路径检查"
	exit 0
fi

python3 - "$CUR" <<'PYEOF'
import os, re, sys

out = sys.argv[1]
root = 'internal/panel'

# 只认真正动文件系统的那些。os.Stat 也列进来：它看着无害，但拿错路径的话，
# 后面紧跟着的读或删通常也就跟着错了。
CALL = re.compile(
    r'\b(?:os|ioutil)\.(ReadFile|WriteFile|OpenFile|Open|Remove|RemoveAll|MkdirAll|'
    r'Rename|Chmod|Chown|Lchown|Lstat|Stat|ReadDir|Symlink|Readlink|Link|Create|'
    r'CreateTemp|MkdirTemp|Truncate)\(')

rows = []
for dirpath, _, files in os.walk(root):
    for fn in sorted(files):
        if not fn.endswith('.go') or fn.endswith('_test.go'):
            continue
        p = os.path.join(dirpath, fn)
        try:
            src = open(p, encoding='utf-8', errors='replace').read().split('\n')
        except OSError:
            continue
        func = '(文件顶层)'
        for i, line in enumerate(src, 1):
            s = line.strip()
            if s.startswith('func '):
                func = s[5:].split('(')[0].strip()
            if s.startswith('//') or s.startswith('*'):
                continue
            m = CALL.search(line)
            if not m:
                continue
            # 指纹里带函数名和规范化后的那一行：行号会随改动漂移，
            # 加了行号基线就天天要重写；不带函数名又分不清同名调用。
            norm = re.sub(r'\s+', ' ', s)
            rows.append('%s\t%s\t%s\t%s' % (p, func, m.group(1), norm))

# 同一函数里同一行文本只留一条（多行语句会重复命中）
rows = sorted(set(rows))
open(out, 'w', encoding='utf-8').write('\n'.join(rows) + ('\n' if rows else ''))
print('扫到路径调用 %d 处' % len(rows))
PYEOF

if [ ! -s "$CUR" ]; then
	echo "! 一处都没扫到，脚本本身可能坏了，先别信这个结论"
	exit 1
fi

if [ "${1:-}" = "--update" ]; then
	cp "$CUR" "$BASE"
	echo "基线已更新：$BASE（$(wc -l < "$BASE") 处）"
	exit 0
fi

if [ ! -f "$BASE" ]; then
	echo "没找到 $BASE，先跑一次 sh scripts/pathcheck.sh --update 建基线"
	exit 1
fi

# 差集交给 python 做：comm 要求两边严格同一套排序，而 python 的排序和 shell 的
# locale 排序天生不一致（含 tab 的行尤其容易错位），一错位就冒出满屏假新增。
python3 - "$CUR" "$BASE" "$DEL" <<'PYEOF'
import sys
cur_p, base_p, del_p = sys.argv[1], sys.argv[2], sys.argv[3]
cur = [l.rstrip('\n') for l in open(cur_p, encoding='utf-8') if l.strip()]
base = [l.rstrip('\n') for l in open(base_p, encoding='utf-8') if l.strip()]
new = sorted(set(cur) - set(base))
gone = sorted(set(base) - set(cur))
open('/tmp/pathcheck_new.txt', 'w', encoding='utf-8').write('\n'.join(new) + ('\n' if new else ''))
open(del_p, 'w', encoding='utf-8').write('\n'.join(gone) + ('\n' if gone else ''))
PYEOF

if [ -s /tmp/pathcheck_new.txt ]; then
	echo ""
	echo "新增了没登记的路径操作（下面每一条都要先问一句：这个路径过没过 safefs）："
	while IFS= read -r l; do
		printf '   %s\n' "$(printf '%s' "$l" | tr '\t' ' ')"
	done < /tmp/pathcheck_new.txt
	echo ""
	echo "确认安全后跑 sh scripts/pathcheck.sh --update 登记；路径来路不正就改代码。"
	exit 1
fi

if [ -s "$DEL" ]; then
	echo "（基线里有 $(wc -l < "$DEL") 处已经不在代码里了，顺手 --update 清一下更干净）"
fi

echo "路径操作检查通过：没有未登记的调用。"
exit 0
