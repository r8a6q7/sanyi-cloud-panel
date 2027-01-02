#!/bin/sh
# 把已经打好的发布包传到 Gitee Release。
#
# Gitee 没有 GitHub 那种设备码授权，只能用一个私人令牌。
# 令牌从 ~/.git-credentials 里取（推代码时用的那份），取不到就让用户给一个。
#
# 前置：sh scripts/release.sh 已经打好包，标签也已经推到 Gitee。
# 用法：sh scripts/release-gitee.sh        传 internal/panel/config.go 里的版本
#       sh scripts/release-gitee.sh 1.11.13
#
# 重复跑不会出错：已有的 Release 跳过创建，缺哪个文件补哪个。
set -e

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

OWNER="sanyijituan"
REPO="sanyi-cloud-panel"
BASE="https://gitee.com/api/v5/repos/$OWNER/$REPO"

VER="${1:-$(sed -n 's/^[[:space:]]*PanelVersion[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' internal/panel/config.go | head -n1)}"
[ -z "$VER" ] && { echo "读不到版本号"; exit 1; }
TAG="v$VER"
OUT="$ROOT/../sanyi-release-v$VER"

TOKEN="${GITEE_TOKEN:-}"
if [ -z "$TOKEN" ] && [ -f "$HOME/.git-credentials" ]; then
  TOKEN=$(sed -n 's|https://[^:]*:\([^@]*\)@gitee.com.*|\1|p' "$HOME/.git-credentials" | head -n1)
fi
[ -z "$TOKEN" ] && { echo "没有 Gitee 令牌（GITEE_TOKEN 或 ~/.git-credentials）"; exit 1; }

for f in sanyi-panel-linux-amd64 sanyi-panel-linux-arm64 sanyi-panel-web.tar.gz sanyi-cloud-panel-source.zip checksums.txt; do
  [ -f "$OUT/$f" ] || { echo "缺文件：$OUT/$f，先跑 sh scripts/release.sh"; exit 1; }
done

NOTES=$(awk -v tag="## $TAG" '
  $0 ~ "^"tag { f=1; next }
  f && /^## / { exit }
  f { print }
' CHANGELOG.md)

echo "== 版本 $TAG =="
export NOTES TAG TOKEN

# 取 id 必须解析 JSON：回包里 author 那层也有个 "id"，按字符串抠会抠到别人头上，
# 后面拿它当 Release 号就是 404。
RID=$(curl -s --max-time 60 "$BASE/releases/tags/$TAG?access_token=$TOKEN" | python3 -c '
import json,sys
try:
    d=json.load(sys.stdin)
    print(d.get("id") or "")
except Exception:
    print("")
')

if [ -n "$RID" ]; then
  echo "Release 已存在（id=$RID），只补缺的文件"
else
  echo "建 Release…"
  python3 -c '
import json,os,urllib.request
payload=json.dumps({"access_token":os.environ["TOKEN"],"tag_name":os.environ["TAG"],
 "target_commitish":"main","name":os.environ["TAG"],
 "body":os.environ.get("NOTES","")},ensure_ascii=False).encode()
req=urllib.request.Request("https://gitee.com/api/v5/repos/sanyijituan/sanyi-cloud-panel/releases",
 data=payload,headers={"Content-Type":"application/json"},method="POST")
r=json.load(urllib.request.urlopen(req,timeout=60))
print("  新 Release id=",r.get("id"))
open("/tmp/._gitee_rid","w").write(str(r.get("id","")))
'
  RID=$(cat /tmp/._gitee_rid); rm -f /tmp/._gitee_rid
  [ -z "$RID" ] && { echo "建 Release 失败"; exit 1; }
fi

python3 - "$RID" "$OUT" <<'PY'
import json,os,sys,time,urllib.request,uuid
rid=sys.argv[1]; out=sys.argv[2]; tk=os.environ["TOKEN"]
api=f"https://gitee.com/api/v5/repos/sanyijituan/sanyi-cloud-panel/releases/{rid}/attach_files?access_token={tk}"
try:
    r=json.load(urllib.request.urlopen(f"https://gitee.com/api/v5/repos/sanyijituan/sanyi-cloud-panel/releases/{rid}?access_token={tk}",timeout=60))
    have={a["name"] for a in r.get("assets",[])}
except Exception:
    have=set()

files=["sanyi-panel-linux-amd64","sanyi-panel-linux-arm64","sanyi-panel-web.tar.gz","sanyi-cloud-panel-source.zip","checksums.txt"]
for f in files:
    if f in have:
        print("  已有",f,"，跳过"); continue
    data=open(os.path.join(out,f),"rb").read()
    ok=False
    for attempt in range(1,4):
        b="----b"+uuid.uuid4().hex
        body=(f"--{b}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{f}\"\r\n"
              "Content-Type: application/octet-stream\r\n\r\n").encode()+data+f"\r\n--{b}--\r\n".encode()
        req=urllib.request.Request(api,data=body,headers={"Content-Type":f"multipart/form-data; boundary={b}"},method="POST")
        try:
            res=json.load(urllib.request.urlopen(req,timeout=600))
            print("  上传",f,"→ ok",res.get("size")); ok=True; break
        except Exception as e:
            msg=str(e)+str(getattr(e,'read',lambda:b'')()[:120])
            print("  上传",f,"第",attempt,"次失败：",msg[:120])
            # 503/超时多为网关抖动，同一份数据重传即可；4xx 是权限或格式问题，重试没意义
            if " 4" in msg[:40] and "503" not in msg:
                break
            time.sleep(5)
    if not ok:
        print("  上传",f,"最终失败"); sys.exit(1)
PY

echo
echo "== 核对 =="
curl -s --max-time 60 "$BASE/releases/tags/$TAG?access_token=$TOKEN" | python3 -c "
import json,sys
d=json.load(sys.stdin)
names=[a['name'] for a in d.get('assets',[])]
print('tag',d.get('tag_name'),'| 资产',len(names),'个:',', '.join(names))
"
echo "发完了：https://gitee.com/$OWNER/$REPO/releases/tag/$TAG"

# Gitee 免费仓库发行版附件只有 1GB，一版约 46MB，攒到阈值就把最老几个版本的上传附件删掉
# （tag 和 Release 说明留着，旧版二进制 GitHub 那边还在）。清理失败不影响本次发版。
echo
sh "$ROOT/scripts/gitee-prune.sh" --apply || echo "（附件清理没跑成，稍后手动执行 sh scripts/gitee-prune.sh）"
