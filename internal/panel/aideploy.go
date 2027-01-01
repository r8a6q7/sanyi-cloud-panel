// AI 整站部署：权限、规则接口、预检接口。
//
// 规矩见 docs/AI部署接口约定-v1.md。这个文件只做第一段：
//  1. 读规则 GET  /api/sites/{id}/ai/rules
//  2. 上传预检 POST /api/sites/{id}/ai/checks
//
// 预检只把包放进隔离区，绝不碰网站目录。发布、确认、回滚是下一段的事，
// 这里连开关都还没放出来，先把“收什么、不收什么”做扎实。
package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	aiContractVersion = 1
	// aiCheckerVersion 检查器版本。口径一变就加一，旧报告自动失效，
	// 不能让升级前“宽松通过”的报告在升级后继续发布。
	aiCheckerVersion = 2

	aiMaxPackageBytes  = 20 << 20  // 压缩包 20MB
	aiMaxUnpackedBytes = 100 << 20 // 解压后 100MB
	aiMaxFiles         = 300
	aiMaxFileBytes     = 10 << 20
	aiMaxDepth         = 8
	aiMaxPathBytes     = 240
	aiCheckTTL         = 15 * time.Minute

	aiSiteTempQuota   = 300 << 20 // 单站临时区
	aiGlobalTempQuota = 2 << 30   // 全局临时区
	aiTempKeepAborted = 30 * time.Minute
)

var (
	aiDeployRulesRe   = regexp.MustCompile(`^/api/sites/\d+/ai/rules$`)
	aiDeployChecksRe  = regexp.MustCompile(`^/api/sites/\d+/ai/checks$`)
	aiDeployCreateRe  = regexp.MustCompile(`^/api/sites/\d+/ai/deployments$`)
	aiDeployDetailRe  = regexp.MustCompile(`^/api/sites/\d+/ai/deployments/[A-Za-z0-9_-]{6,64}$`)
	aiDeployCheckPath = regexp.MustCompile(`^/api/sites/\d+/ai/checks$`)
	// aiDeployAnyPath 站点下所有 AI 部署接口，用来整段绕开全局写锁。
	aiDeployAnyPath = regexp.MustCompile(`^/api/sites/\d+/ai/`)
)

// aiDeployPathAllowed 是 site.deploy 令牌唯一能走的口子。
// 路由存在与否不影响判断：没注册的路径照样到这里被拒。
func aiDeployPathAllowed(method, path string) bool {
	switch {
	case method == http.MethodGet && aiDeployRulesRe.MatchString(path):
		return true
	case method == http.MethodPost && aiDeployChecksRe.MatchString(path):
		return true
	case method == http.MethodPost && aiDeployCreateRe.MatchString(path):
		return true
	case method == http.MethodGet && aiDeployDetailRe.MatchString(path):
		return true
	case method == http.MethodGet && aiDeployCreateRe.MatchString(path):
		return true // 列表：令牌只看得到自己站的那几条
	}
	return false
}

// ---------- 站点开关 ----------

// AIDeploySetting 是站点上的 AI 部署开关。默认关闭、默认只检查。
type AIDeploySetting struct {
	SiteID       int    `json:"site_id"`
	Enabled      bool   `json:"enabled"`
	Mode         string `json:"mode"`
	RulesVersion int    `json:"rules_version"`
	UpdatedAt    string `json:"updated_at,omitempty"`
}

const (
	aiModeInspect = "inspect_only"
	aiModeConfirm = "confirm"
	aiModeAuto    = "auto"
)

func aiModeValid(m string) bool {
	return m == aiModeInspect || m == aiModeConfirm || m == aiModeAuto
}

// aiSettingFor 返回站点设置；没有记录就是关闭 + 只检查。
func aiSettingFor(siteID int) AIDeploySetting {
	for i := range db.AIDeploy {
		if db.AIDeploy[i].SiteID == siteID {
			s := db.AIDeploy[i]
			if !aiModeValid(s.Mode) {
				s.Mode = aiModeInspect
			}
			return s
		}
	}
	return AIDeploySetting{SiteID: siteID, Enabled: false, Mode: aiModeInspect, RulesVersion: 1}
}

