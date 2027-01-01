package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

type aiRollbackEntry struct {
	ID           string `json:"id"`
	SiteID       int    `json:"site_id"`
	Dir          string `json:"dir"` // 相对站点父目录的目录名
	DeploymentID string `json:"deployment_id"`
	Files        int    `json:"files"`
	Bytes        int64  `json:"bytes"`
	CreatedAt    string `json:"created_at"`
}

type aiRollbackStore struct {
	mu    sync.Mutex
	items []aiRollbackEntry
	ready bool
}

var aiRollbacks = &aiRollbackStore{}

func aiRollbacksPath() string { return filepath.Join(aiDeployRoot(), "rollbacks.json") }

func (s *aiRollbackStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return
	}
	s.ready = true
	data, err := os.ReadFile(aiRollbacksPath()) // #nosec G304 -- 固定路径
	if err != nil {
		return
	}
	_ = json.Unmarshal(data, &s.items)
}

func (s *aiRollbackStore) saveLocked() {
	if err := os.MkdirAll(aiDeployRoot(), 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return
	}
	tmp := aiRollbacksPath() + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}
	_ = os.Rename(tmp, aiRollbacksPath())
}

func (s *aiRollbackStore) add(e aiRollbackEntry) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, e)
	s.saveLocked()
}

func (s *aiRollbackStore) list(siteID int) []aiRollbackEntry {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []aiRollbackEntry{}
	for _, e := range s.items {
		if e.SiteID == siteID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

func (s *aiRollbackStore) get(id string) (aiRollbackEntry, bool) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.items {
		if e.ID == id {
			return e, true
		}
	}
	return aiRollbackEntry{}, false
}

// dropSite 删掉某个站的全部回滚记录，返回被删的条目（目录由调用方删）。
// 删站时用：站点都没了，这些旧版备份再也没有入口可以点。
func (s *aiRollbackStore) dropSite(siteID int) []aiRollbackEntry {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	var drop []aiRollbackEntry
	keep := make([]aiRollbackEntry, 0, len(s.items))
	for _, e := range s.items {
		if e.SiteID == siteID {
			drop = append(drop, e)
			continue
		}
		keep = append(keep, e)
	}
	if len(drop) == 0 {
		return nil
	}
	s.items = keep
	s.saveLocked()
	return drop
}

// prune 只留最近 N 份，返回要删的目录。
func (s *aiRollbackStore) prune(siteID, keep int) []aiRollbackEntry {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]aiRollbackEntry, 0, len(s.items))
	for _, e := range s.items {
		if e.SiteID == siteID {
			all = append(all, e)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt > all[j].CreatedAt })
	if len(all) <= keep {
		return nil
	}
	drop := all[keep:]
	dropIDs := map[string]bool{}
	for _, d := range drop {
		dropIDs[d.ID] = true
	}
	kept := make([]aiRollbackEntry, 0, len(s.items))
	for _, e := range s.items {
		if !dropIDs[e.ID] {
			kept = append(kept, e)
		}
	}
	s.items = kept
	s.saveLocked()
	return drop
}

type aiRecovery struct {
	DeploymentID string `json:"deployment_id"`
	SiteID       int    `json:"site_id"`
	Root         string `json:"root"`
	StagingDir   string `json:"staging_dir"`
	BackupDir    string `json:"backup_dir"`
	Phase        string `json:"phase"` // prepared / old_moved / new_moved
	CreatedAt    string `json:"created_at"`
}

func aiRecoveryPath() string { return filepath.Join(aiDeployRoot(), "recovery.json") }

func aiWriteRecovery(r aiRecovery) error {
	if err := os.MkdirAll(aiDeployRoot(), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := aiRecoveryPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, aiRecoveryPath())
}

func aiClearRecovery() { _ = os.Remove(aiRecoveryPath()) }

