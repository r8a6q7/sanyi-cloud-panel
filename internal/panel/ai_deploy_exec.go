package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var aiDeployMu sync.Mutex // 串行化“创建/确认”这种改记录的短动作

// aiRunDeployment 真正干活。返回最终记录。
func aiRunDeployment(id string) AIDeployRecord {
	rec, ok := aiDeploys.get(id)
	if !ok {
		return AIDeployRecord{ID: id, Status: aiStFailed, Error: "NOT_FOUND"}
	}
	fail := func(code, msg string) AIDeployRecord {
		out, _ := aiDeploys.patch(id, func(r *AIDeployRecord) {
			r.Status = aiStFailed
			r.Error = code
			r.Message = msg
			r.Stage = ""
			r.FinishedAt = now()
		})
		aiClearRecovery()
		// 忙、磁盘不够这类失败跟包本身没关系，预检还原样能用，
		// 让 AI 重传一次 20MB 的包纯属折腾人。
		if code == "SITE_BUSY" || code == "INSUFFICIENT_DISK" || code == "RULES_CHANGED" {
			aiChecks.release(out.CheckID, id)
		}
		return out
	}

	// 一次只能有一件大活：和备份、恢复、搬迁互斥
	if why := beginHeavy(); why != "" {
		return fail("SITE_BUSY", why)
	}
	defer releaseHeavy()

	// 单站锁：拿不到就明说，不硬等
	if !aiSiteTryLock(rec.SiteID) {
		return fail("SITE_BUSY", "这个站正在被别的操作占用（部署或文件改动），等它结束再来")
	}
	defer aiSiteUnlock(rec.SiteID)

	// —— 拿到锁之后，全部重查 ——
	storeMu.RLock()
	site, code, msg := aiDeploySite(rec.SiteID)
	set := aiSettingFor(rec.SiteID)
	storeMu.RUnlock()
	if code != "" {
		return fail(code, msg)
	}
	if !set.Enabled || set.Mode == aiModeInspect {
		return fail("MODE_NOT_ALLOWED", "这个站已经关掉发布，或者改回了只检查")
	}
	if set.RulesVersion != rec.rulesVersionOf() {
		return fail("RULES_CHANGED", "规则变了，需要重新预检")
	}

	check, ok := aiChecks.get(rec.CheckID)
	if !ok {
		return fail("CHECK_EXPIRED", "预检记录不在了，重新预检")
	}
	// 预检在申请那一刻就被这条单占住了，所以 consumed 也要认，
	// 但只认被自己占的那份，别人占的不行。
	usable := check.Status == "passed" || (check.Status == "consumed" && check.ConsumedBy == rec.ID)
	if !usable {
		return fail("CHECK_EXPIRED", "这次预检已经失效，重新预检")
	}
	if check.RulesVersion != set.RulesVersion {
		return fail("RULES_CHANGED", "规则变了，需要重新预检")
	}
	if check.CheckerVersion != aiCheckerVersion {
		return fail("CHECKER_CHANGED", "面板升级后检查口径变严了，需要重新预检")
	}
	if exp, err := time.ParseInLocation("2006-01-02 15:04:05", check.ExpiresAt, time.Local); err == nil && time.Now().After(exp) {
		return fail("CHECK_EXPIRED", "预检超过 15 分钟，重新预检")
	}

	// 包还在不在、是不是同一个包
	if check.TempDir == "" {
		return fail("CHECK_EXPIRED", "预检临时包已经清理，重新预检")
	}
	pkgPath := filepath.Join(check.TempDir, "package.zip")
	pkgSHA, err := aiSHA256File(pkgPath)
	if err != nil {
		return fail("PACKAGE_CHANGED", "预检的包不在了，重新预检")
	}
	if pkgSHA != rec.PackageSHA256 || pkgSHA != check.PackageSHA256 {
		return fail("PACKAGE_CHANGED", "包的指纹和预检时不一致，请对最终要发布的包重新预检")
	}

	// 线上有没有被人手动改过
	nowHash, _, _ := aiTreeHash(site.RootPath)
	if nowHash != rec.BaseTreeHash {
		return fail("SITE_CHANGED", "预检之后网站文件被改过，重新预检；这次没动任何文件")
	}

	// —— 从原包重新解包，不信预检目录 ——
	work, err := aiNewCheckDir()
	if err != nil {
		return fail("INSUFFICIENT_DISK", "建不了发布临时目录："+err.Error())
	}
	defer os.RemoveAll(work)

	aiDeploys.patch(id, func(r *AIDeployRecord) { r.Status = aiStBackingUp; r.Stage = "重新解包并复核" })
	res, err := aiScanPackage(pkgPath, work, "") // base 传空：不再算一遍差异
	if err != nil {
		return fail("PACKAGE_INVALID", "重新解包失败："+err.Error())
	}
	if res.ViolationTotal > 0 {
		return fail("PACKAGE_CHANGED", "重新解包后检查没通过，包在预检后被换过")
	}
	if res.ManifestSHA256 != rec.ManifestSHA256 || res.ManifestSHA256 != check.ManifestSHA256 {
		return fail("PACKAGE_CHANGED", "解出来的文件清单和预检不一致，包被换过了")
	}
	unpacked := filepath.Join(work, "unpacked")
	if _, err := os.Stat(filepath.Join(unpacked, "index.html")); err != nil {
		return fail("ENTRYPOINT_MISSING", "包里没有 index.html")
	}

	// —— 临时区配额：复制过去要多占一份地方，不能把盘塞满 ——
	// 塞满磁盘的后果不是“发布失败”，而是整台机器上的数据库、日志、
	// 别的站点全都写不进去。宁可这次不发。
	parent := aiSiteParent(site)
	if used := aiSiteTempUsage(rec.SiteID); used+res.UnpackedBytes > aiSiteTempQuota {
		return fail("INSUFFICIENT_DISK",
			"这个站的临时区放不下这次发布：已用 "+humanSize(used)+
				"，这次要 "+humanSize(res.UnpackedBytes)+"，上限 "+humanSize(aiSiteTempQuota))
	}
	if used := aiTempUsage(); used+res.UnpackedBytes > aiGlobalTempQuota {
		return fail("INSUFFICIENT_DISK",
			"面板临时区总用量快满了：已用 "+humanSize(used)+"，上限 "+humanSize(aiGlobalTempQuota))
	}

	stagingName := aiRandDirName(aiDeploySuffix)
	staging := filepath.Join(parent, stagingName)
	if err := aiCopyTree(unpacked, staging); err != nil {
		return fail("INSUFFICIENT_DISK", "复制到切换区失败："+err.Error())
	}
	// 解包区是 0700，复制过来也带着 0700：不归一的话切上去 nginx 进不去，
	// 线上直接 404。必须在换目录之前改好，不带病上线。
	if err := aiNormalizeTree(staging, site.RootPath); err != nil {
		_ = os.RemoveAll(staging)
		return fail("PERMISSION_FAILED", "整理新目录的权限失败，这次不发了："+err.Error())
	}
	files, bytes := aiDirStats(staging)

	// —— 写恢复记录，再动目录 ——
	backupName := aiRandDirName(aiRollbackSuffix)
	recPath := aiRecovery{
		DeploymentID: id, SiteID: rec.SiteID, Root: site.RootPath,
		StagingDir: staging, BackupDir: filepath.Join(parent, backupName),
		Phase: "prepared", CreatedAt: now(),
	}
	if err := aiWriteRecovery(recPath); err != nil {
		_ = os.RemoveAll(staging)
		return fail("INSUFFICIENT_DISK", "恢复记录写不进磁盘，为了安全这次不发布了："+err.Error())
	}

	aiDeploys.patch(id, func(r *AIDeployRecord) {
		r.Status = aiStSwitching
		r.Stage = "替换网站目录"
		r.BackupDir = backupName
		r.Files = files
		r.Bytes = bytes
	})

	// 旧目录改名 → 新目录改名
	if err := os.Rename(site.RootPath, recPath.BackupDir); err != nil {
		_ = os.RemoveAll(staging)
		return fail("INSUFFICIENT_DISK", "旧目录挪不动（可能被占用）："+err.Error())
	}
	recPath.Phase = "old_moved"
	_ = aiWriteRecovery(recPath)

	if err := os.Rename(staging, site.RootPath); err != nil {
		// 新目录放不进去：立刻把旧的换回来
		_ = os.Rename(recPath.BackupDir, site.RootPath)
		_ = os.RemoveAll(staging)
		return fail("INSUFFICIENT_DISK", "新目录就位失败，已经把旧站换回来了："+err.Error())
	}
	recPath.Phase = "new_moved"
	_ = aiWriteRecovery(recPath)
	// 属主已经在换目录之前整棵树对齐过了（见 aiNormalizeTree），这里不再
	// 单独改根目录——否则根是 root、子目录是 nginx，前后不一致。

	// —— 本机验证 ——
	aiDeploys.patch(id, func(r *AIDeployRecord) { r.Status = aiStVerifying; r.Stage = "打开看看能不能进" })
	verifyErr := aiVerifyHook(site, filepath.Join(site.RootPath, "index.html"))
	if verifyErr != nil {
		// 自动回滚：把新目录挪开，旧目录换回来，再验证一次
		badName := aiRandDirName(".sanyi-bad-")
		bad := filepath.Join(parent, badName)
		if rerr := os.Rename(site.RootPath, bad); rerr == nil {
			if rerr2 := os.Rename(recPath.BackupDir, site.RootPath); rerr2 == nil {
				after := aiVerifyHook(site, filepath.Join(site.RootPath, "index.html"))
				_ = os.RemoveAll(bad)
				aiClearRecovery()
				out, _ := aiDeploys.patch(id, func(r *AIDeployRecord) {
					r.Status = aiStFailed
					r.Error = "VERIFY_FAILED"
					r.Message = "换上去之后自己先打不开，已经退回上一版：" + verifyErr.Error()
					if after != nil {
						r.Message += "；退回后复验也没过：" + after.Error()
						r.RollbackStatus = "failed"
					} else {
						r.RollbackStatus = "done"
						r.RolledBack = true
					}
					r.Stage = ""
					r.FinishedAt = now()
				})
				return out
			}
		}
		aiDeploys.patch(id, func(r *AIDeployRecord) {
			r.Status = aiStFailed
			r.Error = "ROLLBACK_FAILED"
			r.RollbackStatus = "failed"
			r.Message = "换上去打不开，往回退也没退成，网站可能不对劲，赶紧人工看一眼 " + site.RootPath
			r.Stage = ""
			r.FinishedAt = now()
		})
		out2, _ := aiDeploys.get(id)
		return out2
	}

	// —— 成功：登记回滚版本，只留最近 3 份 ——
	// 这里必须数备份目录自己的文件数。数错了列表上就会写着“上一版 3 个文件”，
	// 实际点回去是 37 个——回滚时人会照着这个数字判断，不能糊弄。
	bfiles, bbytes := aiDirStats(filepath.Join(parent, backupName))
	aiRollbacks.add(aiRollbackEntry{
		ID: aiRandID(), SiteID: rec.SiteID, Dir: backupName,
		DeploymentID: id, Files: bfiles, Bytes: bbytes, CreatedAt: now(),
	})
	for _, drop := range aiRollbacks.prune(rec.SiteID, aiKeepRollbackVersions) {
		_ = os.RemoveAll(filepath.Join(parent, drop.Dir))
	}
	aiClearRecovery()
	aiChecks.patchStatus(rec.CheckID, "consumed")

	out, _ := aiDeploys.patch(id, func(r *AIDeployRecord) {
		r.Status = aiStSucceeded
		r.Stage = ""
		r.Verified = true
		r.RollbackStatus = "none"
		r.FinishedAt = now()
	})
	// 成功后预检临时目录可以清了，包已经落成正式文件
	if check.TempDir != "" {
		_ = os.RemoveAll(check.TempDir)
	}
	db.logOp("AI 助手", "AI 发布成功", fmt.Sprintf("站点 %s，%d 个文件，%s", site.Name, files, humanSize(bytes)))
	return out
}

