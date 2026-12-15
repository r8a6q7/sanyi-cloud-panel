// AI 整站部署：部署记录、状态机、备份切换、本机验证、回滚。
//
// 这一段是真正动网站目录的地方，所以每一步都先写清楚“失败了怎么退回去”。
// 流程固定为：
//
//	校验 → 取单站锁 → 再校验 → 从原包重新解包 → 复制到同盘临时区
//	→ 写恢复记录 → 换目录 → 本机验证 → 成功（或自动回滚）
//
// 三条硬规矩：
//  1. 在拿到单站锁之后才算数，之前查过的全部作废重查；
//  2. 发布用的文件从 zip 重新解出来，不信任预检目录；
//  3. 换目录之前必须先把恢复记录落盘，进程被杀也能收尾。
package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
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

// ---------- 记录存储 ----------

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

// ---------- 回滚版本登记 ----------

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

// ---------- 恢复记录 ----------
//
// 换目录之前先落盘。进程被杀、断电，重启后按这条记录收尾，
// 不允许留下“新旧各一半”的网站。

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

// ---------- 细节工具 ----------

// aiSiteParent 站点目录的父目录。临时区必须跟它在同一个文件系统上。
func aiSiteParent(site Site) string { return filepath.Dir(site.RootPath) }

func aiRandDirName(prefix string) string { return prefix + randHex(8) }

// aiCopyTree 把 src 整个复制到 dst（dst 必须不存在），保留权限位。
func aiCopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		if !info.Mode().IsRegular() {
			// 站点里原有的软链接不复制：发布后的站点只该有普通文件
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		// 遍历的是站点目录自己，且上面刚跳过软链接，树里不会指到别处去。
		in, oerr := os.Open(p) // #nosec G304,G122 -- 路径来自站点自身的遍历，软链接已跳过
		if oerr != nil {
			return oerr
		}
		out, cerr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()) // #nosec G304 -- 目标在同盘临时区
		if cerr != nil {
			_ = in.Close()
			return cerr
		}
		_, cpErr := io.Copy(out, in)
		clErr := out.Close()
		_ = in.Close()
		if cpErr != nil {
			return cpErr
		}
		if clErr != nil {
			return clErr
		}
		inheritOwner(target)
		return nil
	})
}

// aiPurgeSiteArtifacts 站点被删掉时，把 AI 发布留下的东西一起收走：
// 回滚备份目录（.sanyi-rb-*）和它们的记录。
// 不清的后果很实在：站点父目录里堆着一串看不见的备份目录，磁盘只涨不降，
// 用户在面板上也找不到任何入口去删它们。
func aiPurgeSiteArtifacts(site Site) int {
	if site.RootPath == "" {
		return 0
	}
	parent := aiSiteParent(site)
	dropped := aiRollbacks.dropSite(site.ID)
	for _, e := range dropped {
		if strings.TrimSpace(e.Dir) == "" {
			continue
		}
		_ = os.RemoveAll(parent2(parent, e.Dir))
	}
	return len(dropped)
}

// aiNormalizeTree 把整棵树的权限和属主改成「网站目录该有的样子」：
// 目录 0755、文件 0644（原来带执行位的保留 0755），属主跟着参照目录走。
//
// 为什么非要有这一步：新树是从解包目录复制过来的，而解包目录是 0700
// （临时区必须隔离，否则别的站、别的用户能顺着它翻文件）。复制时把 0700
// 带到了站点根目录上，root 看着能读，可 nginx 是另一个用户，进目录就被
// 拦住了 —— 真机上线那一刻的表现就是「换上去打不开」，本机验证报 404。
//
// 本机测不出来：本机 nginx 面板是同一个用户，0700 照样进得去。
// 所以这里不靠模式推断，直接把权限归一，谁都别猜。
func aiNormalizeTree(root, ref string) error {
	// 属主参照：优先照老站点目录来，老站不在（第一次发布、空站）就照父目录。
	uid, gid := -1, -1
	for _, cand := range []string{ref, filepath.Dir(ref)} {
		fi, err := os.Stat(cand)
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
			break
		}
	}
	// 非 root 跑面板时改不了属主，也不该改：此时面板和 nginx 通常是同一个用户。
	canChown := uid >= 0 && os.Geteuid() == 0

	var firstErr error
	keep := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			keep(err)
			return nil
		}
		// 这里遍历的是我们自己刚在临时区建出来的新树（还没上线），
		// WalkDir 不跟软链接，树里也没有链接——不存在借链接跳到别处的问题。
		if canChown {
			keep(os.Lchown(p, uid, gid)) // #nosec G122 -- 新树是自己的，且不含软链接
		}
		mode := os.FileMode(0o644)
		if d.IsDir() {
			mode = 0o755
		} else if fi, ierr := d.Info(); ierr == nil && fi.Mode().Perm()&0o111 != 0 {
			mode = 0o755
		}
		keep(os.Chmod(p, mode)) // #nosec G122 -- 同上：改的是自己刚建出来的新树
		return nil
	})
	return firstErr
}

