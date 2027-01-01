package panel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newCryptTestDir 造一个干净的数据目录，顺手把 db 也摆好（settings 读它）。
func newCryptTestDir(t *testing.T) string {
	t.Helper()
	oldData, oldDB := DataDir, db
	dir := t.TempDir()
	DataDir = dir
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { DataDir, db = oldData, oldDB })
	return dir
}

// 钥匙：第一次生成、第二次拿到同一把、文件权限是 0600、指纹稳定。
func TestBackupKeyEnsureStable(t *testing.T) {
	dir := newCryptTestDir(t)
	key1, err := backupKeyEnsure()
	if err != nil {
		t.Fatalf("生钥匙失败：%v", err)
	}
	if len(key1) != backupKeyBytes {
		t.Fatalf("钥匙该是 %d 字节，实际 %d", backupKeyBytes, len(key1))
	}
	key2, err := backupKeyEnsure()
	if err != nil {
		t.Fatalf("第二次拿钥匙失败：%v", err)
	}
	if !bytes.Equal(key1, key2) {
		t.Fatal("两次拿到的钥匙不一样，备份会被分成两把钥匙，灾难")
	}
	info, err := os.Stat(filepath.Join(dir, "backups.key"))
	if err != nil {
		t.Fatalf("钥匙文件不在：%v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("钥匙权限该是 0600，实际 %v", info.Mode().Perm())
	}
	if backupKeyFingerprint(key1) == backupKeyFingerprint(key2) {
		// 同钥匙同指纹是对的，这里只是确认指纹算法不会返回空
	}
	if fp := backupKeyFingerprint(key1); len(fp) != 16 {
		t.Fatalf("指纹该是 16 位十六进制，实际 %q", fp)
	}
	if short := backupKeyShort(backupKeyFingerprint(key1)); len(short) != 8 {
		t.Fatalf("短指纹该是 8 位，实际 %q", short)
	}
}

// 钥匙文件被写坏：要报人话，不能当成"没钥匙"再默默生一把新的
// （那样旧包全废，而且用户永远不知道发生了什么）。
func TestBackupKeyBrokenFile(t *testing.T) {
	dir := newCryptTestDir(t)
	if err := os.WriteFile(filepath.Join(dir, "backups.key"), []byte("这不是base64"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backupKeyRead(); err == nil {
		t.Fatal("坏钥匙文件该报错")
	} else if !strings.Contains(err.Error(), "钥匙文件坏了") {
		t.Fatalf("报错要能看懂，实际：%v", err)
	}
	if _, err := backupKeyEnsure(); err == nil {
		t.Fatal("钥匙文件坏了不能默默重生一把")
	}
}

// 加密写 → 解密读，内容必须一模一样，包括跨块边界。
func TestBackupEncRoundTrip(t *testing.T) {
	newCryptTestDir(t)
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	// 故意用跨块的长度：正好一块、一块多一点、两整块、零字节
	for _, size := range []int{0, 1, 1024, backupEncChunk - 1, backupEncChunk, backupEncChunk + 1, backupEncChunk * 2} {
		plain := make([]byte, size)
		for i := range plain {
			plain[i] = byte(i * 7 % 251)
		}
		var buf bytes.Buffer
		w, err := newBackupEncWriter(&buf, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(buf.Bytes(), plain) && size > 64 {
			t.Fatalf("%d 字节：密文里能直接看到明文，等于没加密", size)
		}
		r, err := newBackupEncReader(bytes.NewReader(buf.Bytes()), key)
		if err != nil {
			t.Fatalf("%d 字节：读不出来 %v", size, err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("%d 字节：解不开 %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("%d 字节：解出来的跟原文不一样（%d vs %d）", size, len(got), len(plain))
		}
	}
}

// 钥匙不对：必须在包头就拒绝，并说清是钥匙的事。
func TestBackupEncWrongKey(t *testing.T) {
	newCryptTestDir(t)
	key, _ := backupKeyEnsure()
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write([]byte("hello"))
	_ = w.Close()

	other := make([]byte, backupKeyBytes)
	for i := range other {
		other[i] = 9
	}
	_, err := newBackupEncReader(bytes.NewReader(buf.Bytes()), other)
	if err == nil {
		t.Fatal("拿错钥匙应该打不开")
	}
	if !strings.Contains(err.Error(), "这把钥匙打不开这个包") {
		t.Fatalf("错误里要说清是钥匙不对，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "迁移码") {
		t.Fatalf("要告诉他去哪儿导迁移码，实际：%v", err)
	}
}

// 密文被改过一个字节：要报"校验不过"，不能吐半截明文给上层。
func TestBackupEncTamper(t *testing.T) {
	newCryptTestDir(t)
	key, _ := backupKeyEnsure()
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write(make([]byte, 5000))
	_ = w.Close()

	data := buf.Bytes()
	data[len(data)-10] ^= 0xff // 动最后一块的密文（结尾 4 字节是结束标记，不能碰）
	r, err := newBackupEncReader(bytes.NewReader(data), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("改过的包应该校验不过")
	} else if !strings.Contains(err.Error(), "解不开") {
		t.Fatalf("报错要能看懂，实际：%v", err)
	}
}

// 没有钥匙时读加密包：给"去导迁移码"的指引，不是一句"包坏了"。
func TestBackupOpenWithoutKey(t *testing.T) {
	dir := newCryptTestDir(t)
	// 先造一把钥匙加密一个文件
	key, _ := backupKeyEnsure()
	var buf bytes.Buffer
	w, _ := newBackupEncWriter(&buf, key)
	_, _ = w.Write([]byte("data"))
	_ = w.Close()
	p := filepath.Join(dir, "pkg.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// 再把钥匙删掉，模拟"包拿过来了但机器上没钥匙"
	if err := os.Remove(filepath.Join(dir, "backups.key")); err != nil {
		t.Fatal(err)
	}
	if !backupFileEncrypted(p) {
		t.Fatal("该认出这是加密包")
	}
	if _, err := openBackupPlain(p); err == nil {
		t.Fatal("没钥匙不该能打开")
	} else if !strings.Contains(err.Error(), "迁移码") {
		t.Fatalf("要指路去导迁移码，实际：%v", err)
	}
}

// 迁移码：编出来能解回去；少抄一段、抄错字符、抄空，三种错都要说清。
func TestMigrationCode(t *testing.T) {
	newCryptTestDir(t)
	key, _ := backupKeyEnsure()
	code := migrationCode(key)
	if !strings.HasPrefix(code, "SYBK1-") {
		t.Fatalf("迁移码开头不对：%s", code)
	}
	back, err := parseMigrationCode(code)
	if err != nil {
		t.Fatalf("自己编的码解不回去：%v", err)
	}
	if !bytes.Equal(back, key) {
		t.Fatal("解回来的钥匙跟原钥匙不一样")
	}
	// 大小写、空格、换行、中文破折号都该容忍（用户是从微信里抄的）
	messy := " " + strings.ToLower(code) + "\n"
	if _, err := parseMigrationCode(messy); err != nil {
		t.Fatalf("小写+换行该能认：%v", err)
	}
	if _, err := parseMigrationCode(code[:len(code)-6]); err == nil {
		t.Fatal("少抄一段应该报错")
	} else if !strings.Contains(err.Error(), "长度不对") && !strings.Contains(err.Error(), "不认识的字符") {
		t.Fatalf("报错要能看懂：%v", err)
	}
	if _, err := parseMigrationCode("SYBK1-!!!!"); err == nil {
		t.Fatal("乱字符应该报错")
	} else if !strings.Contains(err.Error(), "不认识的字符") {
		t.Fatalf("报错要能看懂：%v", err)
	}
	if _, err := parseMigrationCode("   "); err == nil {
		t.Fatal("空串应该报错")
	}
}

// 老明文包必须继续能读：升级后第一件事就是恢复旧备份，这条断了就是致命。
func TestPlainPackageStillReadable(t *testing.T) {
	dir := newCryptTestDir(t)
	p := filepath.Join(dir, "old.tar.gz")
	// 手工造一个明文 tar.gz（跟升级前做出来的包一样）
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("hello old package")
	if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if backupFileEncrypted(p) {
		t.Fatal("明文包被误判成加密包")
	}
	rc, err := openBackupPlain(p)
	if err != nil {
		t.Fatalf("明文包该能直接读：%v", err)
	}
	defer rc.Close()
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatalf("读明文包出错：%v", err)
	}
	// 真解包一遍，确认 extractTarGz 这条老路没被破坏
	dst := filepath.Join(dir, "out")
	if _, err := extractTarGz(p, dst, false); err != nil {
		t.Fatalf("明文包解不开：%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "a.txt")); err != nil || string(b) != "hello old package" {
		t.Fatalf("解出来的内容不对：%q %v", string(b), err)
	}
}

// 整条链路：createTarGzOpt 加密写 → extractTarGz 自动解开。
// 这是"备份能落盘、能恢复"的主干，断了上面所有功能都白搭。
func TestCreateEncryptedAndExtract(t *testing.T) {
	dir := newCryptTestDir(t)
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("站点文件内容 ", 5000) // 约 100KB，跨块没问题
	if err := os.WriteFile(filepath.Join(srcDir, "index.html"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "backup.tar.gz")
	if err := createTarGzOpt(pkg, []archiveEntry{{src: srcDir, name: "site"}}, true); err != nil {
		t.Fatalf("加密打包失败：%v", err)
	}
	if !backupFileEncrypted(pkg) {
		t.Fatal("打出来的包不是加密的")
	}
	// 密文里不该能看到网站内容
	raw, _ := os.ReadFile(pkg)
	if bytes.Contains(raw, []byte("站点文件内容")) {
		t.Fatal("密文里能直接搜到网站内容")
	}
	info, _ := os.Stat(pkg)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("备份包该是 0600，实际 %v", info.Mode().Perm())
	}
	// 也不能留 .part 垃圾
	if _, err := os.Stat(pkg + ".part"); err == nil {
		t.Fatal("临时文件没清掉")
	}
	dst := filepath.Join(dir, "restore")
	if _, err := extractTarGz(pkg, dst, false); err != nil {
		t.Fatalf("加密包解不开（这条断了等于备份白做）：%v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "site", "index.html"))
	if err != nil {
		t.Fatalf("恢复出来的文件不在：%v", err)
	}
	if string(got) != content {
		t.Fatal("恢复出来的内容跟原文不一样")
	}
}

// 关掉加密开关：以后做的包是明文，但读的时候照样兼容两种。
func TestEncryptionToggleOff(t *testing.T) {
	newCryptTestDir(t)
	db.Settings["backup_encrypt"] = "0"
	if backupEncryptEnabled() {
		t.Fatal("设置关掉以后不该还加密")
	}
	db.Settings["backup_encrypt"] = "1"
	if !backupEncryptEnabled() {
		t.Fatal("设置打开以后该加密")
	}
	delete(db.Settings, "backup_encrypt")
	if !backupEncryptEnabled() {
		t.Fatal("默认应该加密")
	}
}

// 界面接口：要迁移码必须输对密码；导入时换钥匙必须确认。
func TestBackupEncryptionAPIGuard(t *testing.T) {
	newCryptTestDir(t)
	// 造一个 admin 用户，密码已知，并伪造他的登录态
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, Password: hashPassword("GoodPass-2026")}}
	sess := &Session{UID: 1, Username: "admin", Role: RoleAdmin}

	call := func(path string, body map[string]any) string {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r = withSession(r, sess)
		w := httptest.NewRecorder()
		switch path {
		case "/api/backups/encryption/code":
			apiBackupEncryptionCode(w, r)
		case "/api/backups/encryption/import":
			apiBackupEncryptionImport(w, r)
		case "/api/backups/encryption/toggle":
			apiBackupEncryptionToggle(w, r)
		default:
			t.Fatalf("没这个接口：%s", path)
		}
		return w.Body.String()
	}

	if body := call("/api/backups/encryption/code", map[string]any{"password": "wrong"}); !strings.Contains(body, "密码不对") {
		t.Fatalf("密码错该被拦：%s", body)
	}
	body := call("/api/backups/encryption/code", map[string]any{"password": "GoodPass-2026"})
	if !strings.Contains(body, "SYBK1-") {
		t.Fatalf("密码对应该给迁移码：%s", body)
	}

	// 导入一把不同的钥匙，不确认该被拒，并说清旧包会打不开
	other := make([]byte, backupKeyBytes)
	for i := range other {
		other[i] = byte(i + 1)
	}
	if body := call("/api/backups/encryption/import", map[string]any{
		"code": migrationCode(other), "password": "GoodPass-2026"}); !strings.Contains(body, "打不开") {
		t.Fatalf("换钥匙不确认该被拦：%s", body)
	}

	// 确认以后换成功
	if body := call("/api/backups/encryption/import", map[string]any{
		"code": migrationCode(other), "password": "GoodPass-2026", "confirm": "1"}); !strings.Contains(body, "钥匙换好了") {
		t.Fatalf("确认后该换成功：%s", body)
	}
	key, err := backupKeyRead()
	if err != nil || !bytes.Equal(key, other) {
		t.Fatalf("换完钥匙文件里不是新钥匙：%v", err)
	}

	// 同一把钥匙再导一次：不报错，告诉他"就是这一把"
	if body := call("/api/backups/encryption/import", map[string]any{
		"code": migrationCode(other), "password": "GoodPass-2026"}); !strings.Contains(body, "一模一样") {
		t.Fatalf("同一把钥匙该认出是同一把：%s", body)
	}

	// 关掉加密：设置里落 0
	if body := call("/api/backups/encryption/toggle", map[string]any{"enabled": "0", "password": "GoodPass-2026"}); !strings.Contains(body, "明文") {
		t.Fatalf("关掉加密该有回话：%s", body)
	}
	if backupEncryptEnabled() {
		t.Fatal("关掉以后 backupEncryptEnabled 该是 false")
	}
}

// 真机踩过的坑：这四个接口挂在 apiAuth 下面，外层 storeGuard 进门前
// 已经把 storeMu 拿住了（POST 写锁）。处理函数里要是再锁一次，
// 就是自己等自己，页面永久转圈——单测直接调 handler 是看不出来的。
// 这条测试就按真实入口那样先拿写锁，再调，超时没回话即失败。
func TestBackupEncryptionNoSelfDeadlock(t *testing.T) {
	newCryptTestDir(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, Password: hashPassword("GoodPass-2026")}}
	r := httptest.NewRequest("POST", "/api/backups/encryption/code",
		bytes.NewReader([]byte(`{"password":"GoodPass-2026"}`)))
	r.Header.Set("Content-Type", "application/json")
	r = withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	storeMu.Lock() // 模拟 storeGuard：POST 请求进来时写锁已经在手上
	done := make(chan struct{})
	go func() {
		defer close(done)
		apiBackupEncryptionCode(w, r)
	}()
	select {
	case <-done:
		storeMu.Unlock()
	case <-time.After(5 * time.Second):
		storeMu.Unlock()
		t.Fatal("接口卡住了：处理函数里又加了一次 storeMu 锁，真机上页面会一直转圈")
	}
	if !strings.Contains(w.Body.String(), "SYBK1-") {
		t.Fatalf("该给出迁移码，实际：%s", w.Body.String())
	}
}
