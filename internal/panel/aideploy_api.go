// AI 整站部署的对外接口：申请发布、查进度、管理员确认、回滚、取消，
// 以及站点级的开关与模式设置。
//
// 权限边界分两层，别混：
//   - 部署令牌：只能申请、只能查自己提的那一条；不能确认、不能回滚。
//   - 管理员会话：能确认、能回滚、能改开关。
//
// 部署令牌在 apiAuth 里会被包成管理员会话，所以判断“是不是管理员本人”
// 必须两个条件一起看：currentAPIToken(r) == nil（是人，不是令牌）
// 且 isAdmin(r)（角色真是管理员，站点管理员登录也没有令牌）。
// 只判前者会把站点管理员当成管理员，那就是越权。
package panel

import (
	"net/http"
	"os"
	"strings"
	"time"
)

// aiIsAdminHuman 当前请求是不是管理员本人。
// 两个条件都要：不是令牌（是登录进来的人），而且角色确实是管理员。
// 只看「不是令牌」不够——站点管理员登录也没有令牌，那样会被当成管理员。
func aiIsAdminHuman(r *http.Request) bool {
	return currentAPIToken(r) == nil && isAdmin(r)
}

// apiAIDeployCreate 申请发布。只收 check_id 和 request_id。
func apiAIDeployCreate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	body := jsonBody(r)
	checkID := strings.TrimSpace(strVal(body, "check_id"))
	requestID := strings.TrimSpace(strVal(body, "request_id"))

	data, issue, status := aiCreateDeployment(r, id, checkID, requestID)
	if issue != nil {
		writeAIIssue(w, status, *issue)
		return
	}
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": data})
}