func aiDirStats(root string) (int, int64) {
	var files int
	var bytes int64
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			files++
			bytes += info.Size()
		}
		return nil
	})
	return files, bytes
}

// ---------- 本机验证 ----------

// aiVerifyHook 测试里可以替换。默认真的去连本机 nginx。
var aiVerifyHook = aiVerifySiteLocal

// aiVerifySiteLocal 只访问本机，不解析域名、不跟跳转。
// HTTPS 站必须带正确 SNI，否则 nginx 会回落到默认站，把正常发布判成失败。
func aiVerifySiteLocal(site Site, indexPath string) error {
	want, err := aiSHA256File(indexPath)
	if err != nil {
		return fmt.Errorf("读不了新首页：%v", err)
	}
	port := sitePortOf(site)
	host := strings.TrimSpace(site.Domain)
	if host == "" {
		host = "localhost"
	}
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	addr := net.JoinHostPort("127.0.0.1", itoa(port))

	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // 不跟跳转
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				// 只做“本机页面是否换成功”的判定，证书是否有效是 SSL 那边的事，
				// 不该让部署因为证书过期而回滚。
				InsecureSkipVerify: true, // #nosec G402 -- 仅本机回环验证，不承载用户流量
				ServerName:         host,
			},
			DisableKeepAlives: true,
		},
	}
	get := func(path string) (*http.Response, []byte, error) {
		req, rerr := http.NewRequest(http.MethodGet, scheme+"://"+addr+path, nil)
		if rerr != nil {
			return nil, nil, rerr
		}
		req.Host = host
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Cache-Control", "no-cache")
		resp, derr := client.Do(req)
		if derr != nil {
			return nil, nil, derr
		}
		body, berr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if berr != nil {
			return nil, nil, berr
		}
		return resp, body, nil
	}

	resp, body, err := get("/index.html")
	if err != nil {
		return fmt.Errorf("换上去之后这个站打不开（%s 连不上）：%v", addr, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("打开这个站的首页返回 %d，不是正常页面", resp.StatusCode)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("打开首页看到的不是刚传上去那份（可能被缓存了，或者落到别的站去了）")
	}
	resp2, _, err := get("/")
	if err != nil {
		return fmt.Errorf("这个站的根地址打不开：%v", err)
	}
	if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
		return fmt.Errorf("从根地址打开这个站返回 %d，不是正常页面", resp2.StatusCode)
	}
	return nil
}

// ---------- 执行 ----------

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

// patchStatus 改预检记录状态。
func (s *aiCheckStore) patchStatus(id, status string) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	if !ok {
		return
	}
	c.Status = status
	s.items[id] = c
	s.saveLocked()
}

// consume 把预检占给某条部署单。占住之后别人拿同一份预检来提，一律拒绝。
func (s *aiCheckStore) consume(id, deploymentID string) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	if !ok {
		return
	}
	c.Status = "consumed"
	c.ConsumedBy = deploymentID
	s.items[id] = c
	s.saveLocked()
}

// release 部署单被取消时把预检还回去，AI 不用重新传一遍包。
func (s *aiCheckStore) release(id, deploymentID string) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	if !ok || c.ConsumedBy != deploymentID {
		return
	}
	c.Status = "passed"
	c.ConsumedBy = ""
	s.items[id] = c
	s.saveLocked()
}

// ---------- 启动恢复 ----------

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
