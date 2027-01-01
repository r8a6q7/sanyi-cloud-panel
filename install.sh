#!/bin/bash
# ============================================================
#  三亿控云 Sanyi Cloud Panel · Go 版 一键安装脚本
#  零提问：一条命令跑完“体检 → 自动修 → 安装 → 启动”，浏览器打开即可
# ============================================================
# 用法：
#   在线安装（一条命令，推荐）：
#     curl -fsSL https://raw.githubusercontent.com/r8a6q7/sanyi-cloud-panel/main/install.sh -o /tmp/sanyi-install.sh && sudo bash /tmp/sanyi-install.sh
#   无人值守安装（脚本/自动化里跑，不用人输 agree）：
#     ... && sudo bash /tmp/sanyi-install.sh --agree
#   就地安装（已在源码目录里）：  bash install.sh
#   指定端口：bash install.sh --port 9000
#   指定源码包：bash install.sh --url /路径/源码.zip
# ============================================================
set -e

# ---------- 默认值 ----------
INSTALL_DIR="/opt/sanyi-cloud-panel-go"   # 在线安装的源码落点
PANEL_PORT="8888"
WEB_DEST="/etc/sanyi-panel"               # 运行目录（含 web 静态资源）
BIN_PATH="/usr/local/bin/sanyi-panel"     # 编译产物
DATA_DIR="/var/lib/sanyi-panel"           # 数据目录（账号/密码哈希/面板数据，独立于程序目录）
# 源码包地址：release 里用固定文件名，这样 /latest/download/ 永远指向最新版
SANYI_URL="${SANYI_URL:-https://github.com/r8a6q7/sanyi-cloud-panel/releases/latest/download/sanyi-cloud-panel-source.zip}"
# 国内镜像仓库（Gitee）。国内机器先试这个，几秒拿不到就回落到 GitHub，
# 不让海外链路拖住整个安装过程。仓库还没建/没发版时，这里会静默失败，不影响原有流程。
# 注意：Gitee 发版时源码包必须作为「附件」上传，文件名固定为
#       sanyi-cloud-panel-source.zip；只打 tag 不传附件的话这里拿不到，会自动回落 GitHub。
GITEE_OWNER="${SANYI_GITEE_OWNER:-sanyijituan}"
GITEE_REPO="${SANYI_GITEE_REPO:-sanyi-cloud-panel}"

# ---------- 解析参数 ----------
while [ $# -gt 0 ]; do
  case "$1" in
    --port) PANEL_PORT="$2"; shift 2;;
    --url)  SANYI_URL="$2"; shift 2;;
    --agree) AGREE_FLAG="1"; shift;;
    *) echo "[X] 未知参数: $1"; exit 1;;
  esac
done
case "$PANEL_PORT" in ''|*[!0-9]*) echo "[X] 端口不合法: $PANEL_PORT（应填数字）"; exit 1;; esac

# ---------- 颜色 ----------
G='\033[0;32m'; Y='\033[1;33m'; R='\033[0;31m'; N='\033[0m'
ok(){ echo -e "${G}[OK]${N} $1"; }
warn(){ echo -e "${Y}[!]${N} $1"; }
err(){ echo -e "${R}[X]${N} $1"; }

echo "=============================================="
echo "  三亿控云 · Go 版 安装器  (端口 $PANEL_PORT)"
echo "=============================================="

# ---------- 1. 检查 root ----------
if [ "$(id -u)" != "0" ]; then
  err "请用 root 运行（sudo bash install.sh）"
  exit 1
fi

