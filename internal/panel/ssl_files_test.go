package panel

// 证书台账 vs 磁盘。台账上还挂着"有效"、磁盘上的证书文件却没了，
// 是那种"面板看着一切正常、站点其实全打不开"的事故：
// nginx 找不到证书文件，整份配置验不过，reload 直接失败。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// 页面渲染也只能看、不能写台账。管理员那条路 visibleCerts / visibleSites
// 递出来的就是 db.Certs / db.Sites 本体，页面代码里往字段上写字，
// 等于"打开一次页面、台账被顺手改一遍"。
func TestHandleSSLDoesNotTouchLedger(t *testing.T) {
	withTestStore(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	db.Certs = []SSLCert{{
		ID: 1, Domain: "xn--fiqs8s", Status: "valid",
		Domains: []string{"xn--fiqs8s", "www.xn--fiqs8s"},
	}}
	r := withSession(httptest.NewRequest(http.MethodGet, "/ssl", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	handleSSL(w, r)

	got := db.Certs[0].Domains
	if len(got) != 2 || got[0] != "xn--fiqs8s" {
		t.Fatalf("台账里的域名字段被页面改写了：%v（页面要的是中文，台账必须留 ASCII）", got)
	}
	if db.Certs[0].DomainCN != "" {
		t.Fatalf("页面用的中文域名被写回台账了：%q", db.Certs[0].DomainCN)
	}
}

// 统计卡片也不能虚报：文件不在的那张不许算进"有效"。
func TestHandleSSLCountExcludesGoneFiles(t *testing.T) {
	withTestStore(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	dir := t.TempDir()
	cert := filepath.Join(dir, "c.pem")
	key := filepath.Join(dir, "k.pem")
	for _, f := range []string{cert, key} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db.Certs = []SSLCert{
		{ID: 1, Domain: "ok.com", Status: "valid", CertPath: cert, KeyPath: key},
		{ID: 2, Domain: "gone.com", Status: "valid",
			CertPath: filepath.Join(dir, "nope.pem"), KeyPath: filepath.Join(dir, "nope.key")},
	}
	r := withSession(httptest.NewRequest(http.MethodGet, "/ssl", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	handleSSL(w, r)

	body := w.Body.String()
	if !strings.Contains(body, "另有 1 张的证书文件不在服务器上") {
		t.Fatalf("文件缺失的张数该在卡片上说出来，实际页面里没有这句话")
	}
}

func TestHandleSitesDoesNotTouchLedger(t *testing.T) {
	withTestStore(t)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	db.Sites = []Site{{ID: 1, Name: "iso", Domain: "iso.local", Status: 1, Isolated: 1, PHPEnabled: 1}}
	r := withSession(httptest.NewRequest(http.MethodGet, "/sites", nil),
		&Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()
	handleSites(w, r)

	// 机器上没有这个站的池，页面上要显示成"没隔离"（这是对的）；
	// 但台账里那句"独立运行"不能被页面抹掉，否则下次重建池的入口就没了。
	if db.Sites[0].Isolated != 1 {
		t.Fatalf("台账里的独立运行标记被页面改掉了（Isolated=%d）", db.Sites[0].Isolated)
	}
}

// 老版本打开一次证书页会把中文域名写进台账。加载时统一转回 ASCII，
// 否则配置里的 server_name、按证书改台账全都对不上，页面上还看着正常。
func TestNormalizeCertDomains(t *testing.T) {
	s := &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	s.Certs = []SSLCert{
		{ID: 1, Domain: "xn--fiqs8s", Domains: []string{"测试.中国", "www.测试.中国"}},
		{ID: 2, Domain: "Plain.COM", Domains: []string{"plain.com", "PLAIN.com"}},
	}
	s.normalizeCertDomains()

	if s.Certs[0].Domains[0] != "xn--0zwm56d.xn--fiqs8s" {
		t.Fatalf("中文域名该转成 xn-- 形态，实际 %q", s.Certs[0].Domains[0])
	}
	if s.Certs[1].Domain != "plain.com" {
		t.Fatalf("大小写该统一成小写，实际 %q", s.Certs[1].Domain)
	}
	if len(s.Certs[1].Domains) != 1 {
		t.Fatalf("同一个名字写两遍该去重，实际 %v", s.Certs[1].Domains)
	}
}
