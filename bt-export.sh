#!/bin/bash
# ============================================================
#  三亿控云 · 旧面板搬出脚本
#
#  这是什么：在【旧机器（旧面板那台）】上跑一次，把整台机器的
#            网站文件、数据库、SSL 证书打成一个包。
#            然后把这个包传到新机器面板的「旧面板搬迁」页，一批导进去。
#
#  怎么用（在旧面板那台上，root 执行）：
#     curl -fsSL https://gitee.com/sanyijituan/sanyi-cloud-panel/raw/main/bt-export.sh -o /tmp/bt-export.sh
#     bash /tmp/bt-export.sh
#
#  它只读，不改旧机器上的任何东西。跑完只多出来一个包。
# ============================================================
set -u
export LANG=C.UTF-8 2>/dev/null || true

STAMP=$(date +%Y%m%d-%H%M%S)
WORK="/root/sanyi-migrate-$STAMP"
PKG="/root/sanyi-migrate-$STAMP.tar.gz"

G='\033[0;32m'; Y='\033[1;33m'; R='\033[0;31m'; N='\033[0m'
ok(){   printf "${G}[OK]${N} %s\n" "$1"; }
warn(){ printf "${Y}[!]${N} %s\n"  "$1"; }
err(){  printf "${R}[X]${N} %s\n"  "$1"; }

echo "=============================================="
echo "  三亿控云 · 旧面板搬出（只读，不动旧机器）"
echo "=============================================="

if [ "$(id -u)" != "0" ]; then
  err "请用 root 执行：sudo bash $0"
  exit 1
fi

mkdir -p "$WORK/sites" "$WORK/dbs" "$WORK/certs" || { err "建不了临时目录 $WORK，看磁盘空间"; exit 1; }

# ---------- 1. 先看这台机器是不是旧面板 ----------
BT_ROOT=""
if [ -d /www/server/panel ]; then
  BT_ROOT=/www/server/panel
  ok "认出旧面板：$BT_ROOT"
elif [ -d /www/wwwroot ]; then
  warn "没找到旧面板目录，但找到了 /www/wwwroot，按网站目录直接打包"
else
  err "这台机器上没有旧面板（/www/wwwroot 也不存在）。"
  err "如果你只是想搬单个网站，直接在面板「旧面板搬迁」页上传网站压缩包就行。"
  exit 1
fi

