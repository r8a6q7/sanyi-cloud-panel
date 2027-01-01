#!/bin/sh
# 把当前 HEAD 发成公开镜像：去掉只属于开发环境的东西，推到两个公开仓。
#
# 为什么要有这个脚本：
#   开发在私有仓（cnb dev），它带着流水线配置和测试环境地址；
#   公开仓（GitHub、CNB 公开仓）只放对外内容，不该出现流水线配置。
#   两边内容一样、版本号一样，区别只有下面 EXCLUDE 里这几项。
#
# 用法：sh scripts/publish-public.sh [版本号]
#   不带版本号就从 internal/panel/config.go 的 PanelVersion 读。
set -e
cd "$(dirname "$0")/.."

VER="$1"
if [ -z "$VER" ]; then
  VER=$(sed -n 's/.*PanelVersion *= *"\([0-9][0-9.]*\)".*/\1/p' internal/panel/config.go | head -1)
fi
[ -n "$VER" ] || { echo "读不到版本号，先确认 internal/panel/config.go 里的 PanelVersion"; exit 1; }

EXCLUDE=".cnb.yml .github/workflows/sync-gitee.yml AGENTS.md"

IDX=$(mktemp)
trap 'rm -f "$IDX"' EXIT
GIT_INDEX_FILE=$IDX git read-tree HEAD
for f in $EXCLUDE; do
  GIT_INDEX_FILE=$IDX git rm --cached -q --ignore-unmatch "$f"
done
TREE=$(GIT_INDEX_FILE=$IDX git write-tree)

# 公开仓自己走一条线：上一笔公开提交记在 refs/publics/last 里，
# 不拿开发仓的提交当父节点——否则 .cnb.yml 会以历史的形式继续留在公开仓。
PARENT=""
if git rev-parse -q --verify refs/publics/last >/dev/null 2>&1; then
  PARENT="-p $(git rev-parse refs/publics/last)"
fi
COMMIT=$(git commit-tree "$TREE" $PARENT -m "三亿控云面板 v$VER")

# 出包前自检：公开树里不许有这些只给开发环境用的文件
for f in $EXCLUDE; do
  if git ls-tree -r --name-only "$COMMIT" | grep -qx "$f"; then
    echo "公开树里还有 $f，停下"; exit 1
  fi
done

echo "版本 v$VER，公开提交 $COMMIT"
echo "文件数 $(git ls-tree -r --name-only "$COMMIT" | wc -l)"

git push -f origin "$COMMIT:refs/heads/main"
if [ "$2" != "notag" ]; then
  git push -f origin "$COMMIT:refs/tags/v$VER"
fi
git push -f cnbpub "$COMMIT:refs/heads/main"
if [ "$2" != "notag" ]; then
  git push -f cnbpub "$COMMIT:refs/tags/v$VER"
fi
# Gitee 是国内镜像，国内用户下 GitHub 常常打不开
git push -f gitee "$COMMIT:refs/heads/main"
if [ "$2" != "notag" ]; then
  git push -f gitee "$COMMIT:refs/tags/v$VER"
fi
git update-ref refs/publics/last "$COMMIT"

echo
echo "两个公开仓都推到 v$VER 了。"
echo "GitHub 的 Release 资产要另发：gh release create v$VER ..."
