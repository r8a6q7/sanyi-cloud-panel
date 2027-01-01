package panel

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// startUpgradeUnit 把升级脚本交给 systemd 的独立单元去跑。
//
// 为什么必须是"独立单元"而不是面板自己起子进程：换程序要重启面板，
// 面板一重启，它 cgroup 里的子进程会被一起收掉，脚本跑一半就断了。
//
// 单独抽成函数有两个用处：一是单测能替身（不然跑一次测试会真起一个 systemd 单元，
// 在容器或开发机上直接失败），二是把 exec 这条命令的 #nosec 说明收到一处。
func startUpgradeUnit(unit, desc, scriptPath string) error {
	// #nosec G204 -- 参数数组不过 shell；desc 里的版本号来自 release 标签，不当命令用；
	// 脚本路径由面板自己在数据目录里拼出来，不接受外部输入。
	cmd := exec.Command("systemd-run", "--unit="+unit, "--collect", "--no-block", "--quiet",
		"--description="+desc, "/bin/sh", scriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s", firstLine(string(out)))
	}
	return nil
}

type upgradePlan struct {
	Bin     string
	NewBin  string
	WebDir  string
	NewWeb  string
	Service string
	Port    int
	Result  string
	From    string
	To      string
	Stage   string
	Log     string
	// Attempts/SleepSec 是自检的次数与间隔，默认 45 次 × 2 秒 = 90 秒。
	// 抽成字段是为了测试能把等待压到 0，不然每跑一次测试要干等一分半。
	Attempts int
	SleepSec int
}

func (p upgradePlan) attempts() int {
	if p.Attempts > 0 {
		return p.Attempts
	}
	return 45
}

func (p upgradePlan) sleepSec() int {
	if p.SleepSec > 0 {
		return p.SleepSec
	}
	return 2
}