// aiRunRollback 把某一版备份换回线上。
// 走和发布完全一样的换目录 + 验证 + 失败退回，不留第二条路。
func aiRunRollback(rec AIDeployRecord, site Site, srcDir string) AIDeployRecord {
	id := rec.ID
	fail := func(code, msg string) AIDeployRecord {
		out, _ := aiDeploys.patch(id, func(r *AIDeployRecord) {
			r.Status = aiStFailed
			r.Error = code
			r.Message = msg
			r.Stage = ""
			r.FinishedAt = now()
		})
		aiClearRecovery()
		return out
	}
	if why := beginHeavy(); why != "" {
		return fail("SITE_BUSY", why)
	}
	defer releaseHeavy()

	parent := aiSiteParent(site)
	staging := filepath.Join(parent, aiRandDirName(aiDeploySuffix))
	if err := aiCopyTree(srcDir, staging); err != nil {
		return fail("INSUFFICIENT_DISK", "复制备份失败："+err.Error())
	}
	// 备份目录可能是当年从 0700 的解包区换上去的，退回去同样要先归一权限，
	// 否则“退回旧版”退成了打不开。
	if err := aiNormalizeTree(staging, site.RootPath); err != nil {
		_ = os.RemoveAll(staging)
		return fail("PERMISSION_FAILED", "整理备份目录的权限失败，这次不退："+err.Error())
	}
	// 这次换上去的那一版有多少文件，记在本次部署记录上
	restoredFiles, restoredBytes := aiDirStats(staging)

	backupName := aiRandDirName(aiRollbackSuffix)
	rp := aiRecovery{
		DeploymentID: id, SiteID: rec.SiteID, Root: site.RootPath,
		StagingDir: staging, BackupDir: filepath.Join(parent, backupName),
		Phase: "prepared", CreatedAt: now(),
	}
	aiDeploys.patch(id, func(r *AIDeployRecord) {
		r.Status = aiStSwitching
		r.Stage = "换回旧版本"
		r.BackupDir = backupName
	})
	if err := aiWriteRecovery(rp); err != nil {
		_ = os.RemoveAll(staging)
		return fail("INSUFFICIENT_DISK", "恢复记录写不进去："+err.Error())
	}
	if err := os.Rename(site.RootPath, rp.BackupDir); err != nil {
		_ = os.RemoveAll(staging)
		return fail("INSUFFICIENT_DISK", "当前目录挪不动："+err.Error())
	}
	rp.Phase = "old_moved"
	_ = aiWriteRecovery(rp)
	if err := os.Rename(staging, site.RootPath); err != nil {
		_ = os.Rename(rp.BackupDir, site.RootPath)
		_ = os.RemoveAll(staging)
		return fail("INSUFFICIENT_DISK", "旧版本放不回去，已经保持原样："+err.Error())
	}
	rp.Phase = "new_moved"
	_ = aiWriteRecovery(rp)
	// 属主同样在换目录之前已整树对齐，这里不再单改根目录。

	aiDeploys.patch(id, func(r *AIDeployRecord) { r.Status = aiStVerifying; r.Stage = "打开看看能不能进" })
	if err := aiVerifyHook(site, filepath.Join(site.RootPath, "index.html")); err != nil {
		bad := filepath.Join(parent, aiRandDirName(".sanyi-bad-"))
		if rerr := os.Rename(site.RootPath, bad); rerr == nil {
			if rerr2 := os.Rename(rp.BackupDir, site.RootPath); rerr2 == nil {
				_ = os.RemoveAll(bad)
				aiClearRecovery()
				out, _ := aiDeploys.patch(id, func(r *AIDeployRecord) {
					r.Status = aiStFailed
					r.Error = "VERIFY_FAILED"
					r.Message = "换回来的版本打不开，已经退回刚才那一版：" + err.Error()
					r.RollbackStatus = "done"
					r.Stage = ""
					r.FinishedAt = now()
				})
				return out
			}
		}
		aiDeploys.patch(id, func(r *AIDeployRecord) {
			r.Status = aiStFailed
			r.Error = "ROLLBACK_FAILED"
			r.Message = "换回旧版失败，网站可能不完整，立刻人工检查 " + site.RootPath
			r.RollbackStatus = "failed"
			r.Stage = ""
			r.FinishedAt = now()
		})
		out2, _ := aiDeploys.get(id)
		return out2
	}

	// 刚才那一版也留一份，回滚本身也能再退回去。
	// 数字同样要数备份目录自己的，不能拿刚换上去那版的数字顶。
	bfiles, bbytes := aiDirStats(filepath.Join(parent, backupName))
	aiRollbacks.add(aiRollbackEntry{
		ID: aiRandID(), SiteID: rec.SiteID, Dir: backupName,
		DeploymentID: id, Files: bfiles, Bytes: bbytes, CreatedAt: now(),
	})
	for _, drop := range aiRollbacks.prune(rec.SiteID, aiKeepRollbackVersions) {
		_ = os.RemoveAll(filepath.Join(parent, drop.Dir))
	}
	aiClearRecovery()
	out, _ := aiDeploys.patch(id, func(r *AIDeployRecord) {
		r.Status = aiStSucceeded
		r.Stage = ""
		r.Verified = true
		r.RollbackStatus = "none"
		r.Files = restoredFiles
		r.Bytes = restoredBytes
		r.Message = "已经换回来了"
		r.FinishedAt = now()
	})
	db.logOp("AI 助手", "AI 换回旧版", "站点 "+site.Name+" 换回 "+rec.BackupID+" 那一版")
	return out
}