json_esc() { printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' | tr -d '\n\r'; }

# 配置值两头可能带引号和空白：root "/www/x"; 是合法写法
clean_val() { printf '%s' "$1" | sed -E "s/^[[:space:]\"']+//; s/[[:space:]\"']+$//"; }
# 空格分开的域名 → JSON 数组元素："a.com www.a.com" → "a.com","www.a.com"
domains_json() { printf '%s' "$1" | awk '{for(i=1;i<=NF;i++){printf "%s\"%s\"", (i>1?",":""), $i}}'; }

# ---------- 2. 列出这台机器的网站 ----------
# 优先用旧面板的 nginx 配置：那里有域名、目录、PHP 版本，最准。
# 没有配置时才退回扫 /www/wwwroot 目录。
declare -a S_NAME S_ROOT S_DOMAINS S_PHP
if ls /www/server/panel/vhost/nginx/*.conf >/dev/null 2>&1; then
  for f in /www/server/panel/vhost/nginx/*.conf; do
    n=$(basename "$f" .conf)
    case "$n" in 0.default|phpfpm_status|*) ;; esac
    root=$(clean_val "$(sed -nE 's/^[[:space:]]*root[[:space:]]+([^;]+);.*/\1/p' "$f" | head -1)")
    dom=$(clean_val "$(sed -nE 's/^[[:space:]]*server_name[[:space:]]+([^;]+);.*/\1/p' "$f" | head -1)")
    phpv=$(sed -nE 's/.*enable-php-([0-9]+)\.conf.*/\1/p' "$f" | head -1)
    [ -z "$phpv" ] && phpv=$(sed -nE 's/.*php-cgi-([0-9]+)\.sock.*/\1/p' "$f" | head -1)
    [ -z "$root" ] && [ -d "/www/wwwroot/$n" ] && root="/www/wwwroot/$n"
    [ -z "$root" ] && continue
    [ -d "$root" ] || { warn "跳过 $n：配置里的目录 $root 不存在"; continue; }
    S_NAME+=("$n"); S_ROOT+=("$root"); S_DOMAINS+=("$dom"); S_PHP+=("$phpv")
  done
else
  warn "没有旧面板的 nginx 配置，按 /www/wwwroot 下的目录打包"
  for d in /www/wwwroot/*; do
    [ -d "$d" ] || continue
    n=$(basename "$d")
    case "$n" in 0.default) continue;; esac
    S_NAME+=("$n"); S_ROOT+=("$d"); S_DOMAINS+=(""); S_PHP+=("")
  done
fi

N_SITES=${#S_NAME[@]}
if [ "$N_SITES" -eq 0 ]; then
  warn "这台机器上没扫到网站。如果网站装在别的地方，这次只搬数据库和证书"
else
  ok "扫到 $N_SITES 个网站：${S_NAME[*]}"
fi

# ---------- 3. 找数据库连接方式 ----------
MYSQL_BIN=""
for c in /www/server/mysql/bin/mysql mysql mariadb; do
  if command -v "$c" >/dev/null 2>&1 || [ -x "$c" ]; then MYSQL_BIN="$c"; break; fi
done
DUMP_BIN=""
for c in /www/server/mysql/bin/mysqldump mysqldump mariadb-dump; do
  if command -v "$c" >/dev/null 2>&1 || [ -x "$c" ]; then DUMP_BIN="$c"; break; fi
done

# 旧面板的 root 密码藏在面板配置里；也有机器用 /root/.my.cnf。都试一遍。
MYSQL_ARG=()
try_mysql() {
  # 依次试：无参（socket 认证）→ /root/.my.cnf → 旧面板里记的密码
  if "$MYSQL_BIN" -e "select 1" >/dev/null 2>&1; then MYSQL_ARG=(); return 0; fi
  if "$MYSQL_BIN" --defaults-file=/root/.my.cnf -e "select 1" >/dev/null 2>&1; then MYSQL_ARG=(--defaults-file=/root/.my.cnf); return 0; fi
  if [ -n "$BT_ROOT" ] && [ -f "$BT_ROOT/config/config.json" ]; then
    p=$(sed -nE 's/.*"mysql_root"[[:space:]]*:[[:space:]]*"([^"]*)".*/\1/p' "$BT_ROOT/config/config.json" | head -1)
    if [ -n "$p" ]; then
      if "$MYSQL_BIN" -uroot -p"$p" -e "select 1" >/dev/null 2>&1; then MYSQL_ARG=(-uroot -p"$p"); return 0; fi
    fi
  fi
  # 最后一招：/www/server/panel/data/default.pl 里存着旧面板的 root 密码（老版本）
  if [ -n "$BT_ROOT" ] && [ -f "$BT_ROOT/data/default.pl" ]; then
    p=$(head -1 "$BT_ROOT/data/default.pl" 2>/dev/null | tr -d '\n\r')
    if [ -n "$p" ] && "$MYSQL_BIN" -uroot -p"$p" -e "select 1" >/dev/null 2>&1; then MYSQL_ARG=(-uroot -p"$p"); return 0; fi
  fi
  return 1
}

DB_OK=0
if [ -n "$MYSQL_BIN" ] && [ -n "$DUMP_BIN" ] && try_mysql; then
  DB_OK=1
  ok "数据库能连上（$MYSQL_BIN），会一起导出"
else
  warn "连不上数据库，这次只搬网站文件和证书。数据库可以在旧面板里单独导出 .sql 再传"
fi