// aiRecoverInterrupted 面板启动时把上次没做完的切换收尾。
func aiRecoverInterrupted() {
	data, err := os.ReadFile(aiRecoveryPath()) // #nosec G304 -- 固定路径
	if err != nil || len(data) == 0 {
		return
	}
	var rec aiRecovery
	if json.Unmarshal(data, &rec) != nil {
		aiClearRecovery()
		return
	}
	// 判断现场：正式目录在不在、备份在不在
	_, rootErr := os.Stat(rec.Root)
	_, backupErr := os.Stat(rec.BackupDir)
	_, stagingErr := os.Stat(rec.StagingDir)

	switch {
	case rootErr == nil && backupErr == nil:
		// 已经是最终形态（新旧都在），只剩收尾
		aiDeploys.patch(rec.DeploymentID, func(r *AIDeployRecord) {
			r.Status = aiStFailed
			r.Error = "INTERRUPTED"
			r.Message = "面板在发布过程中重启，已按恢复记录收尾；旧版本留在 " + filepath.Base(rec.BackupDir)
			r.RollbackStatus = "done"
			r.FinishedAt = now()
		})
	case rootErr != nil && backupErr != nil:
		// 正式目录和备份都没了，帮不上忙，只能喊人
		aiDeploys.patch(rec.DeploymentID, func(r *AIDeployRecord) {
			r.Status = aiStFailed
			r.Error = "ROLLBACK_FAILED"
			r.Message = "面板重启后发现网站目录和备份都不在了，必须人工检查：" + rec.Root
			r.RollbackStatus = "failed"
			r.FinishedAt = now()
		})
		db.logOp("AI 助手", "发布中途断了且备份也没了", rec.Root)
	case rootErr != nil && backupErr == nil:
		// 旧站已挪走、新站没就位：把旧的换回来
		if err := os.Rename(rec.BackupDir, rec.Root); err == nil {
			aiDeploys.patch(rec.DeploymentID, func(r *AIDeployRecord) {
				r.Status = aiStFailed
				r.Error = "INTERRUPTED"
				r.Message = "面板在换文件的中途重启了，已经自动把上一版换回来"
				r.RollbackStatus = "done"
				r.RolledBack = true
				r.FinishedAt = now()
			})
		} else {
			aiDeploys.patch(rec.DeploymentID, func(r *AIDeployRecord) {
				r.Status = aiStFailed
				r.Error = "ROLLBACK_FAILED"
				r.Message = "面板重启后自动恢复失败，请人工检查 " + rec.Root
				r.RollbackStatus = "failed"
				r.FinishedAt = now()
			})
		}
	}
	if stagingErr == nil {
		_ = os.RemoveAll(rec.StagingDir)
	}
	aiClearRecovery()
}

// aiExpireWaitingDeployments 把放太久没确认的发布单标成过期。
func aiExpireWaitingDeployments() int {
	list := aiDeploys.snapshot()
	n := 0
	deadline := time.Now().Add(-aiWaitingConfirmTTL)
	for _, r := range list {
		if r.Status != aiStWaitingConfirm {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02 15:04:05", r.CreatedAt, time.Local)
		if err != nil || t.After(deadline) {
			continue
		}
		aiDeploys.patch(r.ID, func(x *AIDeployRecord) {
			x.Status = aiStExpired
			x.Message = "放太久没人确认，已经作废，需要重新申请"
			x.FinishedAt = now()
		})
		aiChecks.release(r.CheckID, r.ID)
		n++
	}
	return n
}