# ---------- 1.5 开工前，把话说清楚 ----------
# 四句话，和面板里首次登录那一屏是同一份口径（terms.go）。
# 交互安装：看完输 agree 才继续；非交互（管道/自动化）：必须显式带 --agree。
show_terms(){
  cat <<'TXT'

==============================================
  开工前，四句话说清楚（就这四句，看完再装）
==============================================
  1. 本软件免费提供，按现状给你用。
  2. 你的网站、数据库、密码全在你自己的服务器上，面板不往外传任何东西。
  3. 删站、删库、改配置这类操作，面板会先备份，但按下去就是按了，误操作的后果得自己担。
  4. 网站备案、内容合不合法，是网站主人的事。
==============================================

TXT
}

AGREED="${AGREE_FLAG:-0}"
# 条款一律先打出来给人看，带 --agree 也一样——同意是"看过并同意"，不是"没看见也同意"。
show_terms
if [ "$AGREED" != "1" ]; then
  if [ -t 0 ]; then
    printf "看完请输入 agree 回车继续，输别的就退出："
    read -r AGREE_ANS || AGREE_ANS=""
    case "$AGREE_ANS" in
      agree|AGREE|Agree) ok "记下了，接着装" ;;
      *) err "没同意，安装取消。想装就重跑一遍，输入 agree"; exit 1 ;;
    esac
  else
    err "这会儿没人能输入。同意的话重跑，加一个参数：bash install.sh --agree"
    exit 1
  fi
fi

# ---------- 2. 准备源码（就地 或 在线下载） ----------
SRC=""
if [ -f "go.mod" ] && [ -d "web" ]; then
  SRC="$(pwd)"
  ok "检测到源码目录：$SRC，就地安装"
