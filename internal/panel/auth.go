// 认证与会话：PBKDF2 密码哈希（标准库实现）+ HMAC 签名 Cookie 会话。
package panel

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ---------- PBKDF2-HMAC-SHA256 ----------
func pbkdf2(password, salt []byte, iter int) []byte {
	dk := make([]byte, 32)
	prf := hmac.New(sha256.New, password)
	prf.Write(salt)
	prf.Write([]byte{0, 0, 0, 1})
	u := prf.Sum(nil)
	copy(dk, u)
	for n := 2; n <= iter; n++ {
		prf = hmac.New(sha256.New, password)
		prf.Write(u)
		u = prf.Sum(nil)
		for i := 0; i < len(dk); i++ {
			dk[i] ^= u[i]
		}
	}
	return dk
}

const pbkdf2Iter = 120000

// bcryptCost 12：单次约 0.2 秒，爆破成本高，登录体感无影响。
const bcryptCost = 12

// hashPassword 新密码一律用 bcrypt 存；万一 bcrypt 出错（如密码超 72 字节），
// 退回老的 PBKDF2，保证账号还能登进来。
func hashPassword(pw string) string {
	if b, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost); err == nil {
		return string(b)
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	hash := pbkdf2([]byte(pw), salt, pbkdf2Iter)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", pbkdf2Iter,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash))
}

// isLegacyHash 判断是不是老格式（PBKDF2），用于登录成功后静默升级。
func isLegacyHash(hashed string) bool {
	return strings.HasPrefix(hashed, "pbkdf2$")
}

func checkPassword(hashed, pw string) bool {
	// 新格式：$2a$ / $2b$ / $2y$
	if strings.HasPrefix(hashed, "$2") {
		return bcrypt.CompareHashAndPassword([]byte(hashed), []byte(pw)) == nil
	}
	parts := strings.Split(hashed, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	var iter int
	fmt.Sscanf(parts[1], "%d", &iter)
	if iter <= 0 {
		return false
	}
	salt, _ := base64.RawStdEncoding.DecodeString(parts[2])
	want, _ := base64.RawStdEncoding.DecodeString(parts[3])
	got := pbkdf2([]byte(pw), salt, iter)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---------- 会话（HMAC 签名 Cookie） ----------
type Session struct {
	UID      int    `json:"uid"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Token    string `json:"tok,omitempty"` // 会话版本令牌，改密后失效
	Exp      int64  `json:"exp"`
}

func sign(data []byte) string {
	mac := hmac.New(sha256.New, []byte(SecretKey))
	mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

const sessionCookie = "sanyi_session"

func issueSession(w http.ResponseWriter, r *http.Request, uid int, username, role string) {
	tok := ""
	if u := db.userByID(uid); u != nil {
		tok = u.SessToken
	}
	sess := Session{UID: uid, Username: username, Role: role, Token: tok,
		Exp: time.Now().Add(12 * time.Hour).Unix()}
	raw, _ := json.Marshal(sess)
	payload := base64.RawURLEncoding.EncodeToString(raw)
	// 反代 HTTPS（nginx 设 X-Forwarded-Proto=https）或本机 TLS 时加 Secure，
	// 防止 Cookie 在纯 HTTP 链路上被嗅探。
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	cookie := &http.Cookie{ // #nosec G124 -- 该 Cookie 的 HttpOnly/SameSite 已设置，Secure 按请求协议动态给出
		Name: sessionCookie, Value: payload + "." + sign(raw),
		Path: "/", HttpOnly: true, MaxAge: 43200, SameSite: http.SameSiteLaxMode,
		Secure: secure,
	}
	http.SetCookie(w, cookie)
}

func readSession(r *http.Request) *Session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(sign(raw))) != 1 {
		return nil
	}
	var s Session
	if json.Unmarshal(raw, &s) != nil || s.Exp < time.Now().Unix() {
		return nil
	}
	// 会话版本校验：改密后旧令牌失效；用户已删除/禁用则拒绝
	if db != nil {
		u := db.userByID(s.UID)
		if u == nil || u.Status != 1 {
			return nil
		}
		if s.Token != "" && u.SessToken != "" && s.Token != u.SessToken {
			return nil
		}
		// 身份以台账为准，绝不能信 Cookie 里存的那份：
		// 否则把人从管理员降成站点管理员，他手里那张旧 Cookie 还能继续当管理员用满 12 小时。
		s.Role = u.Role
		s.Username = u.Username

		// 多用户模块被停用时，所有非管理员账号当场失效（数据保留，重新启用就回来了）。
		// 注意：这里管的是"谁能登录"，不是"要不要检查权限"——权限闸门永远都在。
		if u.Role != RoleAdmin && db.getSetting("multi_user_enabled") != "1" {
			return nil
		}
	}
	return &s
}

// clearSession 清掉浏览器里那份会话 Cookie。Secure 按请求协议给，跟发会话时一个口径：
// 有些浏览器对"带 Secure 的 Cookie 用不带 Secure 的 Set-Cookie 去删"处理不一致，
// 两边写法对齐才不会出现"点了退出、Cookie 还在"。
func clearSession(w http.ResponseWriter, r *http.Request) {
	secure := r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
	// #nosec G124 -- 清除会话用的空 Cookie，无值可泄；HttpOnly/SameSite 已设，Secure 按协议动态给
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure})
}

// ---------- 自己管锁的请求里，鉴权读台账要自己拿读锁 ----------
//
// 平时 apiAuth 跑在 storeGuard 的锁里面（读请求读锁、写请求写锁），
// 直接读 db 是安全的。但"自己管锁"的那几条路（上传、解压、跑计划任务、
// AI 部署、登录……）外层没有锁，这里读 Users/Tokens/Settings 就会跟
// 并发写请求抢内存——历史上崩过一次，报的就是 concurrent map read and map write。
//
// 所以这几个入口统一走下面这几个小包装：请求带 selfLockKey 标记时才加读锁，
// 没标记就原样调用。不能无条件加：正常的请求已经在锁里了，再拿一次就是重入。
func authReadSession(r *http.Request) *Session {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	return readSession(r)
}

func authFindToken(r *http.Request, plain string) *APIToken {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	return findTokenBySecret(plain)
}

func authCurrentUser(r *http.Request) *User {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	return currentUser(r)
}

func authSetting(r *http.Request, key string) string {
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		defer storeMu.RUnlock()
	}
	return db.getSetting(key)
}

// authSave 给"自己管锁"的请求用：db.save 的前提是调用方持写锁。
func authSave(r *http.Request) {
	if storeLockSelfManaged(r) {
		storeMu.Lock()
		defer storeMu.Unlock()
	}
	db.save()
}