// aiCreateDeployment 拿一份预检结果去申请发布。
//
// HTTP 接口和 MCP 工具都走这一个：校验规则、幂等判断、一次只准一单的锁，
// 全都得一样。两个入口各写一遍，早晚一边改了另一边没改。
func aiCreateDeployment(r *http.Request, id int, checkID, requestID string) (map[string]any, *AIDeployIssue, int) {
	if checkID == "" {
		return nil, &AIDeployIssue{Error: "CHECK_EXPIRED", Msg: "没给 check_id",
			Action: "先调预检接口，拿到 check_id 再来"}, http.StatusBadRequest
	}
	if requestID == "" || len(requestID) > 128 {
		return nil, &AIDeployIssue{Error: "REQUEST_ID_REQUIRED", Msg: "request_id 不能为空，最多 128 字节",
			Action: "每次发布给一个不重复的编号，网络超时重试时沿用同一个，面板靠它防重复发布"}, http.StatusBadRequest
	}

	storeMu.RLock()
	_, code, msg := aiDeploySite(id)
	set := aiSettingFor(id)
	storeMu.RUnlock()
	if code != "" {
		return nil, &AIDeployIssue{Error: code, Msg: msg,
			Action: "先让管理员在面板里把这个站调整成纯静态站"}, http.StatusForbidden
	}
	if issue := aiRequireTokenSite(r, id); issue != nil {
		return nil, issue, http.StatusForbidden
	}
	if !set.Enabled || set.Mode == aiModeInspect {
		return nil, &AIDeployIssue{Error: "MODE_NOT_ALLOWED", Msg: "这个站现在是只检查模式，不接受发布",
			Action: "让管理员在站点里打开“允许 AI 发布”"}, http.StatusForbidden
	}

	check, ok := aiChecks.get(checkID)
	if !ok || check.SiteID != id {
		return nil, &AIDeployIssue{Error: "CHECK_EXPIRED", Msg: "这个预检编号不存在或不属于这个站",
			Action: "重新预检一次"}, http.StatusNotFound
	}
	if check.Status != "passed" {
		return nil, &AIDeployIssue{Error: "CHECK_EXPIRED", Msg: "这次预检没有通过或者已经用过",
			Action: "按预检报的问题改完再预检"}, http.StatusConflict
	}
	if check.RulesVersion != set.RulesVersion {
		return nil, &AIDeployIssue{Error: "RULES_CHANGED", Msg: "规则版本变了",
			Action: "重新预检"}, http.StatusConflict
	}
	if check.CheckerVersion != aiCheckerVersion {
		return nil, &AIDeployIssue{Error: "CHECKER_CHANGED", Msg: "面板检查口径升级了",
			Action: "重新预检"}, http.StatusConflict
	}
	if exp, err := time.ParseInLocation("2006-01-02 15:04:05", check.ExpiresAt, time.Local); err == nil && time.Now().After(exp) {
		return nil, &AIDeployIssue{Error: "CHECK_EXPIRED", Msg: "预检过期了", Actual: check.ExpiresAt,
			Action: "15 分钟内发布，或者重新预检"}, http.StatusConflict
	}

	// 幂等：同一个令牌、同一个 request_id，包和基准没变就直接回原来那条
	if old, ok := aiDeploys.byRequestKey(id, check.TokenID, requestID); ok {
		if old.PackageSHA256 == check.PackageSHA256 && old.BaseTreeHash == check.BaseTreeHash {
			return aiDeployView(old, set), nil, 0
		}
		return nil, &AIDeployIssue{Error: "REQUEST_ID_CONFLICT", Msg: "这个 request_id 以前用过，但包不一样了",
			Action: "换一个新的 request_id；同一个 request_id 只能配同一个包"}, http.StatusConflict
	}

	// 一次只允许一个没结束的发布（含等待确认）。
	// 这段要加锁：两个并发请求都先查“没有在跑的”，再各自插一条，
	// 就成了两条同时跑，互相换目录。
	// 顺手把放太久没人管的单作废，不然一个忘点的按钮会把新申请全堵死
	aiExpireWaitingDeployments()

	aiDeployMu.Lock()
	defer aiDeployMu.Unlock()
	if act, ok := aiDeploys.activeForSite(id); ok {
		return nil, &AIDeployIssue{Error: "DEPLOY_IN_PROGRESS",
			Msg:    "这个站还有一次没结束的发布：" + act.ID + "（" + act.Status + "）",
			Actual: act.ID, Action: "等它结束，或者先把它取消"}, http.StatusConflict
	}

	newStatus := aiStWaitingConfirm
	message := "已受理，等管理员在面板里点确认"
	if set.Mode == aiModeAuto {
		newStatus = aiStQueued
		message = "已受理，马上开始发布"
	}

	rec := AIDeployRecord{
		ID:               aiRandID(),
		SiteID:           id,
		TokenID:          check.TokenID,
		CheckID:          checkID,
		RequestID:        requestID,
		Kind:             "deploy",
		PackageSHA256:    check.PackageSHA256,
		ManifestSHA256:   check.ManifestSHA256,
		BaseTreeHash:     check.BaseTreeHash,
		RulesVersion:     check.RulesVersion,
		Status:           newStatus,
		Stage:            "",
		Message:          message,
		BackupDir:        "",
		PrevDeploymentID: aiDeploys.latestSucceeded(id),
		Changes:          check.Changes,
		Files:            check.Files,
		Bytes:            check.UnpackedBytes,
		CreatedAt:        now(),
	}
	aiDeploys.put(rec)
	aiDeploys.pruneDeployRecords(200)
	// 预检记录立刻占给这条单，防止两个 request_id 抢同一份预检
	aiChecks.consume(checkID, rec.ID)

	if newStatus == aiStQueued {
		go aiRunDeployment(rec.ID)
		rec, _ = aiDeploys.get(rec.ID)
	}
	return aiDeployView(rec, set), nil, 0
}

// aiDeployView 给调用方看的字段，内部路径一律不外泄。
func aiDeployView(r AIDeployRecord, set AIDeploySetting) map[string]any {
	out := map[string]any{
		"deployment_id":   r.ID,
		"site_id":         r.SiteID,
		"kind":            r.Kind,
		"status":          r.Status,
		"stage":           r.Stage,
		"message":         r.Message,
		"error":           r.Error,
		"check_id":        r.CheckID,
		"request_id":      r.RequestID,
		"package_sha256":  r.PackageSHA256,
		"base_tree_hash":  r.BaseTreeHash,
		"verified":        r.Verified,
		"rolled_back":     r.RolledBack,
		"rollback_status": r.RollbackStatus,
		"files":           r.Files,
		"bytes":           r.Bytes,
		"changes":         r.Changes,
		"created_at":      r.CreatedAt,
		"updated_at":      r.UpdatedAt,
		"finished_at":     r.FinishedAt,
		"mode":            set.Mode,
		"needs_confirm":   r.Status == aiStWaitingConfirm,
	}
	if r.ConfirmedBy != "" {
		out["confirmed_by"] = r.ConfirmedBy
		out["confirmed_at"] = r.ConfirmedAt
	}
	return out
}

