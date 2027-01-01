package panel

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifySQLDump(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "good.sql")
	if err := os.WriteFile(good, []byte("CREATE TABLE t (id int);\n-- Dump completed on 2027-01-01  1:00:00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, msg := verifySQLDump(good); got != backupVerifyOK {
		t.Fatalf("正常 dump 应判能解开，实际 bad：%s", msg)
	}

	// 老版本或不同参数不带那句注释：末尾落在完整语句上也认
	noMark := filepath.Join(dir, "nomark.sql")
	if err := os.WriteFile(noMark, []byte("CREATE TABLE t (id int);\nINSERT INTO t VALUES (1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, msg := verifySQLDump(noMark); got != backupVerifyOK {
		t.Fatalf("末尾是完整语句应判能解开，实际 bad：%s", msg)
	}

	// 导出中途断掉：有内容，但末尾半截、也没有完成标记
	cut := filepath.Join(dir, "cut.sql")
	if err := os.WriteFile(cut, []byte("CREATE TABLE t (id int);\nINSERT INTO t VALUES (1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := verifySQLDump(cut); got != backupVerifyBad {
		t.Fatal("半截的 SQL 应判打不开")
	}

	empty := filepath.Join(dir, "empty.sql")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := verifySQLDump(empty); got != backupVerifyBad {
		t.Fatal("空文件应判打不开")
	}

	if got, _ := verifySQLDump(filepath.Join(dir, "none.sql")); got != backupVerifyBad {
		t.Fatal("文件不在应判打不开")
	}
}

func TestVerifyPreRestoreSnapshot(t *testing.T) {
	dir := t.TempDir()

	good := filepath.Join(dir, "pre-restore-good.tar.gz")
	writeTarGz(t, good, map[string]string{
		"store/store.json":          `{"sites":[],"apps":[],"seq":{}}`,
		"nginx/sanyibind-test.conf": "server { listen 80; }",
	})
	if got, msg := verifyPreRestoreSnapshot(good); got != backupVerifyOK {
		t.Fatalf("正常快照应判能解开，实际 bad：%s", msg)
	}

	// 少了台账：恢复回去站点和账号都不会回来
	noStore := filepath.Join(dir, "no-store.tar.gz")
	writeTarGz(t, noStore, map[string]string{"nginx/a.conf": "server { listen 80; }"})
	if got, msg := verifyPreRestoreSnapshot(noStore); got != backupVerifyBad {
		t.Fatalf("没有台账的快照应判打不开，实际 ok：%s", msg)
	}

	// 台账在，但内容坏了（写一半）
	broken := filepath.Join(dir, "broken-store.tar.gz")
	writeTarGz(t, broken, map[string]string{"store/store.json": `{"sites":[{"id":1`})
	if got, _ := verifyPreRestoreSnapshot(broken); got != backupVerifyBad {
		t.Fatal("台账解析不出来的快照应判打不开")
	}

	notGz := filepath.Join(dir, "plain.tar")
	if err := os.WriteFile(notGz, []byte("not gzip at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := verifyPreRestoreSnapshot(notGz); got != backupVerifyBad {
		t.Fatal("不是 gzip 的快照应判打不开")
	}
}

// 面板开了「备份加密」时，恢复前快照也是密文包。校验必须照样能过——
// 用 gzip 直接去解密文会报 invalid header，那就成了"能恢复的包被判成坏的"，
// 紧接着恢复被自己拦下（这个坑是真踩过的，所以留一条测）。
func TestVerifyPreRestoreSnapshotEncrypted(t *testing.T) {
	oldData := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldData }()
	if _, err := backupKeyEnsure(); err != nil {
		t.Fatalf("生不出备份钥匙：%v", err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "store.json")
	if err := os.WriteFile(src, []byte(`{"sites":[],"seq":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "enc.tar.gz")
	if err := createTarGzOpt(pkg, []archiveEntry{{src: src, name: "store/store.json"}}, true); err != nil {
		t.Fatalf("打加密包失败：%v", err)
	}
	if got, msg := verifyPreRestoreSnapshot(pkg); got != backupVerifyOK {
		t.Fatalf("加密快照应判能解开，实际 bad：%s", msg)
	}
}

// 「试恢复」碰到恢复前快照，不能拿整站包的标准去骂它"认不出清单"。
// 快照本来就没 manifest.json，要按快照的标准给结论，并把结论记进台账。
func TestAPIBackupCheckOnPreRestoreSnapshot(t *testing.T) {
	withTestDB(t, func() {
		dir := t.TempDir()
		oldData, oldWeb := DataDir, NginxWebRoot
		DataDir, NginxWebRoot = dir, filepath.Join(dir, "www")
		t.Cleanup(func() { DataDir, NginxWebRoot = oldData, oldWeb })
		if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "store.json")
		if err := os.WriteFile(src, []byte(`{"sites":[],"seq":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		name := "pre-restore-test.tar.gz"
		if err := createTarGzOpt(filepath.Join(backupsDir(), name),
			[]archiveEntry{{src: src, name: "store/store.json"}}, false); err != nil {
			t.Fatal(err)
		}
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		db.Backups = []BackupItem{{ID: 7, Filename: name, Kind: preRestoreKind}}

		r := reqAs(t, admin)
		r.SetPathValue("id", "7")
		w := httptest.NewRecorder()
		apiBackupCheck(w, r)
		body := w.Body.String()
		if w.Code != 200 {
			t.Fatalf("快照该能验，实际 %d：%s", w.Code, body)
		}
		if !strings.Contains(body, "恢复前快照") {
			t.Fatalf("结论该说明这是快照：%s", body)
		}
		if !strings.Contains(body, `"verdict":"ok"`) {
			t.Fatalf("能解开的快照该判 ok：%s", body)
		}
		if strings.Contains(body, "认不出清单") {
			t.Fatalf("不该拿整站包的标准说认不出清单：%s", body)
		}
		if got := db.Backups[0].VerifyState; got != backupVerifyOK {
			t.Fatalf("台账该记成已验，实际 %d（%s）", got, db.Backups[0].VerifyMsg)
		}
	})
}