// shq 单引号转义。脚本里所有路径都要过这一道：
// 面板可能装在带空格或中文的目录，直接拼进去会把脚本拼坏。
func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (p upgradePlan) script() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	w("#!/bin/sh")
	w("# 三亿控云自动升级脚本 —— 由面板自动生成，别手改。")
	w("# 执行者是 systemd 的独立单元，不是面板的儿子，面板重启不会把它带走。")
	w("set -u")
	w("BIN=%s", shq(p.Bin))
	w("NEWBIN=%s", shq(p.NewBin))
	w("WEBDIR=%s", shq(p.WebDir))
	w("NEWWEB=%s", shq(p.NewWeb))
	w("SVC=%s", shq(p.Service))
	w("PORT=%s", shq(strconv.Itoa(p.Port)))
	w("RES=%s", shq(p.Result))
	w("STAGE=%s", shq(p.Stage))
	w("LOG=%s", shq(p.Log))
	w("FROM=%s", shq(p.From))
	w("TO=%s", shq(p.To))
	w("BIN_OLD=\"$BIN.old\"")
	w("WEB_OLD=\"$WEBDIR.old\"")
	w("WEB_BAD=\"$WEBDIR.bad\"")
	w("")
	w("say() { printf '%%s|%%s|%%s' \"$1\" \"$2\" \"$3\" > \"$RES\" 2>/dev/null; }")
	w("log() { printf '%%s %%s\\n' \"$(date '+%%Y-%%m-%%d %%H:%%M:%%S')\" \"$*\" >> \"$LOG\" 2>/dev/null; }")
	w("cleanup() { rm -rf \"$STAGE\" 2>/dev/null; }")
	w("")
	w("# 回滚：把旧程序、旧网页放回去，再拉起来")
	w("rollback() {")
	w("  log \"失败，开始回滚：$1\"")
	w("  if [ -f \"$BIN_OLD\" ]; then cp -f \"$BIN_OLD\" \"$BIN\" 2>/dev/null; fi")
	w("  if [ -d \"$WEB_OLD\" ]; then")
	w("    rm -rf \"$WEB_BAD\" 2>/dev/null")
	w("    mv \"$WEBDIR\" \"$WEB_BAD\" 2>/dev/null")
	w("    rm -rf \"$WEBDIR\" 2>/dev/null")
	w("    mv \"$WEB_OLD\" \"$WEBDIR\" 2>/dev/null")
	w("  fi")
	w("  # 回滚完把\"这次没起来的页面\"删掉，别在系统目录里留一个没人管的 web.bad")
	w("  rm -rf \"$WEB_BAD\" 2>/dev/null")
	w("  systemctl restart \"$SVC\" >/dev/null 2>&1")
	w("  say ROLLBACK \"$FROM\" \"$1。已经退回 $FROM，面板照旧能用\"")
	w("  cleanup")
	w("  exit 1")
	w("}")
	w("")
	// 占位必须是"进行中"，不能是"失败"：脚本跑到一半的每一秒前端都在轮询，
	// 写成 FAIL 的话，在"文件已换、服务已重启、脚本还在等 /healthz"这几秒里，
	// 前端读到的 FAIL 就被当成这次升级失败，红字报"已经退回旧版"，
	// 用户刷新一看又是新版（2026-12-31 真机遇到的就是这个）。
	// 脚本被硬杀的那种，靠 /api/update/status 的 10 分钟超时认出来。
	w("# 先写一条「进行中」占位：万一脚本被硬杀，前端靠超时认出来，不会误报成功或失败")
	w("say PENDING \"$TO\" \"升级脚本正在换程序，别重复点\"")
	w("log \"开始升级 $FROM -> $TO，服务名 $SVC\"")
	w("")
	w("# 1) 留旧版（同目录，回滚时直接搬回去）")
	w("cp -f \"$BIN\" \"$BIN_OLD\" 2>/dev/null || { say FAIL \"$FROM\" \"留旧程序失败，没动任何东西\"; cleanup; exit 1; }")
	w("rm -rf \"$WEB_OLD\" 2>/dev/null")
	w("cp -a \"$WEBDIR\" \"$WEB_OLD\" 2>/dev/null || { say FAIL \"$FROM\" \"留旧网页失败，没动任何东西\"; cleanup; exit 1; }")
	w("")
	w("# 2) 换程序：先放到同目录的临时名再 mv，保证是同一文件系统的原子替换")
	w("cp -f \"$NEWBIN\" \"$BIN.new\" 2>/dev/null || { say FAIL \"$FROM\" \"写新程序失败（磁盘满了？）\"; cleanup; exit 1; }")
	w("chmod 755 \"$BIN.new\" 2>/dev/null || rollback \"新程序加执行权限失败\"")
	w("mv -f \"$BIN.new\" \"$BIN\" 2>/dev/null || rollback \"替换程序文件失败\"")
	w("")
	w("# 3) 换网页目录（先解到新目录，验完再整体换，不留半截）")
	w("rm -rf \"$WEBDIR.new\" 2>/dev/null")
	w("mkdir -p \"$WEBDIR.new\" 2>/dev/null || rollback \"建新网页目录失败\"")
	w("tar -xzf \"$NEWWEB\" -C \"$WEBDIR.new\" 2>/dev/null || rollback \"网页包解压失败\"")
	w("printf '%%s\\n' \"$TO\" > \"$WEBDIR.new/VERSION\"")
	w("rm -rf \"$WEB_BAD\" 2>/dev/null")
	w("mv \"$WEBDIR\" \"$WEB_BAD\" 2>/dev/null || rollback \"挪走旧网页目录失败\"")
	w("mv \"$WEBDIR.new\" \"$WEBDIR\" 2>/dev/null || rollback \"换上新的网页目录失败\"")
	w("")
	w("# 4) 重启并等它自己活过来（最多 90 秒）")
	w("log \"文件换完，重启服务\"")
	w("systemctl restart \"$SVC\" >/dev/null 2>&1")
	w("i=0")
	w("while [ \"$i\" -lt %d ]; do", p.attempts())
	w("  sleep %d", p.sleepSec())
	w("  i=$((i+1))")
	w("  BODY=$(curl -fsS --noproxy '*' --max-time 3 \"http://127.0.0.1:$PORT/healthz\" 2>/dev/null) || BODY=''")
	w("  case \"$BODY\" in")
	w("    *\"$TO\"*)")
	w("      log \"新版本已就绪：$BODY\"")
	w("      say OK \"$TO\" \"已经升到 $TO\"")
	// WEB_OLD 是「留旧网页」那份副本，回滚时才用得上；升级成功就该一起收掉，
	// 不然每升一次就在面板目录里多躺一份完整的旧网页目录（2026-12-30 发版真机上发现的）。
	w("      rm -rf \"$WEB_BAD\" \"$BIN_OLD\" \"$WEB_OLD\" 2>/dev/null")
	w("      cleanup")
	w("      exit 0")
	w("      ;;")
	w("  esac")
	w("done")
	w("")
	w("rollback \"新版本 %d 秒内没起来\"", p.attempts()*p.sleepSec())
	return b.String()
}

func mustReadFile(path string) []byte {
	b, _ := os.ReadFile(path) // #nosec G304 -- 固定落在升级临时目录里
	return b
}