else
  warn "未检测到源码目录，将从发布地址下载源码包…"
  # 缺什么都自动装，别让用户卡在这一步
  if ! command -v curl >/dev/null 2>&1; then
    warn "缺少 curl，自动安装…"
    if command -v apt-get >/dev/null 2>&1; then apt-get update -qq && apt-get install -y -qq curl >/dev/null 2>&1 || true
    elif command -v dnf >/dev/null 2>&1; then dnf install -y curl >/dev/null 2>&1 || true
    elif command -v yum >/dev/null 2>&1; then yum install -y curl >/dev/null 2>&1 || true
    fi
  fi
  command -v curl >/dev/null 2>&1 || { err "装不上 curl，请手动执行：apt-get install -y curl（或 yum install -y curl）"; exit 1; }

  if ! command -v unzip >/dev/null 2>&1; then
    warn "缺少 unzip，自动安装…"
    if command -v apt-get >/dev/null 2>&1; then apt-get install -y -qq unzip >/dev/null 2>&1 || true
    elif command -v dnf >/dev/null 2>&1; then dnf install -y unzip >/dev/null 2>&1 || true
    elif command -v yum >/dev/null 2>&1; then yum install -y unzip >/dev/null 2>&1 || true
    fi
  fi
  command -v unzip >/dev/null 2>&1 || { err "装不上 unzip，请手动执行：apt-get install -y unzip（或 yum install -y unzip）"; exit 1; }

  TMP_ZIP="/var/tmp/sanyi-cloud-panel-source-$$.zip"
  case "$SANYI_URL" in
    http://*|https://*)
      # 1) 先直连 GitHub：海外机最快；慢于 30KB/s 持续 12 秒就主动放弃，不干等
      # 2) 再依次换国内镜像（ghfast / gh-proxy / ghproxy）
      # 3) 每个通道下完都做一次压缩包完整性校验，残缺就换下一个，绝不拿半个包去编译
      GOT_ZIP=""
      # ---------- 第一优先：国内镜像（Gitee） ----------
      # 国内机器访问 GitHub 经常超时，先把这一步试完（最多 6 秒探测 + 一次下载），
      # 成了就用国内包，省得在那干等。仓库没建、没发版、网络不通都只是静默跳过。
      if [ -n "$GITEE_OWNER" ] && [ -n "$GITEE_REPO" ]; then
        GTAG=$(curl -s --max-time 6 "https://gitee.com/api/v5/repos/$GITEE_OWNER/$GITEE_REPO/releases/latest" 2>/dev/null \
          | sed -n 's/.*"tag_name":"\([^"]*\)".*/\1/p' | head -n1)
        if [ -n "$GTAG" ]; then
          ok "国内镜像有 $GTAG 版，先试 Gitee"
          if curl -fL --connect-timeout 6 --max-time 240 -o "$TMP_ZIP" \
               "https://gitee.com/$GITEE_OWNER/$GITEE_REPO/releases/download/$GTAG/sanyi-cloud-panel-source.zip" 2>/dev/null \
             && unzip -tq "$TMP_ZIP" >/dev/null 2>&1; then
            GOT_ZIP=1
            ok "从国内镜像下载成功（Gitee $GTAG）"
          else
            rm -f "$TMP_ZIP"
            warn "国内镜像没下成，换 GitHub 再试"
          fi
        fi
      fi

      # ---------- 回落到 GitHub：直连 + 国内加速镜像 ----------
      if [ -z "$GOT_ZIP" ]; then
        ok "下载：$SANYI_URL"
        # 候选地址：先按固定名（发版永远用这个），再按「带 tag 的真实资产名」兜底，
        # 万一哪天资产名又被改回去，也不至于 404 到底。
        CAND_URLS="$SANYI_URL"
        LATEST_TAG=$(curl -s --max-time 8 "https://api.github.com/repos/r8a6q7/sanyi-cloud-panel/releases/latest" \
          | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n1)
        if [ -n "$LATEST_TAG" ]; then
          CAND_URLS="$CAND_URLS https://github.com/r8a6q7/sanyi-cloud-panel/releases/download/$LATEST_TAG/sanyi-cloud-panel-$LATEST_TAG-source.zip"
        fi
        for CU in $CAND_URLS; do
          for MIRROR in "" "https://ghfast.top/" "https://gh-proxy.com/" "https://ghproxy.net/"; do
            [ -n "$MIRROR" ] && warn "直连太慢或失败，换镜像重试：$MIRROR"
            if curl -fL --connect-timeout 8 --speed-limit 30720 --speed-time 12 --max-time 300 \
                 -o "$TMP_ZIP" "${MIRROR}${CU}" 2>/dev/null \
               && unzip -tq "$TMP_ZIP" >/dev/null 2>&1; then
              GOT_ZIP=1
              [ -n "$MIRROR" ] && ok "镜像下载成功"
              break 2
            fi
            rm -f "$TMP_ZIP"
          done
        done
      fi  # 结束"回落 GitHub"分支

      if [ -z "$GOT_ZIP" ]; then
        err "所有下载通道都不通（国内镜像 + 直连 + 3 个加速镜像）。三个办法："
        echo "   1) 换个网络再跑一次（手机热点经常比机房好使）"
        echo "   2) 浏览器打开 https://github.com/r8a6q7/sanyi-cloud-panel/releases/latest 手动下载源码包"
        echo "   3) 传上服务器后执行：bash install.sh --url /路径/sanyi-cloud-panel-source.zip"
        exit 1
      fi
      ;;
    *)
      # 本地文件路径：直接复制，不经过 curl（curl 不认裸路径）
      [ -f "$SANYI_URL" ] || { err "找不到文件：$SANYI_URL"; exit 1; }
      ok "使用本地源码包：$SANYI_URL"
      cp -f "$SANYI_URL" "$TMP_ZIP"
      ;;
  esac
  mkdir -p "$INSTALL_DIR"
  rm -rf "$INSTALL_DIR"/*
  unzip -qo "$TMP_ZIP" -d "$INSTALL_DIR"
  # 压缩包里带一层版本目录，自动定位到真正有 go.mod 的那一层
  SRC="$(find "$INSTALL_DIR" -maxdepth 3 -name go.mod -printf '%h\n' 2>/dev/null | head -n1)"
  [ -n "$SRC" ] || { err "解压后没找到源码（缺 go.mod），请确认下载的是源码包"; exit 1; }
  ok "源码已解压到 $SRC"
  PKG_VER=$(sed -n 's/^## \(v[0-9][^（(]*\).*/\1/p' "$SRC/CHANGELOG.md" 2>/dev/null | head -n1)
  [ -n "$PKG_VER" ] && ok "源码包版本：$PKG_VER"
  rm -f "$TMP_ZIP"
