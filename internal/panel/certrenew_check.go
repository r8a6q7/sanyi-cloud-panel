// 证书自动续期这件事最怕的不是"续不上"，是"静默死了"。
//
// 三种死法都不会报错：
//  1. acme.sh 被人删了或挪走了；
//  2. crontab 里那条定时任务不见了，或者指向一个已经被删的文件；
//  3. 任务还在，但系统里的定时服务（crond/cron）压根没在跑。
//
// 三种的共同后果是一样的：现在看着一切正常，九十天后证书到期，
// 访客打开网站是一张红色的"不安全"页面，而用户完全不知道从哪查起。
// 所以这里专门盯这三件事，宁可提前吵一句，也别到期那天才发现。
package panel

import (
	"os"
	"strings"
	"time"
)

// crondStatus 的三种结果。判断不了的时候宁可不说，也不乱报。
const (
	crondUnknown = "" // 不是 systemd 的机器、或者没有 systemctl
	crondOff     = "off"
	crondOn      = "on"
)

// crondStatus 看系统的定时服务在不在跑。
// 服务名各发行版不一样：OpenCloudOS/CentOS 叫 crond，Debian/Ubuntu 叫 cron，
// 还有叫 cronie 的。用 show 看 LoadState 才能分清"装了没启动"和"压根没装"——
// is-active 对不存在的单元也回 inactive，拿它判断会把正常机器冤枉成坏了。
func crondStatus() string { return crondProbe(acmeOtherTimeout) }

// crondProbe 带超时地看一眼定时服务在不在跑。
//
// 告警扫描用它（3 秒）：证书那套是为了"续期任务在不在"必须查准，可以等一分钟；
// 但一轮告警扫描里卡一分钟，后面的项目就都不报了。
func crondProbe(timeout time.Duration) string {
	for _, name := range []string{"crond", "cron", "cronie"} {
		out := runCmdTimeout("systemctl show -p LoadState,ActiveState "+name+" 2>/dev/null", timeout)
		if out == "" || strings.HasPrefix(out, "（") {
			continue
		}
		if !strings.Contains(out, "LoadState=loaded") {
			continue
		}
		if strings.Contains(out, "ActiveState=active") {
			return crondOn
		}
		return crondOff
	}
	return crondUnknown
}

// crontabLines 当前用户的定时任务，一行一条。
// 没有 crontab 时命令会说 "no crontab for xxx" 并返回非零，这里当空处理。
func crontabLines() []string {
	out := runCmdTimeout("crontab -l 2>/dev/null", acmeOtherTimeout)
	if out == "" || strings.HasPrefix(out, "（") {
		return nil
	}
	lines := strings.Split(out, "\n")
	res := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(strings.ReplaceAll(ln, "\r", ""))
		if t == "" {
			continue
		}
		res = append(res, t)
	}
	return res
}

// cronAcmePath 从一条定时任务里把 acme.sh 的路径抠出来。
// 面板写的那条长这样：39 4,10,16,22 * * * "/root/.acme.sh/acme.sh" --cron --home "/root/.acme.sh" > /dev/null
func cronAcmePath(line string) string {
	i := strings.Index(line, "\"")
	if i < 0 {
		return ""
	}
	rest := line[i+1:]
	j := strings.Index(rest, "\"")
	if j <= 0 {
		return ""
	}
	return rest[:j]
}

// renewJudgement 纯判断，不碰系统，方便单测。
// acmeBin：找到的 acme.sh 路径，"" 表示没有。
// cronLines：crontab -l 的结果。
// crond：crondStatus() 的返回值。
func renewJudgement(acmeBin string, cronLines []string, crond string) *Alert {
	if acmeBin == "" {
		return &Alert{
			Key: "cert:renew", Level: stWarn, Kind: "cert",
			Title:  "证书续期的工具不见了",
			Detail: "这台机器上找不到 acme.sh，申请和续期证书全靠它。现在证书还能用，但到期那天没法自动换新的，网站会直接打不开。",
			Action: "到「网站加密锁」随便点一次申请或者续期，面板会顺手把工具装回来。",
			Page:   "/ssl",
		}
	}

	// 任务在不在、指向的文件还存不存在
	var taskPath string
	found := false
	for _, ln := range cronLines {
		if !strings.Contains(ln, "acme.sh") || !strings.Contains(ln, "--cron") {
			continue
		}
		found = true
		if p := cronAcmePath(ln); p != "" {
			taskPath = p
			break
		}
	}
	if !found {
		return &Alert{
			Key: "cert:renew", Level: stWarn, Kind: "cert",
			Title:  "证书不会自动续期了",
			Detail: "系统里的定时任务不见了，没人定时去看证书快到期没有。现在还能用，到期那天网站会直接打不开。",
			Action: "到「网站加密锁」点一次续期，面板会把定时任务重新写回去。",
			Page:   "/ssl",
		}
	}
	if taskPath != "" && !isExecutable(taskPath) {
		return &Alert{
			Key: "cert:renew", Level: stWarn, Kind: "cert",
			Title:  "证书续期的定时任务指着一个不存在的文件",
			Detail: "任务还在，但它每次执行都是空跑一遍，不留任何报错。等证书到期那天网站会直接打不开。",
			Action: "到「网站加密锁」点一次续期，面板会把任务改指向现在这份 acme.sh。",
			Page:   "/ssl",
		}
	}

	if crond == crondOff {
		return &Alert{
			Key: "cert:renew", Level: stWarn, Kind: "cert",
			Title:  "系统的定时服务停着，证书没人去续",
			Detail: "续期任务写在里面，但管定时的那道服务没在跑，到点没人执行。现在看不出来，证书到期网站就打不开了。",
			Action: "把定时服务打开：systemctl enable --now crond（Ubuntu 上叫 cron）。打不开就在「网站加密锁」手动续期应急。",
			Page:   "/ssl",
		}
	}
	return nil
}

// alertCertRenew 把上面那套接到告警里。
// 没有证书记录的机器不查：没申请过证书的人，任务和工具存不存在都不影响他。
func alertCertRenew(certs []SSLCert) []Alert {
	if len(certs) == 0 {
		return nil
	}
	// 面板不是 root 跑的时候，既读不到 root 的定时任务、也改不了，
	// 这时候报"任务没了"是冤枉人。这种情况另有提示，这里不掺一脚。
	if os.Geteuid() != 0 {
		return nil
	}
	if a := renewJudgement(findAcmeBin(), crontabLines(), crondStatus()); a != nil {
		return []Alert{*a}
	}
	return nil
}