// ---------- 预检记录：单独落盘 ----------
//
// 为什么不塞进 store.json：
// storeGuard 给写请求整段加全局写锁，预检要读 20MB、解 100MB，占着锁全站转圈。
// 而豁免全局锁以后，再往 db 里写就会跟别的请求抢内存。所以预检记录单独一个
// 文件、单独一把锁，谁也不碍谁。

type AIDeployIssue struct {
	Error  string `json:"error"`
	Path   string `json:"path,omitempty"`
	Actual string `json:"actual,omitempty"`
	Limit  string `json:"limit,omitempty"`
	Msg    string `json:"msg"`
	Action string `json:"action,omitempty"`
}

type AIDeployChangeItem struct {
	Path   string `json:"path"`
	Change string `json:"change"` // added / modified / deleted
	Size   int64  `json:"size"`
}

type AIDeployChanges struct {
	Added     int                  `json:"added"`
	Modified  int                  `json:"modified"`
	Deleted   int                  `json:"deleted"`
	Items     []AIDeployChangeItem `json:"items"`
	Truncated bool                 `json:"truncated"`
}

type AIDeployCheck struct {
	ID             string           `json:"id"`
	SiteID         int              `json:"site_id"`
	TokenID        int              `json:"token_id"`
	Status         string           `json:"status"`      // passed / failed / expired / consumed
	ConsumedBy     string           `json:"consumed_by"` // 被哪条部署单占用了
	PackageSHA256  string           `json:"package_sha256"`
	ManifestSHA256 string           `json:"manifest_sha256"`
	BaseTreeHash   string           `json:"base_tree_hash"`
	BaseHashMode   string           `json:"base_hash_mode"` // content / meta
	RulesVersion   int              `json:"rules_version"`
	CheckerVersion int              `json:"checker_version"`
	Files          int              `json:"files"`
	UnpackedBytes  int64            `json:"unpacked_bytes"`
	PackageBytes   int64            `json:"package_bytes"`
	Passed         bool             `json:"passed"`
	ViolationTotal int              `json:"violation_total"`
	Violations     []AIDeployIssue  `json:"violations"`
	Warnings       []AIDeployIssue  `json:"warnings"`
	Changes        *AIDeployChanges `json:"changes,omitempty"`
	TempDir        string           `json:"-"`
	// Entrypoint 记录包根入口，快速核对用
	Entrypoint string `json:"entrypoint,omitempty"`
	CreatedAt  string `json:"created_at"`
	ExpiresAt  string `json:"expires_at"`
}

type aiCheckStore struct {
	mu    sync.Mutex
	items map[string]AIDeployCheck
	path  string
	ready bool
}

var aiChecks = &aiCheckStore{items: map[string]AIDeployCheck{}}

func aiChecksPath() string { return filepath.Join(aiDeployRoot(), "checks.json") }

func (s *aiCheckStore) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return
	}
	s.ready = true
	s.path = aiChecksPath()
	data, err := os.ReadFile(s.path) // #nosec G304 -- 固定数据目录下的固定文件名
	if err != nil || len(data) == 0 {
		return
	}
	var items []AIDeployCheck
	if json.Unmarshal(data, &items) != nil {
		return
	}
	for _, it := range items {
		s.items[it.ID] = it
	}
}

func (s *aiCheckStore) saveLocked() {
	if s.path == "" {
		s.path = aiChecksPath()
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return
	}
	list := make([]AIDeployCheck, 0, len(s.items))
	for _, v := range s.items {
		list = append(list, v)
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

func (s *aiCheckStore) put(c AIDeployCheck) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[c.ID] = c
	s.saveLocked()
}

func (s *aiCheckStore) get(id string) (AIDeployCheck, bool) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	return c, ok
}