# ---------- 4. 逐站打包 ----------
declare -a M_SITES
declare -a DB_NAMES=()
i=0
while [ "$i" -lt "$N_SITES" ]; do
  n="${S_NAME[$i]}"; root="${S_ROOT[$i]}"; dom="${S_DOMAINS[$i]}"; php="${S_PHP[$i]}"
  echo "--- [$((i+1))/$N_SITES] $n"
  echo "    目录：$root"
  [ -n "$dom" ] && echo "    域名：$dom"

  # 网站文件：排除日志和缓存，这些搬过去也没用，只会把包撑大
  if tar czf "$WORK/sites/$n.tar.gz" \
       --exclude='*.log' --exclude='*.log.*' --exclude='logs' \
       --exclude='node_modules' --exclude='.git' --exclude='.user.ini' \
       -C "$(dirname "$root")" "$(basename "$root")" 2>/tmp/bt-export-tar.err; then
    sz=$(du -h "$WORK/sites/$n.tar.gz" | cut -f1)
    echo "    打包 OK（$sz）"
  else
    warn "打包 $n 出错：$(head -2 /tmp/bt-export-tar.err | tr '\n' ' ')"
    rm -f "$WORK/sites/$n.tar.gz"
  fi

  # 这个站用的是哪个库：从 wp-config.php 里读最准（WordPress 站最常见）
  site_dbs=""
  for wc in "$root/wp-config.php" "$root/public/wp-config.php"; do
    if [ -f "$wc" ]; then
      dn=$(sed -nE "s/.*define\([[:space:]]*['\"]DB_NAME['\"][[:space:]]*,[[:space:]]*['\"]([^'\"]+)['\"].*/\1/p" "$wc" | head -1)
      [ -n "$dn" ] && site_dbs="$dn"
      break
    fi
  done
  [ -n "$site_dbs" ] && echo "    用的库：$site_dbs"

  # 证书：旧面板把证书放在 vhost/cert/<站名>/
  cert_flag=0
  if [ -n "$BT_ROOT" ] && [ -d "$BT_ROOT/vhost/cert/$n" ]; then
    mkdir -p "$WORK/certs/$n"
    for cf in fullchain.pem privkey.pem cert.pem key.pem; do
      [ -f "$BT_ROOT/vhost/cert/$n/$cf" ] && cp -f "$BT_ROOT/vhost/cert/$n/$cf" "$WORK/certs/$n/" 2>/dev/null
    done
    if [ -f "$WORK/certs/$n/privkey.pem" ] && { [ -f "$WORK/certs/$n/fullchain.pem" ] || [ -f "$WORK/certs/$n/cert.pem" ]; }; then
      cert_flag=1
      echo "    证书：带上"
    else
      rm -rf "$WORK/certs/$n"
    fi
  fi

  if [ -n "$site_dbs" ]; then dbs_json="\"$site_dbs\""; else dbs_json=""; fi
  M_SITES+=("{\"name\":\"$(json_esc "$n")\",\"domains\":[$(domains_json "$dom")],\"root\":\"$(json_esc "$root")\",\"php\":\"$(json_esc "$php")\",\"dbs\":[$dbs_json],\"cert\":$cert_flag}")
  [ -n "$site_dbs" ] && DB_NAMES+=("$site_dbs")
  i=$((i+1))
done