// apiAIDeployGet 查一条部署进度。令牌只能查自己提的。
func apiAIDeployGet(w http.ResponseWriter, r *http.Request) {
	siteID := pathID(r, "id")
	depID := strings.TrimSpace(r.PathValue("deployment_id"))
	rec, ok := aiDeploys.get(depID)
	if !ok || rec.SiteID != siteID {
		writeAIFail(w, http.StatusNotFound, "DEPLOY_NOT_FOUND", "没有这条部署记录", "", "核对 deployment_id")
		return
	}
	if issue := aiRequireTokenSite(r, siteID); issue != nil {
		writeAIIssue(w, http.StatusForbidden, *issue)
		return
	}
	storeMu.RLock()
	set := aiSettingFor(siteID)
	storeMu.RUnlock()
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiDeployView(rec, set)})
}

// apiAIDeployList 最近若干条，面板页用。
func apiAIDeployList(w http.ResponseWriter, r *http.Request) {
	siteID := pathID(r, "id")
	if issue := aiRequireTokenSite(r, siteID); issue != nil {
		writeAIIssue(w, http.StatusForbidden, *issue)
		return
	}
	list := aiDeploys.listForSite(siteID, 30)
	out := make([]map[string]any, 0, len(list))
	storeMu.RLock()
	set := aiSettingFor(siteID)
	storeMu.RUnlock()
	for _, it := range list {
		out = append(out, aiDeployView(it, set))
	}
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": map[string]any{"items": out}})
}

// apiAIDeployConfirm 管理员点确认，才真正开始换。
func apiAIDeployConfirm(w http.ResponseWriter, r *http.Request) {
	if !aiIsAdminHuman(r) {
		writeAIFail(w, http.StatusForbidden, "ADMIN_REQUIRED", "确认发布只能由管理员在面板里点", "",
			"让管理员登录面板确认，或者把站点改成自动发布")
		return
	}
	siteID := pathID(r, "id")
	depID := strings.TrimSpace(r.PathValue("deployment_id"))

	var out AIDeployRecord
	var code, msg string
	aiDeployMu.Lock()
	rec, ok := aiDeploys.get(depID)
	switch {
	case !ok || rec.SiteID != siteID:
		code, msg = "DEPLOY_NOT_FOUND", "没有这条部署记录"
	case rec.Status == aiStWaitingConfirm:
		rec, _ = aiDeploys.patch(depID, func(x *AIDeployRecord) {
			x.Status = aiStQueued
			x.Message = "管理员已确认，开始发布"
			x.ConfirmedBy = aiActorName(r)
			x.ConfirmedAt = now()
		})
		out = rec
	default:
		code = "INVALID_STATUS"
		msg = "这条部署现在是 " + rec.Status + "，只有等待确认的才能确认"
	}
	aiDeployMu.Unlock()
	if code != "" {
		st := http.StatusConflict
		if code == "DEPLOY_NOT_FOUND" {
			st = http.StatusNotFound
		}
		writeAIFail(w, st, code, msg, "", "刷新一下列表看看当前状态")
		return
	}

	// 确认后同步跑完再回话：管理员点了按钮，就该当场看到结果。
	// 站点大、文件多时这里会慢一点，但不会出现“点了没反应”。
	out = aiRunDeployment(out.ID)
	storeMu.RLock()
	set := aiSettingFor(siteID)
	storeMu.RUnlock()
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiDeployView(out, set)})
}

