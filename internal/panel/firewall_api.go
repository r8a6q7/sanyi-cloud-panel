package panel

import (
	"net/http"
	"strings"
)

// ---------- 防火墙 ----------
func apiFirewallList(w http.ResponseWriter, r *http.Request) {
	okJSON(w, db.Rules, "ok")
}

func apiFirewallAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	port := strings.TrimSpace(strVal(m, "port"))
	if port == "" {
		failJSON(w, "端口不能为空", 1)
		return
	}
	portsNorm, why := fwPorts(port)
	if why != "" {
		failJSON(w, why, 1)
		return
	}
	// 存规范形式：填 "09996" 也存成 "9996"，台账和下发命令用同一个值
	port = strings.Join(portsNorm, ",")
	direction := strVal(m, "direction")
	if direction == "" {
		direction = "in"
	}
	if direction != "in" {
		failJSON(w, "只管「谁能连进来」这一头。限制这台机器往外连（出站）先不做：写错了会让系统更新、证书续期全都失败，还特别难查", 1)
		return
	}
	protocol := strings.ToLower(strVal(m, "protocol"))
	if protocol == "" {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		failJSON(w, "协议只有 tcp 和 udp 两种", 1)
		return
	}
	src, whySrc := fwSource(strVal(m, "source"))
	if whySrc != "" {
		failJSON(w, whySrc, 1)
		return
	}
	action := strings.ToLower(strVal(m, "action"))
	if action == "" {
		action = "allow"
	}
	if action != "allow" && action != "deny" {
		failJSON(w, "动作只有「放行」和「拒绝」两种", 1)
		return
	}

	// 规则条数上限：每多一条就多一次系统调用，页面也要多渲染一行，
	// 不设上限的话台账和页面都能被拖垮。
	if len(db.Rules) >= maxFwRules {
		failJSON(w, "规则太多了（最多 "+itoa(maxFwRules)+" 条），先把不用的删掉", 1)
		return
	}

	rule := FirewallRule{
		Direction: direction, Protocol: protocol, Port: port,
		Source: src, Action: action, Remark: clipRunes(strVal(m, "remark"), 200), Status: 1, CreatedAt: now(),
	}

	// 会把自己锁在门外的规则，连登记都不登记：留着它迟早有人手滑点「生效」
	if d := fwRuleDanger(rule, Port); d != "" {
		failJSON(w, d, 1)
		return
	}

	// 要先下发，成功后再落台账。
	// 反过来做的话：改前确认档位会先回 code=2，前端带确认头重发一次，
	// 台账里就会多出一条重复规则。
	applyNow := strVal(m, "apply") == "1"
	appliedKind := ""
	if applyNow {
		zh := "把这台机器的防火墙改成：" +
			map[bool]string{true: "放行", false: "拒绝"}[action == "allow"] +
			" " + port + "/" + protocol + "（来源 " + src + "）"
		if !sysGuardGate(w, r, zh) {
			return
		}
		kind, err := fwApply(rule)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		appliedKind = kind
	}

	id := db.next("firewall_rules")
	rule.ID = id
	if applyNow {
		rule.Applied = 1
		rule.Backend = appliedKind
		rule.AppliedAt = now()
		rule.BootID = bootID()
	}
	db.mu.Lock()
	db.Rules = append(db.Rules, rule)
	db.mu.Unlock()
	db.save()
	db.logOp(sessionOf(r).Username, "新增防火墙规则", port)
	if applyNow {
		okJSON(w, map[string]any{"id": id}, "规则已在这台机器的防火墙上生效")
		return
	}
	okJSON(w, map[string]any{"id": id}, "规则已登记。要它真的生效，点右边「生效」")
}

func apiFirewallDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	for i := range db.Rules {
		if db.Rules[i].ID != id {
			continue
		}
		// 已经打到系统上的规则，不能只在台账里删掉——那样系统里会留一条
		// 谁也看不见、谁也撤不掉的规则，下次重装面板就彻底没人知道它了
		if db.Rules[i].Applied == 1 {
			failJSON(w, "这条规则还在系统防火墙上生效，先点「撤回」再删", 1)
			return
		}
		db.mu.Lock()
		db.Rules = append(db.Rules[:i], db.Rules[i+1:]...)
		db.mu.Unlock()
		db.save()
		db.logOp(sessionOf(r).Username, "删除防火墙规则", itoa(id))
		okJSON(w, nil, "规则已删除")
		return
	}
	failJSON(w, "规则不存在", 1)
}