// expireStale 把过期记录标成 expired，返回可以删的临时目录。
func (s *aiCheckStore) expireStale(nowT time.Time) []AIDeployCheck {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	var dead []AIDeployCheck
	for id, c := range s.items {
		if c.Status != "passed" && c.Status != "failed" {
			continue
		}
		exp, err := time.ParseInLocation("2006-01-02 15:04:05", c.ExpiresAt, time.Local)
		if err == nil && nowT.After(exp) {
			c.Status = "expired"
			s.items[id] = c
			changed = true
			dead = append(dead, c)
		}
	}
	if changed {
		s.saveLocked()
	}
	return dead
}

// pruneOlderThan 删掉过老的预检记录，返回被删的（好让调用方清目录）。
// 临时记录不是账本，留一天够排障了，不能无限长。
func (s *aiCheckStore) pruneOlderThan(d time.Duration) []AIDeployCheck {
	s.load()
	cut := time.Now().Add(-d)
	s.mu.Lock()
	defer s.mu.Unlock()
	var dead []AIDeployCheck
	for id, c := range s.items {
		t, err := time.ParseInLocation("2006-01-02 15:04:05", c.CreatedAt, time.Local)
		if err == nil && t.Before(cut) {
			dead = append(dead, c)
			delete(s.items, id)
		}
	}
	if len(dead) > 0 {
		s.saveLocked()
	}
	return dead
}

// ---------- 单站操作锁 ----------
//
// 部署切换时，删站、改站、文件管理这些操作必须让路。
// 只锁“动文件的那段时间”，不覆盖上传预检和等待确认。

var aiSiteLocks sync.Map // int -> chan struct{}（容量 1）

func aiSiteSem(siteID int) chan struct{} {
	v, ok := aiSiteLocks.Load(siteID)
	if ok {
		return v.(chan struct{})
	}
	ch := make(chan struct{}, 1)
	actual, _ := aiSiteLocks.LoadOrStore(siteID, ch)
	return actual.(chan struct{})
}

// aiSiteTryLock 尝试占住站点，占不到立刻返回 false，不排队死等。
func aiSiteTryLock(siteID int) bool {
	select {
	case aiSiteSem(siteID) <- struct{}{}:
		return true
	default:
		return false
	}
}

func aiSiteUnlock(siteID int) {
	select {
	case <-aiSiteSem(siteID):
	default:
	}
}

// ---------- 站点资格 ----------

// aiDeploySite 判断站点能不能接 AI 部署。不能就给出固定编号和一句人话。
func aiDeploySite(id int) (Site, string, string) {
	var site Site
	found := false
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			site = db.Sites[i]
			found = true
			break
		}
	}
	if !found {
		return Site{}, "SITE_CHANGED", "站点不存在，可能已经被删了"
	}
	if site.Status == 0 {
		return site, "SITE_CHANGED", "站点已停用，先在面板里启用"
	}
	if site.PHPEnabled != 0 {
		return site, "SITE_NOT_STATIC", "这个站开了 PHP（要跑后台程序），AI 发布第一版只收不用后台的纯网页"
	}
	if site.DocRoot != "" && filepath.Clean(site.DocRoot) != filepath.Clean(site.RootPath) {
		return site, "SITE_NOT_STATIC", "这站的首页文件藏在下一层文件夹里（ThinkPHP 这类框架都这么放），第一版接不了"
	}
	if strings.TrimSpace(site.RootPath) == "" || !underWebRoot(site.RootPath) {
		return site, "SITE_CHANGED", "站点目录不在面板网站根目录内，拒绝操作"
	}
	rel, err := siteRel(site.RootPath)
	if err != nil || rel == "." {
		return site, "SITE_CHANGED", "站点目录层级不对，不能把整个网站根当站点发布"
	}
	if st, err := os.Stat(site.RootPath); err != nil || !st.IsDir() {
		return site, "SITE_CHANGED", "站点目录不在了"
	}
	return site, "", ""
}

