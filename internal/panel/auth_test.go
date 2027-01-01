package panel

import (
	"encoding/base64"
	"testing"
)

func TestPasswordHashBcrypt(t *testing.T) {
	h := hashPassword("UnitTest-Pass-1")
	if !isLegacyHash(h) && checkPassword(h, "UnitTest-Pass-1") != true {
		t.Fatal("bcrypt 哈希校验失败")
	}
	if checkPassword(h, "wrong-pass") {
		t.Fatal("错误密码不应通过")
	}
	if isLegacyHash(h) {
		t.Fatal("新密码不应是旧格式")
	}
	// 同样的密码两次哈希结果必须不同（盐不同）
	if hashPassword("same-pass") == hashPassword("same-pass") {
		t.Fatal("两次哈希结果相同，说明没加盐")
	}
}

func TestPasswordHashLegacyCompat(t *testing.T) {
	// 老版本留下的格式必须还能登，否则升级后全被锁在外面
	legacy := "pbkdf2$120000$c2FsdHNhbHRzYWx0c2E$aGFzaGhhc2hoYXNoaGFzaA"
	if !isLegacyHash(legacy) {
		t.Fatal("旧格式识别失败")
	}
	if checkPassword(legacy, "whatever") {
		t.Fatal("伪造的旧哈希不应通过")
	}
	// 用真实旧算法生成一个，确认能通过
	old := func() string {
		salt := []byte("0123456789abcdef")
		h := pbkdf2([]byte("old-pass-123"), salt, pbkdf2Iter)
		enc := base64.RawStdEncoding.EncodeToString
		return "pbkdf2$" + itoa(pbkdf2Iter) + "$" + enc(salt) + "$" + enc(h)
	}()
	if !checkPassword(old, "old-pass-123") {
		t.Fatal("旧 PBKDF2 密码校验失败，升级会让老用户登不进来")
	}
	if checkPassword(old, "old-pass-124") {
		t.Fatal("旧格式下错误密码不应通过")
	}
}
