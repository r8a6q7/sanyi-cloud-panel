// 认证与会话：PBKDF2 密码哈希（标准库实现）+ HMAC 签名 Cookie 会话。
package main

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

func hashPassword(pw string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	hash := pbkdf2([]byte(pw), salt, pbkdf2Iter)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", pbkdf2Iter,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash))
}

func checkPassword(hashed, pw string) bool {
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
	cookie := &http.Cookie{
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
		if u := db.userByID(s.UID); u == nil || u.Status != 1 {
			return nil
		} else if s.Token != "" && u.SessToken != "" && s.Token != u.SessToken {
			return nil
		}
	}
	return &s
}

func clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1})
}
