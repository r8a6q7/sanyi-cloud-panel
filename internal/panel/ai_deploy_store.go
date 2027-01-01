package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	aiStWaitingConfirm = "waiting_confirm"
	aiStQueued         = "queued"
	aiStBackingUp      = "backing_up"
	aiStSwitching      = "switching"
	aiStVerifying      = "verifying"
	aiStSucceeded      = "succeeded"
	aiStFailed         = "failed"
	aiStRejected       = "rejected"
	aiStExpired        = "expired"
	aiStCancelled      = "cancelled"

	aiKeepRollbackVersions = 3
	aiWaitingConfirmTTL    = 30 * time.Minute
	aiDeploySuffix         = ".sanyi-deploy-"
	aiRollbackSuffix       = ".sanyi-rb-"
)

// AIDeployRecord 一条部署记录。回滚也单独记一条，不改历史。
type AIDeployRecord struct {
	ID        string `json:"id"`
	SiteID    int    `json:"site_id"`
	TokenID   int    `json:"token_id"`
	CheckID   string `json:"check_id"`
	RequestID string `json:"request_id"`
	Kind      string `json:"kind"` // deploy / rollback

	PackageSHA256  string `json:"package_sha256"`
	ManifestSHA256 string `json:"manifest_sha256"`
	BaseTreeHash   string `json:"base_tree_hash"`
	RulesVersion   int    `json:"rules_version"`

	Status  string `json:"status"`
	Stage   string `json:"stage"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`

	ConfirmedBy string `json:"confirmed_by,omitempty"`
	ConfirmedAt string `json:"confirmed_at,omitempty"`

	// RollbackStatus: none / done / failed
	RollbackStatus string `json:"rollback_status,omitempty"`
	// BackupDir 是这一次切换保留下来的上一版目录名（相对站点父目录）
	BackupDir string `json:"backup_dir,omitempty"`
	// PrevDeploymentID 这次部署之前的线上部署编号（回滚时用来判断是否过期）
	PrevDeploymentID string `json:"prev_deployment_id,omitempty"`

	// 回滚专用
	BackupID    string `json:"backup_id,omitempty"`
	RestoreFrom string `json:"restore_from,omitempty"`
	ExpectedCur string `json:"expected_current,omitempty"`

	Verified   bool             `json:"verified"`
	RolledBack bool             `json:"rolled_back"`
	Files      int              `json:"files"`
	Bytes      int64            `json:"bytes"`
	Changes    *AIDeployChanges `json:"changes,omitempty"`
	CreatedAt  string           `json:"created_at"`
	UpdatedAt  string           `json:"updated_at"`
	FinishedAt string           `json:"finished_at,omitempty"`
}

func (r AIDeployRecord) terminal() bool {
	switch r.Status {
	case aiStSucceeded, aiStFailed, aiStRejected, aiStExpired, aiStCancelled:
		return true
	}
	return false
}

type aiDeployStore struct {
	mu    sync.Mutex
	items map[string]AIDeployRecord
	order []string
	ready bool
	path  string
}

var aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}

func aiDeploysPath() string { return filepath.Join(aiDeployRoot(), "deployments.json") }

func (s *aiDeployStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
}

func (s *aiDeployStore) loadLocked() {
	if s.ready {
		return
	}
	s.ready = true
	s.path = aiDeploysPath()
	data, err := os.ReadFile(s.path) // #nosec G304 -- 固定数据目录下的固定文件名
	if err != nil || len(data) == 0 {
		return
	}
	var list []AIDeployRecord
	if json.Unmarshal(data, &list) != nil {
		return
	}
	for _, it := range list {
		if _, ok := s.items[it.ID]; !ok {
			s.order = append(s.order, it.ID)
		}
		s.items[it.ID] = it
	}
}

func (s *aiDeployStore) saveLocked() {
	if s.path == "" {
		s.path = aiDeploysPath()
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return
	}
	list := make([]AIDeployRecord, 0, len(s.order))
	for _, id := range s.order {
		if it, ok := s.items[id]; ok {
			list = append(list, it)
		}
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func (s *aiDeployStore) put(r AIDeployRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	r.UpdatedAt = now()
	if _, ok := s.items[r.ID]; !ok {
		s.order = append(s.order, r.ID)
	}
	s.items[r.ID] = r
	s.saveLocked()
}

func (s *aiDeployStore) get(id string) (AIDeployRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	r, ok := s.items[id]
	return r, ok
}

func (s *aiDeployStore) patch(id string, fn func(*AIDeployRecord)) (AIDeployRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	r, ok := s.items[id]
	if !ok {
		return AIDeployRecord{}, false
	}
	fn(&r)
	r.UpdatedAt = now()
	s.items[id] = r
	s.saveLocked()
	return r, true
}

// activeForSite 找出这个站还没结束的部署（含等待确认）。
func (s *aiDeployStore) activeForSite(siteID int) (AIDeployRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for i := len(s.order) - 1; i >= 0; i-- {
		r, ok := s.items[s.order[i]]
		if ok && r.SiteID == siteID && !r.terminal() {
			return r, true
		}
	}
	return AIDeployRecord{}, false
}

// latestSucceeded 这个站最近一次成功的部署。
func (s *aiDeployStore) latestSucceeded(siteID int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for i := len(s.order) - 1; i >= 0; i-- {
		r, ok := s.items[s.order[i]]
		if ok && r.SiteID == siteID && r.Status == aiStSucceeded {
			return r.ID
		}
	}
	return ""
}

func (s *aiDeployStore) listForSite(siteID int, limit int) []AIDeployRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	out := []AIDeployRecord{}
	for i := len(s.order) - 1; i >= 0 && len(out) < limit; i-- {
		if r, ok := s.items[s.order[i]]; ok && r.SiteID == siteID {
			out = append(out, r)
		}
	}
	return out
}

// byRequestKey 幂等查找：站点 + 令牌 + 请求编号。还要指纹一致才算同一次。
func (s *aiDeployStore) byRequestKey(siteID, tokenID int, requestID string) (AIDeployRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for _, id := range s.order {
		r, ok := s.items[id]
		if ok && r.SiteID == siteID && r.TokenID == tokenID && r.RequestID == requestID {
			return r, true
		}
	}
	return AIDeployRecord{}, false
}

// rulesVersionOf 记录里没存规则版本时，用预检记录的版本兜底。
func (r AIDeployRecord) rulesVersionOf() int {
	if r.RulesVersion > 0 {
		return r.RulesVersion
	}
	if c, ok := aiChecks.get(r.CheckID); ok {
		return c.RulesVersion
	}
	return 0
}

// snapshot 拷一份列表出来，遍历时不去碰那把锁。
func (s *aiDeployStore) snapshot() []AIDeployRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	out := make([]AIDeployRecord, 0, len(s.order))
	for _, id := range s.order {
		if r, ok := s.items[id]; ok {
			out = append(out, r)
		}
	}
	return out
}

// pruneDeployRecords 部署记录只留最近 200 条，老的自然滚掉。
// 记录是排查用的，不是账本；堆几千条会让界面和读写都变慢。
func (s *aiDeployStore) pruneDeployRecords(keep int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if len(s.order) <= keep {
		return
	}
	drop := s.order[:len(s.order)-keep]
	for _, id := range drop {
		delete(s.items, id)
	}
	s.order = append([]string{}, s.order[len(s.order)-keep:]...)
	s.saveLocked()
}
