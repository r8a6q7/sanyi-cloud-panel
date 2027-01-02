#!/bin/sh
# 把已经打好的发布包传到 GitHub Release。
#
# 为什么要有这个脚本：建 Release、传 5 个文件以前只能开浏览器点，手机上根本没法干。
# 现在走 GitHub 的接口，一条命令完事；凭据由 `sh scripts/auth-github.sh` 一次性授权后存在本机。
#
# 前置：
#   1. sh scripts/release.sh        已经打好 ../sanyi-release-v<版本>/
#   2. git push origin v<版本>   标签已经推上去（没推的话这里会拦住）
#   3. 本机有可用凭据（~/.config/gh/hosts.yml 或环境变量 GH_TOKEN）
#
# 用法：
#   sh scripts/release-gh.sh            传当前 internal/panel/config.go 里的版本
#   sh scripts/release-gh.sh 1.11.12    传指定版本
#
# 重复跑不会出错：已有的 Release 会跳过，缺哪个文件补哪个。
set -e

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

REPO="r8a6q7/sanyi-cloud-panel"
API="https://api.github.com/repos/$REPO"
UP="https://uploads.github.com/repos/$REPO"

VER="${1:-$(sed -n 's/^[[:space:]]*PanelVersion[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' internal/panel/config.go | head -n1)}"
if [ -z "$VER" ]; then
  echo "读不到版本号：internal/panel/config.go 里的 PanelVersion 没找到"; exit 1
fi
TAG="v$VER"
OUT="$ROOT/../sanyi-release-v$VER"

TOKEN="${GH_TOKEN:-}"
if [ -z "$TOKEN" ] && [ -f "$HOME/.config/gh/hosts.yml" ]; then
  TOKEN=$(sed -n 's/^ *oauth_token: *//p' "$HOME/.config/gh/hosts.yml" | head -n1)
fi
if [ -z "$TOKEN" ]; then
  echo "没有 GitHub 凭据。先跑 sh scripts/auth-github.sh 授权一次（手机上也能完成）。"; exit 1
fi

AUTH="Authorization: token $TOKEN"

for f in sanyi-panel-linux-amd64 sanyi-panel-linux-arm64 sanyi-panel-web.tar.gz sanyi-cloud-panel-source.zip checksums.txt; do
  if [ ! -f "$OUT/$f" ]; then
    echo "缺文件：$OUT/$f"; echo "先跑 sh scripts/release.sh 把包打出来。"; exit 1
  fi
done

# 标签不在远端就别往下走：GitHub 会拿当前分支头自动造一个标签，
# 造出来的标签和本地那个不是一回事，后面全对不上。
# 查三次：传完大文件之后 GitHub 偶尔会把紧跟的请求挡一下，一次不通不代表没标签。
TAGOK=0
for i in 1 2 3; do
  C=$(curl -s --max-time 20 -o /dev/null -w "%{http_code}" -H "$AUTH" "$API/git/refs/tags/$TAG" || echo 000)
  if [ "$C" = "200" ]; then TAGOK=1; break; fi
  echo "  查标签第 $i 次没通（HTTP ${C}），等 3 秒再试"
  sleep 3
done
if [ "$TAGOK" != "1" ]; then
  echo "远端查不到标签 $TAG。先推：git push origin $TAG"; exit 1
fi

# 正文取 CHANGELOG 里这一节，省得两边各写一遍、写着写着就不一样了
NOTES=$(awk -v tag="## $TAG" '
  $0 ~ "^"tag { f=1; next }
  f && /^## / { exit }
  f { print }
' CHANGELOG.md)
if [ -z "$NOTES" ]; then
  echo "CHANGELOG.md 里没有 $TAG 这一节，正文会空着。"; NOTES="（这一版没有写更新说明）"
fi

echo "== 版本 $TAG =="

RID=$(curl -s -H "$AUTH" "$API/releases/tags/$TAG" | sed -n 's/.*"id": *\([0-9][0-9]*\).*/\1/p' | head -n1)
if [ -n "$RID" ] && [ "$RID" != "null" ]; then
  echo "Release 已存在（id=$RID），只补缺的文件"
else
  echo "建 Release…"
  export NOTES TAG
  python3 -c '
import json,os
tag=os.environ["TAG"]
print(json.dumps({"tag_name":tag,"name":tag,"body":os.environ.get("NOTES",""),"draft":False,"prerelease":False},ensure_ascii=False))
' > /tmp/._gh_rel.json
  RID=$(curl -s -X POST -H "$AUTH" -H "Content-Type: application/json" \
        --data-binary @/tmp/._gh_rel.json "$API/releases" \
        | sed -n 's/.*"id": *\([0-9][0-9]*\).*/\1/p' | head -n1)
  rm -f /tmp/._gh_rel.json
  if [ -z "$RID" ] || [ "$RID" = "null" ]; then
    echo "建 Release 失败。看一下 token 还有没有 repo 权限。"; exit 1
  fi
  echo "Release 建好，id=$RID"
fi

EXIST=$(curl -s -H "$AUTH" "$API/releases/$RID/assets" | grep -o '"name": *"[^"]*"' | sed 's/.*"name": *"//;s/"$//')

for f in sanyi-panel-linux-amd64 sanyi-panel-linux-arm64 sanyi-panel-web.tar.gz sanyi-cloud-panel-source.zip checksums.txt; do
  if echo "$EXIST" | grep -qx "$f"; then
    echo "  已有 $f，跳过"
    continue
  fi
  echo "  上传 $f …"
  CODE=$(curl -s -o /tmp/._gh_up.json -w "%{http_code}" -X POST \
    -H "$AUTH" -H "Content-Type: application/octet-stream" \
    --retry 2 --max-time 900 --data-binary "@$OUT/$f" "$UP/releases/$RID/assets?name=$f")
  if [ "$CODE" != "201" ]; then
    echo "  上传 $f 失败（HTTP $CODE）"; head -c 300 /tmp/._gh_up.json; echo; rm -f /tmp/._gh_up.json; exit 1
  fi
  rm -f /tmp/._gh_up.json
done

echo
echo "== 核对 =="
curl -s -H "$AUTH" "$API/releases/tags/$TAG" | python3 -c "
import json,sys
d=json.load(sys.stdin)
print('tag', d['tag_name'], '| 资产', len(d['assets']), '个')
for a in d['assets']: print('  ', a['name'], a['size'])
"
echo
echo "发完了：https://github.com/$REPO/releases/tag/$TAG"
