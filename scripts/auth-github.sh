#!/bin/sh
# GitHub 一次性授权：不用浏览器插件、不用粘贴长串令牌，手机上也能完成。
#
# 做三件事：申请一个 8 位设备码 → 你去手机浏览器输一下 → 把拿到的凭据存本机。
#
# 用法：sh scripts/auth-github.sh
#
# 什么时候要重跑：凭据被撤销了、换账号了、发版时提示 401。
# 正常情况下一次就够，之后一直有效。
set -e

CLIENT_ID="178c6fc778ccc68e1d6a"   # GitHub CLI 的公开应用标识，不是密钥
CODE_URL="https://github.com/login/device/code"
TOKEN_URL="https://github.com/login/oauth/access_token"
SCOPE="repo"

echo "== 申请设备码 =="
RESP=$(curl -s -X POST "$CODE_URL" -H "Accept: application/json" -d "client_id=$CLIENT_ID&scope=$SCOPE")
USER_CODE=$(echo "$RESP" | sed -n 's/.*"user_code":"\([^"]*\)".*/\1/p')
DEVICE_CODE=$(echo "$RESP" | sed -n 's/.*"device_code":"\([^"]*\)".*/\1/p')
INTERVAL=$(echo "$RESP" | sed -n 's/.*"interval":\([0-9]*\).*/\1/p')
[ -z "$USER_CODE" ] && { echo "申请失败，回包：$RESP"; exit 1; }
[ -z "$INTERVAL" ] && INTERVAL=5

cat <<TXT

  1. 手机或电脑浏览器打开：https://github.com/login/device
  2. 输入这 8 位码：$USER_CODE
  3. 点 Continue，下一页点绿色的 Authorize

  码 15 分钟内有效，我在这儿等着，你输完自动继续。

TXT

i=0
while [ $i -lt 170 ]; do
  R=$(curl -s -X POST "$TOKEN_URL" -H "Accept: application/json" \
      -d "client_id=$CLIENT_ID&device_code=$DEVICE_CODE&grant_type=urn:ietf:params:oauth:grant-type:device_code")
  case "$R" in
    *access_token*)
      TOKEN=$(echo "$R" | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p')
      LOGIN=$(curl -s -H "Authorization: token $TOKEN" https://api.github.com/user | sed -n 's/.*"login": *"\([^"]*\)".*/\1/p' | head -n1)
      [ -z "$LOGIN" ] && LOGIN="(unknown)"
      mkdir -p "$HOME/.config/gh"
      ( umask 077
        printf 'github.com:\n    user: %s\n    oauth_token: %s\n    git_protocol: ssh\n' "$LOGIN" "$TOKEN" > "$HOME/.config/gh/hosts.yml" )
      chmod 600 "$HOME/.config/gh/hosts.yml"
      echo "授权完成，账号 $LOGIN，凭据已存到 ~/.config/gh/hosts.yml（只有你自己能读）"
      echo "以后发版：sh scripts/release.sh && sh scripts/release-gh.sh"
      exit 0;;
    *authorization_pending*) : ;;
    *slow_down*) sleep 3 ;;
    *expired_token*) echo "码过期了，重新跑一次 sh scripts/auth-github.sh"; exit 1;;
    *access_denied*) echo "你在页面上点了取消，没授权。"; exit 1;;
  esac
  sleep "$INTERVAL"
  i=$((i+1))
done
echo "等太久了，没等到授权。重新跑一次。"