// aiRequireTokenSite 确认请求身份属于这个站。返回 nil 表示放行。
func aiRequireTokenSite(r *http.Request, siteID int) *AIDeployIssue {
	tok := currentAPIToken(r)
	if tok == nil {
		// 客户账号只读：网页是管理员和站点管理员维护的，客户不能自己推内容。
		if isClient(r) {
			return &AIDeployIssue{Error: "CLIENT_READONLY",
				Msg:    "客户账号只能看，不能往网站上传或发布内容",
				Action: "要改网页，联系给你服务的人"}
		}
		// 登录进来的人：按面板原来的归属规则来。
		// 管理员随便；站点管理员只能碰自己名下的站，不然谁都能往别人的站上推网页。
		var st *Site
		for i := range db.Sites {
			if db.Sites[i].ID == siteID {
				st = &db.Sites[i]
				break
			}
		}
		if st == nil {
			return &AIDeployIssue{Error: "SITE_CHANGED", Msg: "站点不存在，可能已经被删了"}
		}
		if !canTouchSite(r, st) {
			return &AIDeployIssue{
				Error:  "SITE_FORBIDDEN",
				Msg:    "这个站不归你管，不能往这儿发网页",
				Action: "在自己名下的站上发，或者找管理员把这个站分给你",
			}
		}
		return nil
	}
	if tok.SiteID == 0 {
		return &AIDeployIssue{
			Error: "SITE_CHANGED", Msg: "这串令牌没绑站，不能用来发网页",
			Action: "让管理员给这个站单独建一串带 site.deploy 的令牌",
		}
	}
	if tok.SiteID != siteID {
		// 不透露另一个站的任何信息
		return &AIDeployIssue{
			Error: "SITE_CHANGED", Msg: "这串令牌不属于这个站点",
			Action: "用绑定本站的令牌，或者让管理员重新建",
		}
	}
	return nil
}

// ---------- 目录与配额 ----------

func aiDeployRoot() string { return filepath.Join(DataDir, "ai-deploy") }

func aiTempRoot() string { return filepath.Join(aiDeployRoot(), "tmp") }

// aiNewCheckDir 建一个 0700 的随机隔离目录。
func aiNewCheckDir() (string, error) {
	base := aiTempRoot()
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, "chk-")
	if err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o700)
}

// aiTempUsage 统计临时区占用。目录不多，直接遍历。
func aiTempUsage() int64 {
	var total int64
	_ = filepath.Walk(aiTempRoot(), func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi == nil || fi.IsDir() {
			return nil
		}
		total += fi.Size()
		return nil
	})
	return total
}

// aiSiteTempUsage 按预检记录累加这个站还占着的空间。
func aiSiteTempUsage(siteID int) int64 {
	aiChecks.load()
	aiChecks.mu.Lock()
	defer aiChecks.mu.Unlock()
	var total int64
	for _, c := range aiChecks.items {
		if c.SiteID != siteID {
			continue
		}
		if c.Status != "passed" && c.Status != "failed" {
			continue
		}
		total += c.PackageBytes + c.UnpackedBytes
	}
	return total
}

// aiAbortStaleDirs 清掉超时没动静的隔离目录（上传中断、进程被杀留下的）。
func aiAbortStaleDirs() {
	entries, err := os.ReadDir(aiTempRoot())
	if err != nil {
		return
	}
	cut := time.Now().Add(-aiTempKeepAborted)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(aiTempRoot(), e.Name())
		if fi, err := e.Info(); err == nil && fi.ModTime().Before(cut) {
			_ = os.RemoveAll(p)
		}
	}
}

func aiRandID() string {
	// 用两段随机，够长且不可枚举；不复用 check_id 做目录名之外的用途
	return randHex(16)
}

// ---------- 规则接口 ----------

