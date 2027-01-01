// 备份包体检（试恢复）的测试。
//
// 体检的价值全在"说实话"：能恢复就说能、缺东西就点出来、坏包必须当场拦。
// 所以这里的用例按"用户手上真会出现的那几种包"来造：
// 全量包、自选包、旧版本没清单的包、加密包、传坏一半的包、塞了越界路径的坏包。
package panel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type checkEntry struct {
	name string
	body string
	link string
	dir  bool
}

// writeCheckPackage 按条目清单造一个 tar.gz，返回路径。
func writeCheckPackage(t *testing.T, dir string, entries []checkEntry) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body))}
		if e.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if e.link != "" {
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = e.link
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if !e.dir && e.link == "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "bk.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func fullEntries() []checkEntry {
	return []checkEntry{
		{name: "files/", dir: true},
		{name: "files/site1/index.php", body: "<?php echo 1;"},
		{name: "files/site1/wp-content/a.txt", body: strings.Repeat("x", 1024)},
		{name: "files/site2/index.html", body: "<h1>hi</h1>"},
		{name: "sql/db1.sql", body: "CREATE TABLE t();"},
		{name: "nginx/site1.conf", body: "server{}"},
		{name: "ssl/example.com.crt", body: "cert"},
		{name: "ssl/example.com.key", body: "key"},
		{name: "store/store.json", body: `{"sites":[]}`},
		{name: "manifest.json", body: `{"kind":"full"}`},
	}
}

// 全量包：结论 ok，站点、库、配置、私钥都数对，体积是解开后的大小。
func TestBackupCheckFullPackage(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatalf("体检不该失败：%v", err)
	}
	if res.Verdict != "ok" {
		t.Fatalf("全量包该判 ok，实际 %s（%s）", res.Verdict, res.Text)
	}
	if res.Kind != "full" || !res.HasStore || !res.HasManifest {
		t.Fatalf("结构认错了：kind=%s store=%v manifest=%v", res.Kind, res.HasStore, res.HasManifest)
	}
	if strings.Join(res.Sites, ",") != "site1,site2" {
		t.Fatalf("站点数错：%v", res.Sites)
	}
	if strings.Join(res.Databases, ",") != "db1" {
		t.Fatalf("库数错：%v", res.Databases)
	}
	if res.Confs != 1 || res.CertKeys != 1 {
		t.Fatalf("配置/私钥数错：conf=%d key=%d", res.Confs, res.CertKeys)
	}
	if res.Files != 9 {
		t.Fatalf("文件数该是 9，实际 %d", res.Files)
	}
	if res.Bytes < 1024 {
		t.Fatalf("解开体积算小了：%d", res.Bytes)
	}
	if !strings.Contains(res.Text, "能恢复") {
		t.Fatalf("结论没说清：%s", res.Text)
	}
	if len(res.Notes) == 0 {
		t.Fatal("什么都没提示，用户不知道恢复会发生什么")
	}
}

// 自选包没带 nginx 配置：能恢复，但必须提醒"站点绑定还得手动对一下"。
func TestBackupCheckSelectiveMissingConf(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/site1/index.php", body: "x"},
		{name: "sql/db1.sql", body: "y"},
		{name: "manifest.json", body: `{"kind":"selective"}`},
	})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "warn" {
		t.Fatalf("该判 warn，实际 %s", res.Verdict)
	}
	joined := strings.Join(res.Notes, "|")
	if !strings.Contains(joined, "nginx 配置") {
		t.Fatalf("没提醒缺配置：%s", joined)
	}
	if !strings.Contains(res.Text, "能恢复") {
		t.Fatalf("能恢复却没说：%s", res.Text)
	}
}

// 只勾了应用、没勾站点的包：不许弹「站点绑定还得手动对一下」、也不许判黄灯。
// 真机验出来的（2026-12-29）：包里只有 files/app-order 加一条应用台账，
// 体检却说"站点绑定还得手动对一下"并标黄——包里根本没有站点，应用的反代配置
// 是恢复时按台账重发的，用户照这句话去手动对纯属白折腾。
func TestBackupCheckAppOnlyNoConfWarning(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/app-order/marker.txt", body: "x"},
		{name: "manifest.json", body: `{"kind":"selective","apps":[{"name":"order","kind":"proxy","domain":"order.example.com","path":"/","target":"127.0.0.1:8080"}]}`},
	})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sites) != 0 {
		t.Fatalf("应用目录被当成站点了：%v", res.Sites)
	}
	joined := strings.Join(res.Notes, "|")
	if strings.Contains(joined, "手动对一下") {
		t.Fatalf("只有应用的包不该说站点绑定要手动对：%s", joined)
	}
	if res.Verdict != "ok" {
		t.Fatalf("只有应用的包该判 ok，实际 %s（%s）", res.Verdict, res.Text)
	}
	if !strings.Contains(res.Text, "1 个应用") {
		t.Fatalf("结论里没写带应用：%s", res.Text)
	}
}