// apiAIDeployCancel 取消还没开始的发布。已经在换目录的不许取消。
func apiAIDeployCancel(w http.ResponseWriter, r *http.Request) {
	siteID := pathID(r, "id")
	depID := strings.TrimSpace(r.PathValue("deployment_id"))
	if issue := aiRequireTokenSite(r, siteID); issue != nil {
		writeAIIssue(w, http.StatusForbidden, *issue)
		return
	}
	var out AIDeployRecord
	var code, msg string
	aiDeployMu.Lock()
	rec, ok := aiDeploys.get(depID)
	switch {
	case !ok || rec.SiteID != siteID:
		code, msg = "DEPLOY_NOT_FOUND", "没有这条部署记录"
	case rec.Status == aiStWaitingConfirm || rec.Status == aiStQueued:
		rec, _ = aiDeploys.patch(depID, func(x *AIDeployRecord) {
			x.Status = aiStCancelled
			x.Message = "已取消"
			x.FinishedAt = now()
		})
		out = rec
		// 预检还回去：只是没人确认，包还是合格的，不用重传
		if rec.CheckID != "" {
			aiChecks.release(rec.CheckID, rec.ID)
		}
	default:
		code = "CANNOT_CANCEL"
		msg = "已经在换文件了（" + rec.Status + "），这时候不能取消，只能等结果，不满意再回滚"
	}
	aiDeployMu.Unlock()
	if code != "" {
		st := http.StatusConflict
		if code == "DEPLOY_NOT_FOUND" {
			st = http.StatusNotFound
		}
		writeAIFail(w, st, code, msg, "", "刷新一下列表")
		return
	}
	storeMu.RLock()
	set := aiSettingFor(siteID)
	storeMu.RUnlock()
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiDeployView(out, set)})
}

// apiAIDeployRollback 管理员人工回滚到指定版本。
func apiAIDeployRollback(w http.ResponseWriter, r *http.Request) {
	if !aiIsAdminHuman(r) {
		writeAIFail(w, http.StatusForbidden, "ADMIN_REQUIRED", "回滚只能由管理员操作", "",
			"让管理员登录面板处理")
		return
	}
	siteID := pathID(r, "id")
	body := jsonBody(r)
	backupID := strings.TrimSpace(strVal(body, "backup_id"))
	expected := strings.TrimSpace(strVal(body, "expected_current_deployment_id"))

	entry, ok := aiRollbacks.get(backupID)
	if !ok || entry.SiteID != siteID {
		writeAIFail(w, http.StatusNotFound, "BACKUP_NOT_FOUND", "没有这个可回滚的版本", "",
			"先看这个站的回滚版本列表，挑一个还在的")
		return
	}

	// 单站锁：回滚也是动目录
	if !aiSiteTryLock(siteID) {
		writeAIFail(w, http.StatusConflict, "SITE_BUSY", "这个站正在被别的操作占用", "", "等它结束再来")
		return
	}
	defer aiSiteUnlock(siteID)

	storeMu.RLock()
	site, code, msg := aiDeploySite(siteID)
	parent := aiSiteParent(site)
	storeMu.RUnlock()
	if code != "" {
		writeAIFail(w, http.StatusForbidden, code, msg, "", "站点状态变了，先看面板")
		return
	}

	// 说清楚“现在线上是哪一版”，防止点错版本
	cur := aiDeploys.latestSucceeded(siteID)
	if expected != "" && expected != cur {
		writeAIFail(w, http.StatusConflict, "STALE_ROLLBACK",
			"线上版本和你看到的不一致，怕回错", "现在线上是 "+cur,
			"刷新一下页面，确认要回的是哪一版再来")
		return
	}

	srcDir := parent2(parent, entry.Dir)
	if _, err := os.Stat(srcDir); err != nil {
		writeAIFail(w, http.StatusNotFound, "BACKUP_NOT_FOUND", "这个版本的目录已经被清理了", entry.Dir,
			"只保留最近 3 个版本，更早的没了；用文件备份恢复")
		return
	}

	rec := AIDeployRecord{
		ID: aiRandID(), SiteID: siteID, Kind: "rollback",
		Status: aiStQueued, Message: "开始换回旧版",
		BackupID: backupID, RestoreFrom: entry.Dir, ExpectedCur: expected,
		PrevDeploymentID: cur,
		CreatedAt:        now(),
		Files:            entry.Files, Bytes: entry.Bytes,
	}
	aiDeploys.put(rec)

	// 回滚也写成一次“切换”，只是源不是 zip
	out := aiRunRollback(rec, site, srcDir)
	storeMu.RLock()
	set := aiSettingFor(siteID)
	storeMu.RUnlock()
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiDeployView(out, set)})
}

func parent2(parent, name string) string { return strings.TrimRight(parent, "/") + "/" + name }

// aiActorName 操作人名字，写进记录里好追溯。
func aiActorName(r *http.Request) string {
	if s := sessionOf(r); s != nil {
		return s.Username
	}
	return "admin"
}

// boolFromAny 前端传 true / "true" / 1 都认。
func boolFromAny(v any, def bool) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		b := strings.EqualFold(strings.TrimSpace(t), "true") || strings.TrimSpace(t) == "1"
		return b
	case float64:
		return t != 0
	case int:
		return t != 0
	}
	return def
}