var aiAllowedExt = map[string]string{
	"html": "page", "htm": "page", "css": "text", "js": "text", "mjs": "text",
	"json": "text", "txt": "text", "xml": "text", "webmanifest": "text",
	"png": "image", "jpg": "image", "jpeg": "image", "gif": "image",
	"webp": "image", "avif": "image", "ico": "image", "svg": "image",
	"woff": "font", "woff2": "font", "ttf": "font", "otf": "font",
	// 视频（mp4/webm）故意不在名单里：一个片子十个人看就是 1G 流量，
	// 让 AI 把视频塞进站点，等于把流量账直接烧光。要视频就用 B 站嵌入。
	"mp3": "audio", "ogg": "audio", "wav": "audio",
	"pdf": "doc",
}

func aiAllowedExtList() []string {
	out := make([]string, 0, len(aiAllowedExt))
	for k := range aiAllowedExt {
		out = append(out, k)
	}
	return out
}

func apiAIRules(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// 全局锁只包住读台账；算文件树指纹放到锁外，别让大站卡住整个面板。
	storeMu.RLock()
	site, code, msg := aiDeploySite(id)
	set := aiSettingFor(id)
	storeMu.RUnlock()
	if code != "" {
		writeAIFail(w, http.StatusForbidden, code, msg, "", "先让管理员在面板里把这个站调整成纯静态站")
		return
	}
	if issue := aiRequireTokenSite(r, id); issue != nil {
		writeAIIssue(w, http.StatusForbidden, *issue)
		return
	}
	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiRulesPayload(site, set)})
}

// aiRulesPayload 规则接口和三亿控云的 MCP 工具共用这一份，
// 免得两边给的规矩不一样，AI 照着一边写、被另一边打回来。
func aiRulesPayload(site Site, set AIDeploySetting) map[string]any {
	baseHash, mode, _ := aiTreeHash(site.RootPath)
	canPublish := set.Enabled && set.Mode != aiModeInspect
	return map[string]any{
		"contract_version": aiContractVersion,
		"rules_version":    set.RulesVersion,
		"checker_version":  aiCheckerVersion,
		"site": map[string]any{
			"id": site.ID, "name": site.Name, "domain": site.Domain,
		},
		"mode":               set.Mode,
		"enabled":            set.Enabled,
		"base_tree_hash":     baseHash,
		"base_hash_mode":     mode,
		"allowed_extensions": aiAllowedExtList(),
		"package": map[string]any{
			"format":             "zip",
			"max_bytes":          aiMaxPackageBytes,
			"max_unpacked_bytes": aiMaxUnpackedBytes,
			"max_files":          aiMaxFiles,
			"max_file_bytes":     aiMaxFileBytes,
			"max_depth":          aiMaxDepth,
			"max_path_bytes":     aiMaxPathBytes,
			"check_ttl_seconds":  int(aiCheckTTL.Seconds()),
		},
		"upload_limits": uploadLimitsPayload(),
		"required":      []string{"index.html（必须在包根，不能套一层外层目录）"},
		"denied": []string{
			"PHP/PHAR/CGI/程序/脚本；文本里出现 <?php 或 <?= 一律拒绝",
			"软链接、硬链接、设备文件、socket",
			"点开头的文件和目录（.git、.env、.htaccess、.user.ini 等）",
			"node_modules、.svn、__MACOSX",
		},
		"endpoints": map[string]any{
			"rules":  fmt.Sprintf("/api/sites/%d/ai/rules", site.ID),
			"checks": fmt.Sprintf("/api/sites/%d/ai/checks", site.ID),
			// 申请发布、查进度、看能退回哪几版，都在这儿写清楚。
			// 只列 AI 令牌真能调的；confirm 和 settings 得人在面板里点，
			// 写上来会让人以为 AI 自己就能确认，白折腾。
			"deployments": fmt.Sprintf("/api/sites/%d/ai/deployments", site.ID),
			"deployment":  fmt.Sprintf("/api/sites/%d/ai/deployments/{deployment_id}", site.ID),
			"rollbacks":   fmt.Sprintf("/api/sites/%d/ai/rollbacks", site.ID),
			"human_only":  "确认发布、取消等着的单、改开关，都只有人能点，令牌调一律 403",
		},
		"mcp_tools":          []string{"ai_site_rules", "ai_check_package", "ai_publish", "ai_deploy_status", "ai_versions"},
		"current_deployment": aiDeploys.latestSucceeded(site.ID),
		"can_publish":        canPublish,
		"note":               "规则接口只省返工，不代表包一定能过；发布前服务端会重新强制检查",
	}
}