fi
cd "$SRC"

# ---------- 3. 检查 / 安装 Go（版本要求以 go.mod 为准，不写死） ----------
# 以前这里写死"1.21 就行"，可 go.mod 要的是 1.27。系统里装着 1.26 时判断照样放行，
# 一编译就撞 "go.mod requires go >= 1.27.0 (running go 1.26.11; GOTOOLCHAIN=local)"。
# 现在直接读 go.mod，它要多少就要多少。
GO_NEED=$(sed -n 's/^go \([0-9][0-9.]*\).*/\1/p' go.mod 2>/dev/null | head -n1)
[ -n "$GO_NEED" ] || GO_NEED="1.21"
GO_FORCE="${GO_FORCE:-1.27.5}"
ver_num() { echo "$1" | awk -F. '{printf "%d%03d%03d", $1, $2, $3+0}'; }
GO_NEED_N=$(ver_num "$GO_NEED")

# 国内这两个开关是必须的，少一个就卡在编译：
# 1) GOPROXY：默认 proxy.golang.org 在国内基本连不上，拉依赖会一直等
# 2) GOTOOLCHAIN：容器/镜像/部分发行版把它设成 local，那样 go.mod 要求的工具链永远不会自动拉，
#    只会得到一句 "GOTOOLCHAIN=local" 然后失败。设成 auto，go 自己知道该怎么升
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOTOOLCHAIN=auto

# sudo 会重置 PATH，常见安装位置要主动补进来，否则明明装了也看不见
for d in /usr/local/go/bin /opt/go/bin /usr/lib/go-1.27/bin /usr/lib/go/bin; do
  if [ -x "$d/go" ]; then
    case ":$PATH:" in *":$d:"*) ;; *) export PATH="$d:$PATH" ;; esac
  fi
done

go_ver_ok() {
  command -v go >/dev/null 2>&1 || return 1
  local cur
  cur=$(go version 2>/dev/null | sed -nE 's/.*go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p')
  [ -n "$cur" ] || return 1
  [ "$(ver_num "$cur")" -ge "$GO_NEED_N" ]
}

# 装官方工具链（系统源里的 Go 普遍太旧，Ubuntu 22.04 只有 1.18）
install_official_go() {
  case "$(uname -m)" in
    x86_64|amd64)  GOARCH_LOCAL=amd64 ;;
    aarch64|arm64) GOARCH_LOCAL=arm64 ;;
    *) err "不支持的 CPU 架构：$(uname -m)"; return 1 ;;
  esac
  warn "安装 Go ${GO_FORCE}（${GOARCH_LOCAL}）…"
  local got=""
  for u in "https://mirrors.aliyun.com/golang/go${GO_FORCE}.linux-${GOARCH_LOCAL}.tar.gz" \
           "https://golang.google.cn/dl/go${GO_FORCE}.linux-${GOARCH_LOCAL}.tar.gz" \
           "https://go.dev/dl/go${GO_FORCE}.linux-${GOARCH_LOCAL}.tar.gz"; do
    ok "地址：$u"
    if curl -fL --retry 2 --connect-timeout 20 -o /var/tmp/go-toolchain.tar.gz "$u"; then got=1; break; fi
  done
  [ -n "$got" ] || { err "Go 工具链下载失败。手动装 Go ${GO_NEED}+ 后重试：https://go.dev/dl"; return 1; }
  rm -rf /usr/local/go
  tar -C /usr/local -xzf /var/tmp/go-toolchain.tar.gz || { err "Go 解压失败"; return 1; }
  rm -f /var/tmp/go-toolchain.tar.gz
  export PATH="/usr/local/go/bin:$PATH"
}

