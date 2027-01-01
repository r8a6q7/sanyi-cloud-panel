// 按人限量：站数、空间、流量。
//
// 这几条测的是「有没有拦住」和「有没有误伤」两件事，同等重要：
//   - 站点管理员到顶了要拒绝，而且拒绝的时候盘上不能留半截文件；
//   - 管理员、没设上限的老账号、没主人的目录，一律照旧放行；
//   - 流量只报不拦，不能因为超了就把人家的站掐了。
package panel

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// quotaEnv 一台站 + 一个站点管理员，额度由参数给。
func quotaEnv(t *testing.T, q tenantQuota) (root string, site Site, u User) {
	t.Helper()
	oldRoot := NginxWebRoot
	NginxWebRoot = t.TempDir()
	t.Cleanup(func() { NginxWebRoot = oldRoot })

	u = mkUser(5, "boss", RoleSite)
	u.QuotaSites, u.QuotaDiskMB, u.QuotaTrafficGB = q.Sites, q.DiskMB, q.TrafficGB
	db.Users = []User{u}

	site = mkSite(7, u.ID, "qsite")
	site.RootPath = filepath.Join(NginxWebRoot, "qsite")
	if err := os.MkdirAll(site.RootPath, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{site}
	quotaDiskInvalidate(u.ID)
	return site.RootPath, site, u
}

func TestQuotaSiteLimit(t *testing.T) {
	withTestDB(t, func() {
		_, site, u := quotaEnv(t, tenantQuota{Sites: 1})
		if why := quotaSiteRefusal(u.ID); why == "" {
			t.Fatal("已经 1 个站、上限 1 个，应该拒绝")
		} else if !strings.Contains(why, "最多 1 个网站") {
			t.Fatalf("提示要说明上限，实际：%s", why)
		}
		// 把站挪走（改归属），就该放行了
		db.Sites[0].OwnerID = 0
		if why := quotaSiteRefusal(u.ID); why != "" {
			t.Fatalf("名下没站了就该能建，实际：%s", why)
		}
		_ = site
	})
}

func TestQuotaZeroMeansUnlimited(t *testing.T) {
	withTestDB(t, func() {
		root, _, u := quotaEnv(t, tenantQuota{})
		if why := quotaSiteRefusal(u.ID); why != "" {
			t.Fatalf("0 应该是不限，建站不该被拦：%s", why)
		}
		big := filepath.Join(root, "big.bin")
		if why := quotaDiskRefusal(big, 10<<30); why != "" {
			t.Fatalf("0 应该是不限，写多大都不该拦：%s", why)
		}
	})
}

func TestQuotaDiskCountsFilesAndRespectsLimit(t *testing.T) {
	withTestDB(t, func() {
		root, _, u := quotaEnv(t, tenantQuota{DiskMB: 1}) // 1MB
		// 先放 700KB
		if err := os.WriteFile(filepath.Join(root, "a.bin"), make([]byte, 700<<10), 0o644); err != nil {
			t.Fatal(err)
		}
		quotaDiskInvalidate(u.ID)
		if why := quotaDiskRefusal(filepath.Join(root, "b.bin"), 100<<10); why != "" {
			t.Fatalf("700K+100K 没到 1M，不该拦：%s", why)
		}
		if why := quotaDiskRefusal(filepath.Join(root, "b.bin"), 400<<10); why == "" {
			t.Fatal("700K+400K 超了 1M，应该拦")
		} else if !strings.Contains(why, "网站空间") {
			t.Fatalf("提示要说清是空间不够，实际：%s", why)
		}
	})
}

func TestQuotaDiskIgnoresAdminAndOwnerless(t *testing.T) {
	withTestDB(t, func() {
		root, _, _ := quotaEnv(t, tenantQuota{DiskMB: 1})
		// 站改成没主人：不受限（管理员的地盘）
		db.Sites[0].OwnerID = 0
		if why := quotaDiskRefusal(filepath.Join(root, "x"), 100<<20); why != "" {
			t.Fatalf("没主人的目录不该按谁的额度卡：%s", why)
		}
		// 管理员账号自己有额度也不生效（管理员是机器的主人）
		admin := mkUser(1, "admin", RoleAdmin)
		admin.QuotaDiskMB = 1
		db.Users = append(db.Users, admin)
		db.Sites[0].OwnerID = admin.ID
		if why := quotaDiskRefusal(filepath.Join(root, "x"), 100<<20); why != "" {
			t.Fatalf("管理员不该被自己的额度卡住：%s", why)
		}
	})
}

// 上传超额度：当场拒，盘上不能留半截文件。
func TestQuotaUploadRefusedNoHalfFile(t *testing.T) {
	withTestDB(t, func() {
		root, site, u := quotaEnv(t, tenantQuota{DiskMB: 1})
		// 先占掉 900KB，只剩 100KB
		if err := os.WriteFile(filepath.Join(root, "used.bin"), make([]byte, 900<<10), 0o644); err != nil {
			t.Fatal(err)
		}
		quotaDiskInvalidate(u.ID)

		// 传一个 300KB 的文本文件（非图片音频，走合计上限那条）
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("path", "")
		fw, _ := mw.CreateFormFile("file", "toobig.txt")
		_, _ = fw.Write(bytes.Repeat([]byte("a"), 300<<10))
		_ = mw.Close()
		r := httptest.NewRequest("POST", "/api/files/upload?site="+itoa(site.ID), &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r = r.WithContext(context.WithValue(r.Context(), sessKey,
			&Session{UID: u.ID, Username: u.Username, Role: u.Role}))
		w := httptest.NewRecorder()
		apiFilesUpload(w, r)

		body := w.Body.String()
		var resp struct {
			Code int             `json:"code"`
			Msg  string          `json:"msg"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("返回的不是 JSON：%s", body)
		}
		// 一个都没传成时，原因在 msg 里（"都没传成：…"）；部分成功才进 data.skipped。
		if !strings.Contains(body, "空间") {
			t.Fatalf("该因为空间不够被拒，实际：%s", body)
		}
		if _, err := os.Stat(filepath.Join(root, "toobig.txt")); err == nil {
			t.Fatal("被拒的文件不该留在盘上（半截文件会白占空间）")
		}
	})
}

// 解压超额度：先拒，目标目录一个字节不动。
func TestQuotaUnzipRefusedBeforeWriting(t *testing.T) {
	withTestDB(t, func() {
		root, _, u := quotaEnv(t, tenantQuota{DiskMB: 1})
		// 打个 400KB 的包（解开也是 400KB），再先把空间占到只剩 100KB
		var zbuf bytes.Buffer
		zw := zip.NewWriter(&zbuf)
		f, _ := zw.Create("payload.txt")
		_, _ = f.Write(bytes.Repeat([]byte("x"), 400<<10))
		_ = zw.Close()
		if err := os.WriteFile(filepath.Join(root, "pkg.zip"), zbuf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "used.bin"), make([]byte, 900<<10), 0o644); err != nil {
			t.Fatal(err)
		}
		quotaDiskInvalidate(u.ID)

		body, _ := json.Marshal(map[string]any{"path": "pkg.zip", "mode": "folder"})
		r := httptest.NewRequest("POST", "/api/files/unzip?site="+itoa(db.Sites[0].ID), bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(context.WithValue(r.Context(), sessKey,
			&Session{UID: u.ID, Username: u.Username, Role: u.Role}))
		w := httptest.NewRecorder()
		apiFilesUnzip(w, r)

		if !strings.Contains(w.Body.String(), "空间") {
			t.Fatalf("该因为空间不够被拒，实际：%s", w.Body.String())
		}
		if _, err := os.Stat(filepath.Join(root, "pkg")); err == nil {
			t.Fatal("被拒之后不该留下解压出来的文件夹")
		}
	})
}

// 解压大小估不出来时不能误拒：坏包该由真正的解压去报错。
func TestQuotaArchiveSizeUnknownIsZero(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.zip")
	if err := os.WriteFile(bad, []byte("这不是 zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := archiveUncompressedSize("zip", bad); n != 0 {
		t.Fatalf("坏包应该估不出来（0），实际 %d", n)
	}
}

// 流量只报不拦：超了也要能在页面看到，但没有任何函数会因此拒写。
func TestQuotaTrafficOnlyReports(t *testing.T) {
	withTestDB(t, func() {
		_, _, u := quotaEnv(t, tenantQuota{TrafficGB: 1})
		oldData := DataDir
		DataDir = t.TempDir()
		t.Cleanup(func() {
			DataDir = oldData
			trafficMu.Lock()
			trafficCur = nil
			trafficMu.Unlock()
		})

		trafficMu.Lock()
		month := now()
		if len(month) >= 7 {
			month = month[:7]
		}
		st := newTrafficState(month)
		st.Sites["qsite"] = &siteTraffic{Bytes: 2 << 30} // 2GB，超 1GB 上限
		trafficCur = st
		trafficMu.Unlock()

		if got := tenantTrafficUsed(u.ID); got != 2<<30 {
			t.Fatalf("该读出 2GB 用量，实际 %d", got)
		}
		v := quotaView(&u)
		if over, _ := v["traffic_over"].(bool); !over {
			t.Fatalf("超了要在视图里标出来：%+v", v)
		}
		// 没有任何"因为流量超了而拒绝"的入口：写盘只看空间
		if why := quotaDiskRefusal(filepath.Join(db.Sites[0].RootPath, "a"), 1<<10); why != "" {
			t.Fatalf("流量超了不该拦写文件：%s", why)
		}
	})
}