// 旧版本包（没有清单）：认不出结构，必须提醒恢复后自己核对。
func TestBackupCheckNoManifest(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{{name: "files/site1/index.php", body: "x"}})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != "unknown" || res.Verdict != "warn" {
		t.Fatalf("该判 unknown/warn，实际 %s/%s", res.Kind, res.Verdict)
	}
	if !strings.Contains(strings.Join(res.Notes, "|"), "manifest") {
		t.Fatalf("没提醒没有清单：%v", res.Notes)
	}
}

// 传坏一半的包：gzip 头还在、内容断了，必须判死而不是"能恢复"。
func TestBackupCheckTruncated(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, fullEntries())
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw[:len(raw)/3], 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "bad" {
		t.Fatalf("断包该判 bad，实际 %s（%s）", res.Verdict, res.Text)
	}
	if !strings.Contains(res.Text, "不完整") && !strings.Contains(res.Text, "压缩格式") {
		t.Fatalf("没说清坏在哪：%s", res.Text)
	}
}

// 塞了越界路径的包：一个文件都不许动，直接拦。
func TestBackupCheckTraversal(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, []checkEntry{
		{name: "files/site1/index.php", body: "x"},
		{name: "../etc/shadow", body: "root:x"},
	})
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "bad" || !strings.Contains(res.Text, "越界") {
		t.Fatalf("越界包该判 bad，实际 %s（%s）", res.Verdict, res.Text)
	}
}

// 空包：恢复它等于把现有文件清空，必须拦住。
func TestBackupCheckEmpty(t *testing.T) {
	dir := t.TempDir()
	p := writeCheckPackage(t, dir, nil)
	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "bad" {
		t.Fatalf("空包该判 bad，实际 %s（%s）", res.Verdict, res.Text)
	}
}

// 加密包：面板自己做的包都是密文，体检必须先解密再数，结论里要说清"钥匙对得上"。
func TestBackupCheckEncrypted(t *testing.T) {
	dir := newCryptTestDir(t)
	p := filepath.Join(dir, "enc.tar.gz")
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	gz := gzip.NewWriter(&plain)
	tw := tar.NewWriter(gz)
	body := "<?php"
	hdr := &tar.Header{Name: "files/site1/index.php", Mode: 0o644, Size: int64(len(body))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	ew, err := newBackupEncWriter(out, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write(plain.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := analyzeBackupPackage(p)
	if err != nil {
		t.Fatalf("加密包该能体检：%v", err)
	}
	if !res.Encrypted {
		t.Fatal("没认出是加密包")
	}
	if res.Files != 1 || strings.Join(res.Sites, ",") != "site1" {
		t.Fatalf("解密后没数对：files=%d sites=%v", res.Files, res.Sites)
	}
	if !strings.Contains(strings.Join(res.Notes, "|"), "加密包") {
		t.Fatalf("没说清这是加密包：%v", res.Notes)
	}
}

// 钥匙没了：加密包体检要给人话，不能一句"操作失败"。
func TestBackupCheckEncryptedNoKey(t *testing.T) {
	dir := newCryptTestDir(t)
	p := filepath.Join(dir, "enc.tar.gz")
	key, err := backupKeyEnsure()
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	ew, err := newBackupEncWriter(out, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write([]byte("whatever")); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	out.Close()
	if err := os.Remove(backupKeyPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := analyzeBackupPackage(p); err == nil {
		t.Fatal("没钥匙该报错（带人话），不能装作能看")
	}
}

// 接口层：正常包返回 200 + 结论文本；SQL 文件当场说清"这不是整站包"。
func TestAPIBackupCheck(t *testing.T) {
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
		src := writeCheckPackage(t, t.TempDir(), fullEntries())
		if err := os.Rename(src, filepath.Join(backupsDir(), "bk.tar.gz")); err != nil {
			t.Fatal(err)
		}
		admin := mkUser(1, "admin", RoleAdmin)
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		db.Backups = []BackupItem{
			{ID: 1, Filename: "bk.tar.gz", Kind: "full"},
			{ID: 2, Filename: "one.sql", Kind: "dbexport"},
		}

		r := reqAs(t, admin)
		r.SetPathValue("id", "1")
		w := httptest.NewRecorder()
		apiBackupCheck(w, r)
		if w.Code != 200 {
			t.Fatalf("好的包该 200，实际 %d：%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "site1") {
			t.Fatalf("结论里没带站点信息：%s", w.Body.String())
		}

		r2 := reqAs(t, admin)
		r2.SetPathValue("id", "2")
		w2 := httptest.NewRecorder()
		apiBackupCheck(w2, r2)
		if !strings.Contains(w2.Body.String(), "不是整站包") {
			t.Fatalf("SQL 文件该说清不是整站包：%s", w2.Body.String())
		}
	})
}
