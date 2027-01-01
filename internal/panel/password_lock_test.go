package panel

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// 改密码这条路以前整段占全局写锁，而 bcrypt 验旧密码、算新哈希各要半秒，
// 等于"一个人改密码，全站跟着等一秒"。现在锁内只抄哈希/复核/换令牌，
// bcrypt 全在锁外。这组测试盯的就是这个。
func withPasswordTest(t *testing.T) {
	t.Helper()
	oldDB, oldData, oldPath := db, DataDir, DBPath
	dir := t.TempDir()
	DataDir = dir
	DBPath = filepath.Join(dir, "store.json")
	db = &Store{
		Settings: map[string]string{"default_password_in_use": "1"},
		Seq:      map[string]int{},
		Users: []User{{
			ID: 1, Username: "admin", Password: hashPassword("oldpass1"),
			Role: RoleAdmin, Status: 1, SessToken: "tok-old",
		}},
	}
	if err := os.WriteFile(filepath.Join(dir, "initial_password.txt"), []byte("密码：oldpass1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db, DataDir, DBPath = oldDB, oldData, oldPath })
}

func TestChangePasswordWorks(t *testing.T) {
	withPasswordTest(t)

	rec := httptest.NewRecorder()
	apiSettingsPassword(rec, adminReqBody(`{"old":"oldpass1","new":"newpass9","confirm":"newpass9"}`))

	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"code":0`)) {
		t.Fatalf("改密码该成功，响应=%s", rec.Body.String())
	}
	u := db.userByID(1)
	if !checkPassword(u.Password, "newpass9") {
		t.Fatal("新密码没生效")
	}
	if checkPassword(u.Password, "oldpass1") {
		t.Fatal("旧密码还能用")
	}
	if u.SessToken == "tok-old" {
		t.Fatal("会话令牌没换，旧 Cookie 还能使")
	}
	if db.getSetting("default_password_in_use") == "1" {
		t.Fatal("管理员改完密码，'还在用初始密码'的标记该清掉")
	}
	if _, err := os.Stat(filepath.Join(DataDir, "initial_password.txt")); !os.IsNotExist(err) {
		t.Fatal("初始密码文件该删掉")
	}
	found := false
	for _, op := range db.Ops {
		if op.Action == "修改密码" {
			found = true
		}
	}
	if !found {
		t.Fatal("改密码没记操作日志")
	}
}

func adminReqBody(body string) *http.Request {
	req := adminReq("POST", "/api/settings/password")
	req.Body = httpBody(body)
	return req
}

func TestChangePasswordRejectsWrongOld(t *testing.T) {
	withPasswordTest(t)
	rec := httptest.NewRecorder()
	apiSettingsPassword(rec, adminReqBody(`{"old":"badpass","new":"newpass9","confirm":"newpass9"}`))
	if !bytes.Contains(rec.Body.Bytes(), []byte("原密码错误")) {
		t.Fatalf("旧密码写错该拒，响应=%s", rec.Body.String())
	}
	if !checkPassword(db.userByID(1).Password, "oldpass1") {
		t.Fatal("被拒之后密码不该被改")
	}
}

// 真刀真枪量一次：改密码跑到一半（bcrypt 正算着）的时候，全局写锁必须是空的。
func TestChangePasswordDoesNotHoldGlobalLock(t *testing.T) {
	if !pathSelfLocked("POST", "/api/settings/password") {
		t.Fatal("改密码应该由 handler 自己管锁（否则 bcrypt 半秒全站陪着等）")
	}
	withPasswordTest(t)

	var wg sync.WaitGroup
	finished := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(finished)
		rec := httptest.NewRecorder()
		apiSettingsPassword(rec, adminReqBody(`{"old":"oldpass1","new":"newpass9","confirm":"newpass9"}`))
	}()

	// 在它算 bcrypt 的这段时间里反复试着拿写锁。注意这里只看锁，
	// 不碰台账（碰了就是测试自己制造 data race，跟被测代码无关）。
	gotWhileRunning := 0
	for {
		select {
		case <-finished:
			goto done
		default:
		}
		if storeMu.TryLock() {
			storeMu.Unlock()
			gotWhileRunning++
		}
		time.Sleep(2 * time.Millisecond)
	}
done:
	wg.Wait()
	if gotWhileRunning == 0 {
		t.Fatal("改密码期间一次都没拿到过全局写锁，说明 bcrypt 还在锁里")
	}
	if !checkPassword(db.userByID(1).Password, "newpass9") {
		t.Fatal("并发探针期间改密码没成功")
	}
}

// 两个窗口同时改：后到的那个必须被拒，不能拿旧密码算出的哈希盖上去。
func TestChangePasswordDetectsParallelChange(t *testing.T) {
	withPasswordTest(t)

	// 模拟"锁外算完、还没进写锁时，别人改过了"
	oldHash := db.userByID(1).Password
	db.userByID(1).Password = hashPassword("othernew")

	storeMu.Lock()
	u := db.userByID(1)
	if u.Password == oldHash {
		storeMu.Unlock()
		t.Fatal("这条测试的前提不成立")
	}
	storeMu.Unlock()

	rec := httptest.NewRecorder()
	// 用错误的新旧组合走一遍：旧密码对不上已经被换掉的哈希，必须拒
	apiSettingsPassword(rec, adminReqBody(`{"old":"oldpass1","new":"newpass9","confirm":"newpass9"}`))
	if !bytes.Contains(rec.Body.Bytes(), []byte("原密码错误")) {
		t.Fatalf("密码已被别人改过，还按旧哈希放行就等于把别人的改动覆盖掉；响应=%s", rec.Body.String())
	}
}
