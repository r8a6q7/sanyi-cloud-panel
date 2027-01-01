package panel

// 对外 API 的令牌体系。
//
// 边界是硬的：这些令牌能读，能干的写操作只有四项（建备份、签证书、续证书、出诊断包），
// 其余写接口（删站、删库、装软件、改防火墙、改用户、改设置）一律不走 API。
//
// 底线来自现实：人删错会犹豫，AI 删错不会，还会用很客气的语气回一句"已完成"。
// 所以高危操作必须有人在面板上点一下，API 不给这个口子。

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	apiTokenPrefix = "sanyi_"
	apiLevelRead   = "read"
	apiLevelWrite  = "write"
	// apiLevelDeploy 是「只能往一个站上传静态包」的专用令牌。
	// 它不等于 write：备份、证书、文件管理、诊断包一个都不给。
	apiLevelDeploy = "deploy"
	apiRatePerMin  = 120 // 每个令牌每分钟上限，防 AI 死循环把机器拖垮
)

// APIToken 库里只存 hash，明文只在创建那一刻回给用户一次。
type APIToken struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Hash   string `json:"hash"`
	Prefix string `json:"prefix"`
	Level  string `json:"level"`
	// SiteID 是二期加的「单站点级令牌」：0 = 全局令牌（能看全部站）；
	// 填了某个站点 id，这串令牌就只能看、只能操作那一个站，别的站名都不会露给它。
	// 典型场景：把一个站交给某个 AI 工具或客户，不想让它顺带摸到别的站。
	SiteID     int    `json:"site_id"`
	ExpiresAt  string `json:"expires_at,omitempty"` // 空 = 不过期；填 2026-12-31 表示当天还能用
	Status     int    `json:"status"`               // 1 启用 0 已吊销
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
	Calls      int    `json:"calls"`
	// Daily 是按天记的调用次数，键是 2026-12-19 这种日期，只留最近 30 天。
	// Calls 是终身累计、永不清理；"这个月用了多少""今天用了多少"看 Daily。
	// 单独放一份而不是去翻审计账：审计账是环形的，会盖掉旧记录。
	Daily map[string]int `json:"daily,omitempty"`
}

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newAPITokenSecret() (plain, hash, prefix string) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败在正常系统上等于机器快完了，这里退回时间种子也比发空令牌强
		b = []byte(now() + itoa(int(time.Now().UnixNano())))
	}
	plain = apiTokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	hash = hashSecret(plain)
	p := plain
	if len(p) > 14 {
		p = p[:14]
	}
	return plain, hash, p
}

// tokenFromRequest 取请求里的令牌。两种写法都认：X-API-Token，或标准的 Authorization: Bearer。
func tokenFromRequest(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-API-Token")); v != "" {
		return v
	}
	ah := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(ah) > 7 && strings.EqualFold(ah[:7], "bearer ") {
		return strings.TrimSpace(ah[7:])
	}
	return ""
}

// findTokenBySecret 按明文找令牌。只比 hash——库里从来没存过明文，
// 所以哪天数据文件被人拖走，也拿不到能用的令牌。
func findTokenBySecret(plain string) *APIToken {
	if !strings.HasPrefix(plain, apiTokenPrefix) || len(plain) < 12 {
		return nil
	}
	h := hashSecret(plain)
	var hit *APIToken
	db.mu.Lock()
	for i := range db.Tokens {
		t := &db.Tokens[i]
		if t.Status != 1 {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(h)) == 1 {
			hit = t
			break
		}
	}
	db.mu.Unlock()
	if hit != nil && apiTokenExpired(hit) {
		return nil
	}
	return hit
}

// apiTokenExpired 只填到日期时，当天还算有效（用户说"到 12-31"，意思就是那天能用完）。
func apiTokenExpired(t *APIToken) bool {
	v := strings.TrimSpace(t.ExpiresAt)
	if v == "" {
		return false
	}
	if len(v) == 10 {
		return now()[:10] > v
	}
	return now() > v
}

// ---------- 限流 ----------

type apiRateWindow struct {
	minute int64
	count  int
}

var (
	apiRateMu    sync.Mutex
	apiRateTable = map[int]*apiRateWindow{}
)

// apiRateAllow 一分钟一格的粗桶。够挡失控的循环，也不需要引第三方库。
func apiRateAllow(id int) bool {
	m := time.Now().Unix() / 60
	apiRateMu.Lock()
	defer apiRateMu.Unlock()
	w := apiRateTable[id]
	if w == nil || w.minute != m {
		w = &apiRateWindow{minute: m}
		apiRateTable[id] = w
	}
	if w.count >= apiRatePerMin {
		return false
	}
	w.count++
	return true
}

// ---------- 权限边界 ----------

