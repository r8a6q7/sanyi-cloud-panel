package panel

import (
	"net/http"
	"strings"
	"sync/atomic"
)

// 「整机只读」：这台面板只给人看，什么都不改。
//
// 跟 sysGuard 那三档不是一回事。那三档护的是"机器上原本就有的东西"——装软件、
// 防火墙、别人的站点和库；面板自己建的站照样能改。这里护的是全部：建站、改配置、
// 传文件、删库、跑备份、点升级、换证书，一律挡在门外。
//
// 什么时候用：把面板接到别人机器上看一眼、给客户演示、交接期间怕有人顺手动了
// 不该动的东西。看完关掉就恢复原样。
//
// 只挡"人从网页和接口发起的动作"。后台自己的活儿（证书续期、到期停站、计划任务、
// 告警巡检、备份同步）照常跑——要是把后台也冻住，证书会过期、到期站不提示、
// 备份不落地，那比放开更糟。
const readonlyKey = "readonly_all"

// readonlyFlag 是给中间件用的。中间件跑在任何锁的外面，这时候去读台账里的
// map 就是并发读写；所以开关单独存一份在原子变量里，改动时同步。
var readonlyFlag atomic.Bool

func readonlyOn() bool { return readonlyFlag.Load() }

// readonlyLoad 启动时把开关读回内存，然后全程只看这个原子变量。
func readonlyLoad() {
	readonlyFlag.Store(strings.TrimSpace(db.getSetting(readonlyKey)) == "1")
}

// readonlySet 写开关。调用方必须已经持有全局写锁（设置接口在 storeGuard 里）。
func readonlySet(on bool) {
	if on {
		db.setSetting(readonlyKey, "1")
	} else {
		db.setSetting(readonlyKey, "")
	}
	readonlyFlag.Store(on)
}

// readonlyAllow 这些口子必须放行，否则一开就把自己锁死在门外：
//   - 登录、登出：不登录连"现在是只读"都看不见，更没法关
//   - 同意协议：第一次进来会卡在同意页，永远进不去
//   - 改面板设置：只读开关本身只能从这里关（接口里另有硬限制，见 apiSettingsPanel）
//   - /mcp：这是 POST 一条 JSON-RPC，读工具和写工具走同一个口子，
//     在这里按方法拦会把"查一下"也拦掉；写工具在 handleMCPCall 里单独拒
func readonlyAllow(r *http.Request) bool {
	switch r.URL.Path {
	case "/healthz", "/logout", "/mcp":
		return true
	case "/login", "/api/agree", "/api/settings/panel":
		return r.Method == http.MethodPost
	}
	return false
}

// readonlyBlocks 这个请求该不该被挡。
func readonlyBlocks(r *http.Request) bool {
	if !readonlyFlag.Load() {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return !readonlyAllow(r)
}

// readonlyReject 挡下来的回话。文案要说清"不是坏了，是有人设的"，还要告诉人
// 去哪儿解开——不然用户只会以为面板出故障了。
func readonlyReject(w http.ResponseWriter, r *http.Request) {
	msg := "这台面板现在设成了「只给人看」：查、看、导出都能用，改东西一律不让。" +
		"要用改的功能，先到「设置 → 这台面板能不能改」把它关掉"
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
		failCode(w, codeReadOnly, msg)
		return
	}
	// 非接口的写请求（理论上只剩老式表单）：退回面板首页，别甩一屏 JSON 给人。
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}