# ---------- 5. 导数据库 ----------
if [ "$DB_OK" = 1 ]; then
  # 要导的库：从站点里读到的 + 旧面板里注册的（人工建的库，没有站点也会被带上）
  if [ -n "$BT_ROOT" ] && [ -f "$BT_ROOT/data/default.db" ] && command -v sqlite3 >/dev/null 2>&1; then
    while read -r dbn; do
      [ -n "$dbn" ] && DB_NAMES+=("$dbn")
    done < <(sqlite3 "$BT_ROOT/data/default.db" "select name from databases where name is not null;" 2>/dev/null)
  fi

  # 去重 + 去掉系统库
  UNIQ=$(printf '%s\n' "${DB_NAMES[@]:-}" | awk 'NF' | sort -u \
         | grep -vE '^(mysql|information_schema|performance_schema|sys|test)$' || true)

  if [ -z "$UNIQ" ]; then
    warn "没有找到要导的库（可能站不是 WordPress、旧面板里也没登记库）"
  fi
  for db in $UNIQ; do
    echo "--- 导库 $db"
    dump_args=()
    if [ ${#MYSQL_ARG[@]} -gt 0 ]; then dump_args=("${MYSQL_ARG[@]}"); fi
    if "$DUMP_BIN" "${dump_args[@]}" --single-transaction --quick --default-character-set=utf8mb4 \
         --databases "$db" 2>/tmp/bt-export-dump.err | gzip -1 > "$WORK/dbs/$db.sql.gz"; then
      if [ -s "$WORK/dbs/$db.sql.gz" ]; then
        echo "    导出 OK（$(du -h "$WORK/dbs/$db.sql.gz" | cut -f1)）"
      else
        warn "导出的 $db 是空的，跳过"
        rm -f "$WORK/dbs/$db.sql.gz"
      fi
    else
      warn "导 $db 失败：$(head -2 /tmp/bt-export-dump.err | tr '\n' ' ')"
      rm -f "$WORK/dbs/$db.sql.gz"
    fi
  done
fi

# ---------- 6. 写清单 ----------
HOSTN=$(hostname 2>/dev/null || echo unknown)
{
  echo "{"
  echo "  \"format\": \"sanyi-migrate-1\","
  echo "  \"from\": \"$(json_esc "$HOSTN")\","
  echo "  \"at\": \"$(date -Iseconds 2>/dev/null || date)\","
  echo "  \"sites\": ["
  n=0
  if [ ${#M_SITES[@]} -gt 0 ]; then
  for s in "${M_SITES[@]}"; do
    n=$((n+1))
    sep=","
    [ "$n" -eq "${#M_SITES[@]}" ] && sep=""
    echo "    $s$sep"
  done
  fi
  echo "  ],"
  echo "  \"dbs\": ["
  n=0
  for f in "$WORK"/dbs/*.sql.gz; do
    [ -f "$f" ] || continue
    n=$((n+1))
    b=$(basename "$f" .sql.gz)
    sep=","
    [ "$n" -eq "$(ls "$WORK"/dbs/*.sql.gz 2>/dev/null | wc -l)" ] && sep=""
    echo "    {\"name\": \"$(json_esc "$b")\", \"file\": \"dbs/$b.sql.gz\"}$sep"
  done
  echo "  ]"
  echo "}"
} > "$WORK/manifest.json"

# ---------- 7. 打包 ----------
echo ""
echo "正在打总包…"
if tar czf "$PKG" -C "$(dirname "$WORK")" "$(basename "$WORK")" 2>/dev/null; then
  SZ=$(du -h "$PKG" | cut -f1)
  echo ""
  echo "=============================================="
  ok "包好了：$PKG（$SZ）"
  echo "=============================================="
  echo " 里面有："
  if [ ${#S_NAME[@]} -gt 0 ]; then echo "   网站  $N_SITES 个：${S_NAME[*]}"; else echo "   网站  0 个"; fi
  echo "   数据库 $(ls "$WORK"/dbs/*.sql.gz 2>/dev/null | wc -l) 个"
  echo "   证书  $(ls -d "$WORK"/certs/* 2>/dev/null | wc -l) 份"
  echo ""
  echo " 下一步，二选一："
  echo "   A) 把上面这个包下载到电脑，在新面板「旧面板搬迁 → 上传迁移包」里传上去"
  echo "      下载命令（在你自己的电脑上执行）："
  echo "        scp root@服务器IP:$PKG ."
  echo ""
  echo "   B) 如果新机器已经装好面板了，直接在新机器上拉："
  echo "        scp root@旧机器IP:$PKG /root/  # 旧机器上执行，把它推到新机器"
  echo ""
  echo " 提示：搬完先别急着删旧机器，等新站能打开了再说。"
  echo "=============================================="
else
  err "总包打失败，可能是磁盘满了。中间的半成品在：$WORK"
  exit 1
fi

rm -f /tmp/bt-export-tar.err /tmp/bt-export-dump.err
