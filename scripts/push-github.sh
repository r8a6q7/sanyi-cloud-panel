#!/bin/sh
# 把本地代码推到 GitHub（只推一次，不把令牌写进 .git/config）
# 用法： sh scripts/push-github.sh 你的用户名 仓库名 你的token [分支名]
# 例：  sh scripts/push-github.sh wangqiang sanyi-cloud-panel 你的令牌 main
set -e
USER="$1"; REPO="$2"; TOKEN="$3"; BRANCH="${4:-main}"
if [ -z "$USER" ] || [ -z "$REPO" ] || [ -z "$TOKEN" ]; then
  echo "用法：sh scripts/push-github.sh 用户名 仓库名 token [分支名]"; exit 1
fi
cd "$(dirname "$0")/.."
git branch -M "$BRANCH"
# 临时用带 token 的地址推，推完立刻删掉这个 remote，token 不留痕
git remote remove github 2>/dev/null || true
git remote add github "https://${USER}:${TOKEN}@github.com/${USER}/${REPO}.git"
git push -u github "$BRANCH" --force
git remote remove github
echo "✅ 已推送到 https://github.com/${USER}/${REPO}"
