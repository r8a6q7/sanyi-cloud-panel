#!/bin/sh
# 一键打出「能发、也能被自更新装上」的发布包。
#
# 为什么要有这个脚本：从有自更新那天起，发布资产就不止二进制了。少了网页包，
# 用户点升级会看到「程序是新的、页面是旧的」；少了校验值，自更新会直接拒绝装。
# 三样东西必须一起产出，靠人记是靠不住的。
#
# 产出（都在 ../sanyi-release-v<版本>/ 里）：
#   sanyi-panel-linux-amd64      linux x86_64 程序
#   sanyi-panel-linux-arm64      linux arm64 程序
#   sanyi-panel-web.tar.gz       整个网页目录（解压到面板的 web 目录）
#   sanyi-cloud-panel-source.zip 源码包
#   checksums.txt                上面三个安装资产的 sha256，自更新校验用
#
# 用法：
#   sh scripts/release.sh          格式检查 + 静态检查 + 测试 + 打包
#   sh scripts/release.sh --fast   只打包（已经确认过没问题时用）
set -e

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

GO="${GO:-/opt/go/bin/go}"
GOFMT="${GOFMT:-/usr/local/go/bin/gofmt}"
FAST=0
[ "${1:-}" = "--fast" ] && FAST=1

VER=$(sed -n 's/^[[:space:]]*PanelVersion[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' internal/panel/config.go | head -n1)
if [ -z "$VER" ]; then
  echo "读不到 internal/panel/config.go 里的 PanelVersion，先确认文件没被改坏"
  exit 1
fi
OUT="$ROOT/../sanyi-release-v$VER"
echo "版本 $VER → $OUT"

if [ -x "$GOFMT" ]; then
  echo "== 格式检查 =="
  BAD=$("$GOFMT" -l . 2>/dev/null | grep -v '^vendor/' || true)
  if [ -n "$BAD" ]; then
    echo "这些文件没格式化，先跑 gofmt -w："
    echo "$BAD"
    exit 1
  fi
fi

echo "== 静态检查 =="
"$GO" vet ./...

if [ "$FAST" -eq 0 ]; then
  echo "== 测试 =="
  "$GO" test ./...
fi

rm -rf "$OUT"
mkdir -p "$OUT"

echo "== 编译 =="
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$GO" build -trimpath -ldflags "-s -w" -o "$OUT/sanyi-panel-linux-amd64" .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 "$GO" build -trimpath -ldflags "-s -w" -o "$OUT/sanyi-panel-linux-arm64" .
# go build 有时会在仓库根留下同名二进制，别带进源码包
rm -f "$ROOT/sanyi-cloud-panel"

echo "== 网页包 =="
tar czf "$OUT/sanyi-panel-web.tar.gz" -C "$ROOT/web" .

echo "== 源码包 =="
rm -f "$OUT/sanyi-cloud-panel-source.zip"
# 只打 git 跟踪的文件，不用 zip 扫目录。
# 为什么：zip 不看 .gitignore，会把手边任何东西（调试脚本、台账副本、*.bak、
# sc*.txt、私钥文件）一起塞进包里发出去；git archive 只认提交过的内容，
# .git 本身也不会进去（里面存着远端账号和密码）。
if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
  echo "注意：还有没提交的改动，这些不会进源码包（先提交再发版）"
  git status --short --untracked-files=no | head -10
fi
git archive --format=zip -o "$OUT/sanyi-cloud-panel-source.zip" HEAD

echo "== 校验值（自更新靠它认文件）=="
if command -v sha256sum >/dev/null 2>&1; then
  SUM="sha256sum"
else
  SUM="shasum -a 256"
fi
(
  cd "$OUT"
  $SUM sanyi-panel-linux-amd64 sanyi-panel-linux-arm64 sanyi-panel-web.tar.gz > checksums.txt
)

echo
echo "== 打好了 =="
ls -l "$OUT"
echo
echo "发版要上传的东西："
echo "  1) sanyi-panel-linux-amd64"
echo "  2) sanyi-panel-linux-arm64"
echo "  3) sanyi-panel-web.tar.gz      ← 自更新必须要有，少它只能手动升级"
echo "  4) sanyi-cloud-panel-source.zip"
echo "  5) checksums.txt               ← 自更新必须要有，少它会拒绝安装"
echo
echo "发完记得核对：tag、Release 标题、internal/panel/config.go 版本号、CHANGELOG 标题四处一致。"