// apiAIRollbackVersions 这个站还能回滚到哪几版。
func apiAIRollbackVersions(w http.ResponseWriter, r *http.Request) {
	siteID := pathID(r, "id")
	if issue := aiRequireTokenSite(r, siteID); issue != nil {
		writeAIIssue(w, http.StatusForbidden, *issue)
		return
	}
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiVersionsPayload(siteID)})
}

// aiVersionsPayload 现在跑的是哪一版、能退回哪几版。接口和 MCP 工具共用。
func aiVersionsPayload(siteID int) map[string]any {
	list := aiRollbacks.list(siteID)
	out := make([]map[string]any, 0, len(list))
	storeMu.RLock()
	site, _, _ := aiDeploySite(siteID)
	parent := aiSiteParent(site)
	storeMu.RUnlock()
	for _, e := range list {
		if _, err := os.Stat(parent2(parent, e.Dir)); err != nil {
			continue // 目录没了就不列，避免点了才发现不存在
		}
		out = append(out, map[string]any{
			"backup_id":     e.ID,
			"deployment_id": e.DeploymentID,
			"created_at":    e.CreatedAt,
			"files":         e.Files,
			"bytes":         e.Bytes,
		})
	}
	return map[string]any{
		"items": out, "current_deployment_id": aiDeploys.latestSucceeded(siteID),
	}
}

// apiAISettingsGet 站点开关和模式。
func apiAISettingsGet(w http.ResponseWriter, r *http.Request) {
	siteID := pathID(r, "id")
	storeMu.RLock()
	set := aiSettingFor(siteID)
	_, code, msg := aiDeploySite(siteID)
	storeMu.RUnlock()
	data := map[string]any{
		"enabled":         set.Enabled,
		"mode":            set.Mode,
		"rules_version":   set.RulesVersion,
		"checker_version": aiCheckerVersion,
		"static_eligible": code == "",
		"static_reason":   msg,
	}
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": data})
}

// apiAISettingsSet 改开关和模式。只有管理员能改。
func apiAISettingsSet(w http.ResponseWriter, r *http.Request) {
	if !aiIsAdminHuman(r) {
		writeAIFail(w, http.StatusForbidden, "ADMIN_REQUIRED", "改发布设置只能由管理员操作", "", "让管理员登录面板改")
		return
	}
	siteID := pathID(r, "id")
	body := jsonBody(r)

	mode := strings.TrimSpace(strVal(body, "mode"))
	enabled := boolFromAny(body["enabled"], false)

	storeMu.RLock()
	_, code, msg := aiDeploySite(siteID)
	storeMu.RUnlock()
	if code != "" && enabled {
		writeAIFail(w, http.StatusForbidden, code, msg, "", "先把这个站弄成纯静态站再开发布")
		return
	}
	if !aiModeValid(mode) {
		writeAIFail(w, http.StatusBadRequest, "MODE_NOT_ALLOWED", "模式只能是 inspect_only / confirm / auto", mode,
			"改成这三种之一")
		return
	}
	// HTTP 下不给自动发布：一路明文，拦不住中间人换包
	if mode == aiModeAuto && !panelHTTPS(r) {
		writeAIFail(w, http.StatusBadRequest, "HTTPS_REQUIRED", "没开 HTTPS 的时候不能开自动发布", "",
			"先用 https 打开面板，或者选“确认后发布”")
		return
	}
	if !enabled {
		mode = aiModeInspect
	}

	storeMu.Lock()
	found := false
	for i := range db.AIDeploy {
		if db.AIDeploy[i].SiteID == siteID {
			db.AIDeploy[i].Enabled = enabled
			db.AIDeploy[i].Mode = mode
			found = true
			break
		}
	}
	if !found {
		db.AIDeploy = append(db.AIDeploy, AIDeploySetting{SiteID: siteID, Enabled: enabled, Mode: mode, RulesVersion: aiContractVersion})
	}
	db.save()
	storeMu.Unlock()
	storeMu.RLock()
	set := aiSettingFor(siteID)
	storeMu.RUnlock()
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": map[string]any{
		"enabled": set.Enabled, "mode": set.Mode,
	}})
}

// panelHTTPS 面板本身是不是 https 进来的（反代场景看 X-Forwarded-Proto）。
func panelHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}