// ---------- 预检接口 ----------

// aiBeginCheckTemp 收包之前先把临时区算一遍账：清掉过期的、看看还剩多少地方。
// 收完包再说“放不下”是最气人的，所以两边入口（网页上传、MCP 传包）都先过这里。
func aiBeginCheckTemp(siteID int) *AIDeployIssue {
	aiAbortStaleDirs()
	for _, c := range aiChecks.expireStale(time.Now()) {
		if c.TempDir != "" {
			_ = os.RemoveAll(c.TempDir)
		}
	}
	if used := aiTempUsage(); used > aiGlobalTempQuota {
		return &AIDeployIssue{Error: "TEMP_STORAGE_FULL",
			Msg: "预检临时区已经用满（" + humanSize(used) + "）", Limit: humanSize(aiGlobalTempQuota),
			Action: "等旧的预检过期，或者让管理员清理一下"}
	}
	// 单站也要有上限：一个站不能把整个临时区吃光，把别的站饿死
	if used := aiSiteTempUsage(siteID); used > aiSiteTempQuota {
		return &AIDeployIssue{Error: "TEMP_STORAGE_FULL",
			Msg: "这个站的预检临时区已经用满（" + humanSize(used) + "）", Limit: humanSize(aiSiteTempQuota),
			Action: "等这个站旧的预检过期，或者让管理员清理一下"}
	}
	return nil
}

