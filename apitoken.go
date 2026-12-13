package main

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
	apiRatePerMin  = 120 // 每个令牌每分钟上限，防 AI 死循环把机器拖垮
)

// APIToken 库里只存 hash，明文只在创建那一刻回给用户一次。
type APIToken struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Hash       string `json:"hash"`
	Prefix     string `json:"prefix"`
	Level      string `json:"level"`
	ExpiresAt  string `json:"expires_at,omitempty"` // 空 = 不过期；填 2026-12-31 表示当天还能用
	Status     int    `json:"status"`               // 1 启用 0 已吊销
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
	Calls      int    `json:"calls"`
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

// ---------- 管理接口（只给登录状态的管理员用，令牌自己进不来） ----------

type apiTokenView struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	Level      string `json:"level"`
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
		out = append(out, apiTokenView{
			ID: t.ID, Name: t.Name, Prefix: t.Prefix, Level: t.Level,
			ExpiresAt: t.ExpiresAt, Status: t.Status, CreatedAt: t.CreatedAt,
			LastUsedAt: t.LastUsedAt, Calls: t.Calls, Expired: apiTokenExpired(&t),
		})
	}
	okJSON(w, out, "ok")
}

func apiTokensCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	name := strings.TrimSpace(strVal(m, "name"))
	if name == "" {
		failJSON(w, "给这个令牌起个名字，以后好认（比如「查询机器人」）", 1)
		return
	}
	level := strings.ToLower(strings.TrimSpace(strVal(m, "level")))
	if level == "" {
		level = apiLevelRead // 默认发出去的一定是最小权限
	}
	if level != apiLevelRead && level != apiLevelWrite {
		failJSON(w, "级别只有两种：只读（read）、可写一点点（write）", 1)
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
		ID: id, Name: name, Hash: hash, Prefix: prefix, Level: level,
		ExpiresAt: exp, Status: 1, CreatedAt: now(),
	})
	db.mu.Unlock()
	db.save()
	db.logOp(sessionOf(r).Username, "创建API令牌", name+"（"+level+"）")
	okJSON(w, map[string]any{"id": id, "token": plain, "prefix": prefix, "level": level},
		"令牌已生成。这串只显示这一次，现在就复制走")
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
		failJSON(w, "这个令牌不存在，刷新看看", 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "吊销API令牌", name)
	okJSON(w, nil, "已吊销，这串令牌立刻失效")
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
		failJSON(w, "这个令牌不存在，刷新看看", 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "删除API令牌", name)
	okJSON(w, nil, "已删除")
}
