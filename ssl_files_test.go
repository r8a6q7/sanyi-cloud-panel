package main

// 证书台账 vs 磁盘。台账上还挂着"有效"、磁盘上的证书文件却没了，
// 是那种"面板看着一切正常、站点其实全打不开"的事故：
// nginx 找不到证书文件，整份配置验不过，reload 直接失败。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSSLListMarksMissingFiles(t *testing.T) {
	withTestStore(t)
	dir := t.TempDir()
	cert := filepath.Join(dir, "fullchain.pem")
	key := filepath.Join(dir, "privkey.pem")
	if err := os.WriteFile(cert, []byte("cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}

	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	db.Certs = []SSLCert{
		{ID: 1, Domain: "here.com", Status: "valid", CertPath: cert, KeyPath: key},
		{ID: 2, Domain: "gone.com", Status: "valid",
			CertPath: filepath.Join(dir, "gone.pem"), KeyPath: filepath.Join(dir, "gone.key")},
		{ID: 3, Domain: "nopath.com", Status: "valid"},
	}

	r := withSession(httptest.NewRequest(http.MethodGet, "/api/ssl", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	apiSSLList(w, r)

	var resp struct {
		Code int       `json:"code"`
		Data []SSLCert `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if resp.Code != 0 || len(resp.Data) != 3 {
		t.Fatalf("列表该有 3 条，实际 code=%d n=%d body=%s", resp.Code, len(resp.Data), w.Body.String())
	}
	byID := map[int]SSLCert{}
	for _, c := range resp.Data {
		byID[c.ID] = c
	}
	if byID[1].FileGone {
		t.Fatalf("文件都在的证书不该标「文件不在了」")
	}
	if !byID[2].FileGone {
		t.Fatalf("磁盘上没有证书文件的必须标出来，否则页面显示「有效」而站点其实打不开")
	}
	if !byID[3].FileGone {
		t.Fatalf("台账里连路径都没有的，也算用不了")
	}
	// 标出来的是现场算的，不许写进台账：下次文件恢复了就该回到正常
	for _, c := range db.Certs {
		if c.FileGone {
			t.Fatalf("file_gone 是现场判断，不能落到台账里（ID %d 被写脏了）", c.ID)
		}
	}
}