func apiAICheck(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	// 先短锁校验站点和开关
	storeMu.RLock()
	site, code, msg := aiDeploySite(id)
	set := aiSettingFor(id)
	storeMu.RUnlock()
	if code != "" {
		writeAIFail(w, http.StatusForbidden, code, msg, "", "先让管理员在面板里把这个站调整成纯静态站")
		return
	}
	if issue := aiRequireTokenSite(r, id); issue != nil {
		writeAIIssue(w, http.StatusForbidden, *issue)
		return
	}
	if !set.Enabled {
		writeAIFail(w, http.StatusForbidden, "MODE_NOT_ALLOWED",
			"这个站还没开 AI 发布", "", "让管理员在网站的「AI 发布」里把开关打开，再传包")
		return
	}

	tok := currentAPIToken(r)
	tokenID := 0
	if tok != nil {
		tokenID = tok.ID
	}

	// 临时区配额：先算账，再收包，别收了才说满
	if issue := aiBeginCheckTemp(id); issue != nil {
		writeAIIssue(w, http.StatusInsufficientStorage, *issue)
		return
	}

	// 20MB 上限 + 1MB 余量给 multipart 头部；超了直接断，不往盘里写。
	r.Body = http.MaxBytesReader(w, r.Body, aiMaxPackageBytes+1<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		writeAIFail(w, http.StatusBadRequest, "PACKAGE_INVALID",
			"不是 multipart 上传", "", "用 multipart/form-data，文件字段名固定为 file")
		return
	}
	dir, err := aiNewCheckDir()
	if err != nil {
		writeAIFail(w, http.StatusInternalServerError, "INSUFFICIENT_DISK",
			"建不了临时目录："+err.Error(), "", "检查数据目录权限和磁盘空间")
		return
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()

	pkgPath := filepath.Join(dir, "package.zip")
	pkgBytes, pkgSHA, perr := aiReceivePackage(mr, pkgPath)
	if perr != nil {
		var issue AIDeployIssue
		switch {
		case errors.Is(perr, errAIPackageTooLarge):
			issue = AIDeployIssue{Error: "PACKAGE_TOO_LARGE", Actual: humanSize(pkgBytes),
				Limit: humanSize(aiMaxPackageBytes), Msg: "网站文件包太大了",
				Action: "压缩到 20MB 以内再传；图片视频先压一压"}
		case errors.Is(perr, errAINoFile):
			issue = AIDeployIssue{Error: "PACKAGE_INVALID", Msg: "没收到文件",
				Action: "文件字段名固定为 file，只收 zip"}
		case strings.Contains(perr.Error(), "request body too large"):
			issue = AIDeployIssue{Error: "PACKAGE_TOO_LARGE", Limit: humanSize(aiMaxPackageBytes),
				Msg: "网站文件包太大了", Action: "压缩到 20MB 以内再传；图片视频先压一压"}
		default:
			issue = AIDeployIssue{Error: "PACKAGE_INVALID", Msg: "网站文件包没传完整：" + perr.Error(),
				Action: "重新打包再传一次"}
		}
		status := http.StatusBadRequest
		if issue.Error == "PACKAGE_TOO_LARGE" {
			status = http.StatusRequestEntityTooLarge
		}
		writeAIIssue(w, status, issue)
		return
	}

	rec, err := aiRunCheckOnFile(site, set, tokenID, pkgPath, dir, pkgBytes, pkgSHA)
	if err != nil {
		writeAIFail(w, http.StatusBadRequest, "PACKAGE_INVALID",
			"包读不了："+err.Error(), "", "确认是标准 zip，重新打包再传")
		return
	}
	ok = true

	writeJSON(w, map[string]any{"code": 0, "msg": "", "data": aiCheckView(rec, set)})
}

// aiRunCheckOnFile 对着一个已经落盘的 zip 做预检，记录落盘后返回。
//
// 抽出来是为了让 HTTP 上传和 MCP 传 base64 走同一套检查：包怎么进来的不一样，
// 查的规矩、留的证据、给出去的字段必须一模一样，否则两边口径迟早打架。
// 调用方负责把 pkgPath 所在目录收拾干净（失败时删掉）。
func aiRunCheckOnFile(site Site, set AIDeploySetting, tokenID int, pkgPath, dir string, pkgBytes int64, pkgSHA string) (AIDeployCheck, error) {
	baseHash, baseMode, _ := aiTreeHash(site.RootPath)
	res, err := aiScanPackage(pkgPath, dir, site.RootPath)
	if err != nil {
		return AIDeployCheck{}, err
	}

	nowT := time.Now()
	rec := AIDeployCheck{
		ID:             aiRandID(),
		SiteID:         site.ID,
		TokenID:        tokenID,
		Status:         "failed",
		PackageSHA256:  pkgSHA,
		ManifestSHA256: res.ManifestSHA256,
		BaseTreeHash:   baseHash,
		BaseHashMode:   baseMode,
		RulesVersion:   set.RulesVersion,
		CheckerVersion: aiCheckerVersion,
		Files:          res.Files,
		UnpackedBytes:  res.UnpackedBytes,
		PackageBytes:   pkgBytes,
		Passed:         len(res.Violations) == 0,
		ViolationTotal: res.ViolationTotal,
		Violations:     res.Violations,
		Warnings:       res.Warnings,
		Changes:        res.Changes,
		Entrypoint:     res.Entrypoint,
		TempDir:        dir,
		CreatedAt:      nowT.Format("2006-01-02 15:04:05"),
		ExpiresAt:      nowT.Add(aiCheckTTL).Format("2006-01-02 15:04:05"),
	}
	if rec.Passed {
		rec.Status = "passed"
	}
	aiChecks.put(rec)
	for _, old := range aiChecks.pruneOlderThan(24 * time.Hour) {
		if old.TempDir != "" {
			_ = os.RemoveAll(old.TempDir)
		}
	}
	return rec, nil
}

// aiCheckView 预检报告给外面看的样子。HTTP 接口和 MCP 工具共用这一份，
// 别一边多一个字段、一边少一个，让调用方猜。
func aiCheckView(rec AIDeployCheck, set AIDeploySetting) map[string]any {
	return map[string]any{
		"check_id":             rec.ID,
		"passed":               rec.Passed,
		"package_sha256":       rec.PackageSHA256,
		"rules_version":        rec.RulesVersion,
		"checker_version":      rec.CheckerVersion,
		"base_tree_hash":       rec.BaseTreeHash,
		"base_hash_mode":       rec.BaseHashMode,
		"file_manifest_sha256": rec.ManifestSHA256,
		"summary": map[string]any{
			"files":          rec.Files,
			"unpacked_bytes": rec.UnpackedBytes,
			"package_bytes":  rec.PackageBytes,
			"entrypoint":     rec.Entrypoint,
		},
		"violations":           rec.Violations,
		"violation_total":      rec.ViolationTotal,
		"violations_truncated": rec.ViolationTotal > len(rec.Violations),
		"warnings":             rec.Warnings,
		"changes":              rec.Changes,
		"expires_at":           rec.ExpiresAt,
		// 预检通过不等于能发布：只检查模式下永远是 false
		"deployable": rec.Passed && set.Enabled && set.Mode != aiModeInspect,
	}
}

var (
	errAIPackageTooLarge = errors.New("package too large")
	errAINoFile          = errors.New("no file field")
)

// aiReceivePackage 从 multipart 里取 file 字段，边写边算指纹，超限立即停。
func aiReceivePackage(mr *multipart.Reader, dst string) (int64, string, error) {
	return aiReceiveFromMultipart(mr, dst)
}

func writeAIIssue(w http.ResponseWriter, status int, issue AIDeployIssue) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": codeBizGeneral,
		"msg":  issue.Msg,
		"data": map[string]any{"error": issue.Error, "issue": issue},
	})
}