// 这些读接口连只读令牌也不给：
//   - 账号列表：带密码 hash
//   - 令牌列表：那本身就是钥匙
//   - 文件读写下载：站点的 wp-config.php 就在里面，等于把数据库密码递过去
//   - 诊断包下载：整台机器的配置和日志都在里面
var apiTokenReadBlocked = []string{"/api/users", "/api/tokens", "/api/files", "/api/diagnose/download"}

var apiCertRenewRe = regexp.MustCompile(`^/api/ssl/[A-Za-z0-9_-]+/renew$`)

// apiTokenWriteAllowed 允许 API 令牌调用的写接口。
// 这里是白名单不是黑名单：漏一个黑名单条目就是给了 root 级口子，白名单漏了顶多少用一个功能。
func apiTokenWriteAllowed(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	switch path {
	case "/api/backups": // 建一份备份
		return true
	case "/api/ssl/apply": // 申请证书
		return true
	case "/api/diagnose": // 生成诊断包
		return true
	}
	return apiCertRenewRe.MatchString(path) // 续期证书
}

// apiTokenPathBlocked 判断这个路径对令牌完全不可见。
func apiTokenPathBlocked(path string) bool {
	for _, p := range apiTokenReadBlocked {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

func isReadMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// apiSiteScopedPathAllowed 单站点令牌能访问的路径白名单。
// 用默认拒绝而不是逐个 handler 过滤：站点令牌是“虚拟管理员”，能过所有管理员闸门，
// 只要漏一个接口，别的站数据（数据库名、日志、WP 凭证、回收站…）就从那儿漏出去。
// 白名单里只放跟“管好这一个站”有关的路径，新增接口默认对站点令牌关闭，必须显式加进来。
func apiSiteScopedPathAllowed(method, path string) bool {
	switch path {
	// 读：已按站点过滤的列表，以及不含站点数据的系统指标
	case "/api/sites", "/api/ssl", "/api/ssl/status",
		"/api/backups/status", "/api/system/overview", "/api/system/monitor":
		return true
	// 写：这三个 handler 内部已强制限定到绑定站
	case "/api/backups", "/api/ssl/apply":
		return method == http.MethodPost
	}
	// 续期：/api/ssl/{id}/renew，handler 内部已校验域名归属
	if apiCertRenewRe.MatchString(path) {
		return method == http.MethodPost
	}
	// AI 部署：只放行专用的几条路径，handler 内部还要核对站点归属
	if aiDeployPathAllowed(method, path) {
		return true
	}
	return false
}

// siteTokenBoundDomain 给单站点令牌返回它绑定站点的域名。
// 返回值：bound=绑定域名，scoped=是不是单站点令牌。
// scoped=true 但 bound 为空，说明绑定的站点已经被删了——这串令牌该作废处理。
func siteTokenBoundDomain(r *http.Request) (bound string, scoped bool) {
	tok := currentAPIToken(r)
	if tok == nil || tok.SiteID == 0 {
		return "", false
	}
	for _, s := range db.Sites {
		if s.ID == tok.SiteID {
			return s.Domain, true
		}
	}
	return "", true
}

// boundSiteName 给单站点令牌返回它绑定站点的「名字」。
// scoped=true 但 name 为空，说明绑定的站点已经被删了。
func boundSiteName(r *http.Request) (name string, scoped bool) {
	tok := currentAPIToken(r)
	if tok == nil || tok.SiteID == 0 {
		return "", false
	}
	for _, s := range db.Sites {
		if s.ID == tok.SiteID {
			return s.Name, true
		}
	}
	return "", true
}

// ---------- 管理接口（只给登录状态的管理员用，令牌自己进不来） ----------

// revokeTokensForSite 吊销所有绑定到指定站点、且仍启用的令牌，返回吊销了几串。
// 调用方（删站点）已经持有全局 storeMu，这里直接改内存，不再拿 db.mu，避免锁顺序问题。
func revokeTokensForSite(siteID int) int {
	revoked := 0
	for ti := range db.Tokens {
		if db.Tokens[ti].SiteID == siteID && db.Tokens[ti].Status == 1 {
			db.Tokens[ti].Status = 0
			revoked++
		}
	}
	return revoked
}

type apiTokenView struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	Level      string `json:"level"`
	SiteID     int    `json:"site_id"`
	SiteName   string `json:"site_name"` // 方便前端直接显示，不用再拿 id 去查
	ExpiresAt  string `json:"expires_at"`
	Status     int    `json:"status"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at"`
	Calls      int    `json:"calls"`
	Expired    bool   `json:"expired"`
}

func apiTokensList(w http.ResponseWriter, r *http.Request) {
	out := make([]apiTokenView, 0, len(db.Tokens))
	for _, t := range db.Tokens {
		v := apiTokenView{
			ID: t.ID, Name: t.Name, Prefix: t.Prefix, Level: t.Level,
			SiteID:    t.SiteID,
			ExpiresAt: t.ExpiresAt, Status: t.Status, CreatedAt: t.CreatedAt,
			LastUsedAt: t.LastUsedAt, Calls: t.Calls, Expired: apiTokenExpired(&t),
		}
		if t.SiteID > 0 {
			for _, s := range db.Sites {
				if s.ID == t.SiteID {
					v.SiteName = s.Name
				}
			}
		}
		out = append(out, v)
	}
	okJSON(w, out, "ok")
}

func apiTokensCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strings.TrimSpace(strVal(m, "name"))
	if name == "" {
		failJSON(w, "给这串钥匙起个名字，以后好认（比如「查询机器人」）", 1)
		return
	}
	level := strings.ToLower(strings.TrimSpace(strVal(m, "level")))
	if level == "" {
		level = apiLevelRead // 默认发出去的一定是最小权限
	}
	if level != apiLevelRead && level != apiLevelWrite && level != apiLevelDeploy {
		failJSON(w, "级别只有三种：只读（read）、能改一点点（write）、只给一个站发网页（deploy）", 1)
		return
	}
	// 可选：绑定到某个站点，绑完就只能看/操作这一个站。
	// 必须用 intFromAny 而不是 strVal：调用方传数字（JSON number）时，strVal 只认字符串会读不到，
	// 让 siteID 静默保持 0——本该隔离的单站点令牌变成能看所有站的全局令牌，安全边界被悄悄打破。
	siteID := intFromAny(m["site_id"], 0)
	if siteID < 0 {
		failJSON(w, "site_id 填站点的数字编号", 1)
		return
	}
	if siteID > 0 {
		found := false
		for _, s := range db.Sites {
			if s.ID == siteID {
				found = true
			}
		}
		if !found {
			failJSON(w, "要绑定的站点不存在，先把站点建好", 1)
			return
		}
	}
	// 部署令牌必须绑定站点：不绑就成了"能往任意站推文件"的万能钥匙。
	// 全局部署令牌这个口子不开，宁可不发。
	if level == apiLevelDeploy && siteID == 0 {
		failJSON(w, "给 AI 发网页用的钥匙得绑一个站：先选站点，再造钥匙", 1)
		return
	}
	exp := strings.TrimSpace(strVal(m, "expires_at"))
	if exp != "" {
		if len(exp) != 10 {
			failJSON(w, "过期日期写成 2026-12-31 这种格式；不填就是不过期", 1)
			return
		}
		if _, err := time.Parse("2006-01-02", exp); err != nil {
			failJSON(w, "过期日期不对，写成 2026-12-31 这种格式", 1)
			return
		}
	}
	plain, hash, prefix := newAPITokenSecret()
	id := db.next("api_tokens")
	db.mu.Lock()
	db.Tokens = append(db.Tokens, APIToken{
		ID: id, Name: name, Hash: hash, Prefix: prefix, Level: level, SiteID: siteID,
		ExpiresAt: exp, Status: 1, CreatedAt: now(),
	})
	db.mu.Unlock()
	db.save()
	// 日志里别直接甩 "deploy"、"write" 这种代号，小白看不懂。
	levelZh := map[string]string{"read": "只读", "write": "可写", "deploy": "AI 发布"}[level]
	if levelZh == "" {
		levelZh = level
	}
	db.logOp(sessionOf(r).Username, "创建对外钥匙", name+"（"+levelZh+"）")
	okJSON(w, map[string]any{"id": id, "token": plain, "prefix": prefix, "level": level, "site_id": siteID},
		"钥匙生成好了。这串只显示这一次，现在就复制走")
}

// apiTokensRevoke 吊销但保留记录，方便看历史；真要删用 DELETE。
func apiTokensRevoke(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	db.mu.Lock()
	var name string
	for i := range db.Tokens {
		if db.Tokens[i].ID == id {
			db.Tokens[i].Status = 0
			name = db.Tokens[i].Name
			break
		}
	}
	db.mu.Unlock()
	if name == "" {
		failJSON(w, "这串钥匙不存在，刷新看看", 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "停用对外钥匙", name)
	okJSON(w, nil, "已经停用，这串钥匙立刻作废")
}

func apiTokensDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	db.mu.Lock()
	kept := db.Tokens[:0]
	var name string
	for _, t := range db.Tokens {
		if t.ID == id {
			name = t.Name
			continue
		}
		kept = append(kept, t)
	}
	db.Tokens = kept
	db.mu.Unlock()
	if name == "" {
		failJSON(w, "这串钥匙不存在，刷新看看", 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "删除对外钥匙", name)
	okJSON(w, nil, "已删除")
}