if ! go_ver_ok; then
  warn "本机 Go 版本低于 go.mod 要求的 ${GO_NEED}，先试系统包管理器…"
  if command -v apt-get >/dev/null 2>&1; then
    apt-get update -y >/dev/null 2>&1 || true
    apt-get install -y golang-go >/dev/null 2>&1 || true
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y golang >/dev/null 2>&1 || true
  elif command -v yum >/dev/null 2>&1; then
    yum install -y golang >/dev/null 2>&1 || true
  fi
  for d in /usr/lib/go-1.27/bin /usr/lib/go/bin /usr/local/go/bin; do
    if [ -x "$d/go" ]; then
      case ":$PATH:" in *":$d:"*) ;; *) export PATH="$d:$PATH" ;; esac
    fi
  done
fi

# 系统源里也没有够新的，就装官方二进制
if ! go_ver_ok; then
  install_official_go || exit 1
fi

if ! go_ver_ok; then
  err "Go 版本仍不够（当前 $(go version 2>/dev/null || echo 未安装)，需要 ${GO_NEED}+）。请手动装好再来，地址：https://go.dev/dl"
  exit 1
fi
ok "Go 版本满足要求：$(go version | awk '{print $3}')（go.mod 要求 ${GO_NEED}+）"

# ---------- 4. 先在源码目录编译出临时二进制，用于安装前体检 ----------
ok "编译面板…"
TMP_BIN="$SRC/sanyi-panel"
if ! go build -o "$TMP_BIN" . ; then
  # 一般是 GOTOOLCHAIN 自动拉工具链失败（国内链路），那就手动装官方版本再编一次
  warn "第一次编译没成功，改用手动装 Go ${GO_FORCE} 再试一次…"
  if install_official_go && go build -o "$TMP_BIN" . ; then
    :
  else
    err "编译失败（当前 $(go version 2>/dev/null || echo 无 Go)）。把上面几行报错发我，别自己猜"
    exit 1
  fi
fi
ok "编译完成"

# ---------- 5. 安装前体检：能自动修的自动修，硬阻断就停下来 ----------
# 让体检日志写到正式数据目录，和后续运行保持一致。
echo "正在做安装前体检（14 项，能自动修的会自动修）…"
set +e
SANYI_DATA_DIR="$DATA_DIR" "$TMP_BIN" precheck --fix
PC_RC=$?
set -e
case "$PC_RC" in
  0) ok "体检通过，继续安装";;
  2) err "体检发现硬阻断，已停止安装。按上面的提示处理后，重新运行本脚本即可。"
      exit 2;;
  *) err "体检程序自身出错（退出码 $PC_RC），先别安装"
      exit 1;;
esac

# ---------- 6. 安装二进制与 web 资源 ----------
install -m 0755 "$TMP_BIN" "$BIN_PATH"
ok "面板程序已安装 → $BIN_PATH"
mkdir -p "$WEB_DEST" "$WEB_DEST/logs" "$DATA_DIR"
chmod 700 "$DATA_DIR" 2>/dev/null || true
rm -rf "$WEB_DEST/web"
cp -r "$SRC/web" "$WEB_DEST/"
# 在页面资源里写下版本号：面板启动时拿它跟程序本体对一下，
# 只换了二进制没换 web 目录的情况会直接在页面顶上提示，不至于"功能做了看不见"。
SANYI_VER=$(sed -n 's/^const PanelVersion = "\([^"]*\)".*/\1/p' "$SRC/internal/panel/config.go" 2>/dev/null | head -n1)
if [ -z "$SANYI_VER" ]; then
  # 兜底：源码里没取到就从 CHANGELOG 第一条版本号取，别让标记文件空着
  SANYI_VER=$(sed -n 's/^## v\([0-9][^ （(]*\).*/\1/p' "$SRC/CHANGELOG.md" 2>/dev/null | head -n1)