func writeAIFail(w http.ResponseWriter, status int, code, msg, actual, action string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": codeBizGeneral,
		"msg":  msg,
		"data": map[string]any{
			"error": code,
			"issue": AIDeployIssue{Error: code, Msg: msg, Actual: actual, Action: action},
		},
	})
}

// aiSHA256File 算文件指纹。
func aiSHA256File(p string) (string, error) {
	f, err := os.Open(p) // #nosec G304 -- 调用方给的是自己刚建的隔离目录里的文件
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---------- 单站锁的对外探测 ----------
//
// 文件操作、删站、改站、WordPress 部署这些入口都要问一句“这个站是不是
// 正在被 AI 部署占着”。这里只做瞬时探测，不排队等待：这些入口本身是在
// 全局写锁里跑的，真要等单站锁就会和部署那边的读锁互相等死。

// aiSiteIsBusy 这个站现在有没有被占着。
func aiSiteIsBusy(siteID int) bool {
	ch := aiSiteSem(siteID)
	select {
	case ch <- struct{}{}:
		<-ch
		return false
	default:
		return true
	}
}

// aiBusySiteOfPath 一个绝对路径落在哪个站里；那个站正忙就返回它的编号。
func aiBusySiteOfPath(p string) (int, bool) {
	if db == nil || p == "" {
		return 0, false
	}
	clean := filepath.Clean(p)
	for _, s := range db.Sites {
		if s.RootPath == "" {
			continue
		}
		root := filepath.Clean(s.RootPath)
		if clean == root || strings.HasPrefix(clean, root+string(filepath.Separator)) {
			if aiSiteIsBusy(s.ID) {
				return s.ID, true
			}
			return 0, false
		}
	}
	return 0, false
}

// aiRejectIfBusy 站点正忙就回一句人话并返回 true，调用方直接 return。
func aiRejectIfBusy(w http.ResponseWriter, siteID int) bool {
	if !aiSiteIsBusy(siteID) {
		return false
	}
	failJSON(w, "这个站正在发布中，等它跑完再动，不然两边会打架", codeConflict)
	return true
}

// aiRejectIfPathBusy 文件类入口用：路径所属站点正在发布就拒。
func aiRejectIfPathBusy(w http.ResponseWriter, path string) bool {
	if _, busy := aiBusySiteOfPath(path); busy {
		failJSON(w, "这个文件所在的站正在发布中，等它跑完再改，不然改动会丢", codeConflict)
		return true
	}
	return false
}
