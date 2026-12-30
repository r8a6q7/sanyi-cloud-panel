#!/bin/sh
# Gitee 免费仓库的发行版附件总量只有 1GB，装不下太多版本的二进制。
# 这里在每次发版后看一眼用量，超过阈值就把最老那几个版本的上传附件删掉。
#
# 删的是附件，Release 说明和 tag 都留着；旧版本的二进制在 GitHub 那边一直有，
# 面板的自更新只认最新版，所以删老版不影响任何人升级。
#
# 用法：sh scripts/gitee-prune.sh              只看用量，不动手
#       sh scripts/gitee-prune.sh --apply      超了阈值就真删
#       GITEE_MAX_MB=700 sh scripts/gitee-prune.sh   临时改阈值（默认 850）
#
# 令牌从 GITEE_TOKEN 或 ~/.git-credentials 取，和 release-gitee.sh 一致。
set -e

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

APPLY=""
for a in "$@"; do
  case "$a" in
    --apply) APPLY="1" ;;
    *) echo "不认识的参数：$a"; exit 2 ;;
  esac
done

TOKEN="${GITEE_TOKEN:-}"
if [ -z "$TOKEN" ] && [ -f "$HOME/.git-credentials" ]; then
  TOKEN=$(sed -n 's|https://[^:]*:\([^@]*\)@gitee.com.*|\1|p' "$HOME/.git-credentials" | head -n1)
fi
[ -z "$TOKEN" ] && { echo "没有 Gitee 令牌（GITEE_TOKEN 或 ~/.git-credentials）"; exit 1; }

MAX_MB="${GITEE_MAX_MB:-850}"

export TOKEN APPLY MAX_MB
python3 - <<'PY'
import json, os, sys, urllib.parse, urllib.request

OWNER, REPO = "sanyijituan", "sanyi-cloud-panel"
BASE = f"https://gitee.com/api/v5/repos/{OWNER}/{REPO}"
TOKEN = os.environ["TOKEN"]
APPLY = os.environ.get("APPLY") == "1"
MAX = int(os.environ["MAX_MB"]) * 1024 * 1024
KEEP_NEWEST = 3            # 最近三个版本一律不动
q = urllib.parse.quote(TOKEN)


def get(url):
    return json.load(urllib.request.urlopen(url, timeout=60))


# 版本列表，按发布时间从新到旧
releases = get(f"{BASE}/releases?access_token={q}&per_page=100&page=1")
releases.sort(key=lambda r: r.get("created_at") or "", reverse=True)

# 每个版本的附件（列表接口不给 id 和大小，得单独问一次）
plan = []
total = 0
for idx, r in enumerate(releases):
    try:
        files = get(f"{BASE}/releases/{r['id']}/attach_files?access_token={q}")
    except Exception as e:
        print(f"  读 {r['tag_name']} 的附件失败：{e}"); files = []
    size = sum(int(f.get("size") or 0) for f in files)
    total += size
    plan.append({"tag": r["tag_name"], "rid": r["id"], "files": files,
                 "size": size, "idx": idx})

print(f"Gitee 发行版附件合计 {total/1024/1024:.1f} MB，阈值 {MAX/1024/1024:.0f} MB")
for p in plan:
    print(f"  {p['tag']}: {len(p['files'])} 个附件 {p['size']/1024/1024:.1f} MB")

if total <= MAX:
    print("没超阈值，不用清。")
    sys.exit(0)

# 从最老的开始删，删到降回阈值以下为止；最近 KEEP_NEWEST 版永远保留
victims = [p for p in plan if p["idx"] >= KEEP_NEWEST and p["files"]]
victims.sort(key=lambda p: p["idx"], reverse=True)
freed = 0
todo = []
for p in victims:
    if total - freed <= MAX:
        break
    todo.append(p)
    freed += p["size"]

print(f"需要让出 {freed/1024/1024:.1f} MB，涉及 {len(todo)} 个旧版本：" + "、".join(p["tag"] for p in todo))
if not APPLY:
    print("这是预览，没删任何东西；确认无误后加 --apply 再跑。")
    sys.exit(0)

for p in todo:
    for f in p["files"]:
        url = f"{BASE}/releases/{p['rid']}/attach_files/{f['id']}?access_token={q}"
        req = urllib.request.Request(url, method="DELETE")
        try:
            urllib.request.urlopen(req, timeout=120)
            print(f"  删了 {p['tag']} 的 {f['name']}（{int(f.get('size') or 0)/1024/1024:.1f} MB）")
        except Exception as e:
            print(f"  删 {p['tag']}/{f['name']} 失败：{e}")
            sys.exit(1)

# 删完再核一遍
total2 = 0
for r in releases:
    try:
        files = get(f"{BASE}/releases/{r['id']}/attach_files?access_token={q}")
    except Exception:
        continue
    total2 += sum(int(f.get("size") or 0) for f in files)
print(f"清完剩 {total2/1024/1024:.1f} MB（清理前 {total/1024/1024:.1f} MB）")
PY