fi
[ -n "$SANYI_VER" ] && printf '%s\n' "$SANYI_VER" > "$WEB_DEST/web/VERSION"
ok "web 资源已就位 → $WEB_DEST/web${SANYI_VER:+（v$SANYI_VER）}"

# ---------- 6.5 SSH 收口：只限制试错次数，不动端口、不动登录方式 ----------
# 为什么只做这一件事：公网上的 22 端口天天有人拿字典撞密码，一轮能试几千次。
# 但改端口、关密码登录这类动作一旦配错，用户就把自己锁在门外了——
# 面板还没装上、连不进去、只能开工单。所以只加"试错次数和速度"的限制，其余一律不动。
if [ -d /etc/ssh ] && command -v sshd >/dev/null 2>&1; then
  SSH_DROPIN=/etc/ssh/sshd_config.d/99-sanyi-hardening.conf
  mkdir -p /etc/ssh/sshd_config.d 2>/dev/null || true
  # 老系统（CentOS 7 那种）的 sshd 不读 sshd_config.d，得先把 Include 补上。
  # 必须放文件开头：sshd 是"先匹配先生效"，放末尾会被前面的同名配置盖掉。
  if ! grep -qE '^[[:space:]]*Include[[:space:]]+/etc/ssh/sshd_config\.d/\*\.conf' /etc/ssh/sshd_config 2>/dev/null; then
    cp -a /etc/ssh/sshd_config /etc/ssh/sshd_config.sanyi.bak 2>/dev/null || true
    { echo 'Include /etc/ssh/sshd_config.d/*.conf'; cat /etc/ssh/sshd_config; } > /tmp/sshd_config.new && \
      cat /tmp/sshd_config.new > /etc/ssh/sshd_config && rm -f /tmp/sshd_config.new
  fi
  cat > "$SSH_DROPIN" <<'EOFCONF'
# 三亿控云：SSH 限速（不改端口、不关密码登录，免得把自己锁在外面）
MaxAuthTries 3
LoginGraceTime 20
MaxStartups 3:50:10
EOFCONF
  if sshd -t 2>/dev/null; then
    systemctl reload sshd 2>/dev/null || systemctl reload ssh 2>/dev/null || true
    ok "SSH 已加限速：每条连接最多试 3 次密码，20 秒没登完就断（端口和登录方式没动）"
  else
    rm -f "$SSH_DROPIN"
    # 连 Include 也退回去：两处改动必须一起撤，否则留下半套配置更说不清
    if [ -f /etc/ssh/sshd_config.sanyi.bak ]; then
      cat /etc/ssh/sshd_config.sanyi.bak > /etc/ssh/sshd_config
    fi
    warn "SSH 配置校验没通过，已撤销改动，SSH 保持原样"
  fi
fi

# ---------- 7. 启动（优先 systemd，无 systemd 时后台常驻） ----------
SVC_MODE=proc
if [ "$(ps -p 1 -o comm= 2>/dev/null)" = "systemd" ]; then
  SVC_MODE=systemd
  cat > /etc/systemd/system/sanyi-panel.service <<EOF
[Unit]
Description=Sanyi Cloud Panel (Go)
After=network.target

[Service]
Type=simple
WorkingDirectory=$WEB_DEST
ExecStart=$BIN_PATH --port $PANEL_PORT
Restart=always
RestartSec=3
Environment=SANYI_PANEL_PORT=$PANEL_PORT
Environment=SANYI_NGINX_WEB_ROOT=/www/wwwroot
Environment=SANYI_DATA_DIR=$DATA_DIR

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable sanyi-panel >/dev/null 2>&1
  systemctl restart sanyi-panel
  ok "服务已用 systemd 注册并开机自启"
else
  warn "当前系统未运行 systemd，改用后台常驻方式启动"
  # 重复安装时先停掉旧进程，否则端口被占、新进程起不来还会误报成功
  if command -v pkill >/dev/null 2>&1; then
    pkill -x sanyi-panel >/dev/null 2>&1 && { sleep 1; warn "已停掉旧的面板进程"; }
  fi
  cd "$WEB_DEST"
  SANYI_DATA_DIR="$DATA_DIR" setsid nohup "$BIN_PATH" --port "$PANEL_PORT" >> "$WEB_DEST/logs/run.log" 2>&1 < /dev/null &
  ok "服务已后台启动（日志：$WEB_DEST/logs/run.log）"
fi

# ---------- 8. 放行面板端口 ----------
if command -v ufw >/dev/null 2>&1; then
  ufw allow "$PANEL_PORT"/tcp >/dev/null 2>&1 || true
  ok "已放行 $PANEL_PORT 端口（ufw）"
elif command -v firewall-cmd >/dev/null 2>&1; then
  firewall-cmd --permanent --add-port="$PANEL_PORT"/tcp >/dev/null 2>&1 || true
  firewall-cmd --reload >/dev/null 2>&1 || true
  ok "已放行 $PANEL_PORT 端口（firewalld）"
fi

# ---------- 9. 验证服务存活 ----------
sleep 2
CODE=$(curl -s -o /dev/null -w "%{http_code}" --max-time 5 "http://127.0.0.1:$PANEL_PORT/login" 2>/dev/null || echo 000)
if [ "$CODE" = "200" ]; then
  ok "服务已就绪（本地验证 HTTP 200）"
else
  warn "服务暂未响应（HTTP $CODE），请查看日志：$WEB_DEST/logs/run.log"
fi

# ---------- 10. 输出访问信息 ----------
IP=$(curl -fsSL --max-time 5 https://ifconfig.me 2>/dev/null || echo "你的服务器IP")
echo ""
echo "=============================================="
echo "  安装完成！三亿控云 · Go 版"
echo "=============================================="
echo -e "  访问地址： ${G}http://$IP:$PANEL_PORT${N}"
echo "  登录账号： admin"
INIT_PW_FILE="$DATA_DIR/initial_password.txt"
if [ -f "$INIT_PW_FILE" ]; then
  INIT_PW=$(sed -n 's/^密码：//p' "$INIT_PW_FILE" 2>/dev/null | head -1)
  echo -e "  初始密码： ${G}${INIT_PW}${N}"
  echo -e "  ${Y}⚠️  随机生成的，只显示这一次。请立刻记下来，首次登录会强制你先改密码${N}"
else
  echo -e "  ${Y}这次是升级安装，沿用它原来设置的密码（没有重置）${N}"
fi
echo "------------------------------------------------"
echo -e "  数据目录： $DATA_DIR （含账号数据，已设为 700 权限，请定期备份）"
if [ "$SVC_MODE" = "systemd" ]; then
  echo -e "  管理命令： ${G}systemctl restart sanyi-panel${N}   # 重启"
  echo -e "             ${G}systemctl stop sanyi-panel${N}      # 停止"
  echo -e "             ${G}systemctl status sanyi-panel${N}    # 看状态"
else
  echo -e "  ${Y}本机没有 systemd，面板是后台进程运行的${N}"
  echo -e "  重启面板： ${G}pkill -x sanyi-panel; cd $WEB_DEST && SANYI_DATA_DIR=$DATA_DIR setsid nohup $BIN_PATH --port $PANEL_PORT >> $WEB_DEST/logs/run.log 2>&1 &${N}"
  echo -e "  停止面板： ${G}pkill -x sanyi-panel${N}"
  echo -e "  ${Y}⚠️  机器重启后面板不会自动拉起，需要手动执行上面的「重启面板」${N}"
fi
echo -e "  日志：     $WEB_DEST/logs/run.log"
echo "=============================================="
