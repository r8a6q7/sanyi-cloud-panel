package panel

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 白标是收钱的功能，验签要是漏一点，等于谁都白拿。
// 这里既钉"签对的能过"，也钉"动一个字就过不去"。

func wlTestSign(t *testing.T, priv ed25519.PrivateKey, c wlClaim) string {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("打包载荷失败：%v", err)
	}
	pb := base64.RawURLEncoding.EncodeToString(raw)
	sig := ed25519.Sign(priv, []byte("SYWL1."+pb))
	return "SYWL1." + pb + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func withWLTestKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败：%v", err)
	}
	old := wlPubKeyForTest
	wlPubKeyForTest = pub
	t.Cleanup(func() { wlPubKeyForTest = old })
	return priv
}

func TestVerifyWhiteLabel(t *testing.T) {
	priv := withWLTestKey(t)
	today := day("2026-12-17")

	good := wlTestSign(t, priv, wlClaim{V: 1, ID: "WL-1", To: "某公司", Features: []string{"whitelabel"}, Exp: "2027-12-31"})
	c, err := verifyWhiteLabel(good, today)
	if err != nil {
		t.Fatalf("自己签的却不认：%v", err)
	}
	if c.To != "某公司" || c.Exp != "2027-12-31" {
		t.Fatalf("读出来的内容不对：%+v", c)
	}

	// 改一个字符（载荷里换个字）就该过不去
	parts := strings.Split(good, ".")
	tampered := parts[0] + "." + parts[1][:len(parts[1])-2] + "AA." + parts[2]
	if _, err := verifyWhiteLabel(tampered, today); err == nil {
		t.Fatal("载荷被改了还能过，等于授权能随便改")
	}
	// 签名换掉：改签名段中间一个字符。
	// 不能拿最后两个字符做手脚——base64 末位有几位是填充位，Go 解码时不当错误，
	// 改出同一个字节串，这条用例就会偶发地"改了还能过"（实测两百次里错十二次）。
	sig := parts[2]
	mid := len(sig) / 2
	flip := byte('B')
	if sig[mid] == 'B' {
		flip = 'C'
	}
	badSig := sig[:mid] + string(flip) + sig[mid+1:]
	if _, err := verifyWhiteLabel(parts[0]+"."+parts[1]+"."+badSig, today); err == nil {
		t.Fatal("签名被改了还能过")
	}
	if badSig == sig {
		t.Fatal("签名没改动，这条用例白测")
	}
	// 别人拿另一把钥匙签的
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := verifyWhiteLabel(wlTestSign(t, otherPriv, wlClaim{V: 1, To: "假冒", Features: []string{"whitelabel"}}), today); err == nil {
		t.Fatal("别人自己签的也能过，这功能就白做了")
	}

	// 没这项权限
	noFeature := wlTestSign(t, priv, wlClaim{V: 1, To: "x", Features: []string{"other"}})
	if _, err := verifyWhiteLabel(noFeature, today); err == nil || !strings.Contains(err.Error(), "白标") {
		t.Fatalf("没有白标权限的码该拒，实际：%v", err)
	}

	// 到期：最后一天还能用，第二天不行
	exp := wlTestSign(t, priv, wlClaim{V: 1, To: "x", Features: []string{"whitelabel"}, Exp: "2026-12-17"})
	if _, err := verifyWhiteLabel(exp, day("2026-12-17")); err != nil {
		t.Fatalf("到期当天该还能用：%v", err)
	}
	if _, err := verifyWhiteLabel(exp, day("2026-12-19")); err == nil {
		t.Fatal("过期了还能用")
	}

	// 空、乱写
	for _, bad := range []string{"", "   ", "SYWL1.abc", "随便一串"} {
		if _, err := verifyWhiteLabel(bad, today); err == nil {
			t.Fatalf("%q 这种也该拒", bad)
		}
	}
}

func TestWhiteLabelBrandSwitches(t *testing.T) {
	priv := withWLTestKey(t)
	withTestDB(t, func() {
		// 没开：还是原来的名字和公司
		if got := brandName(); got != PanelName {
			t.Fatalf("没开白标却改名了：%s", got)
		}
		if got := brandCompany(); got != PanelCompany {
			t.Fatalf("没开白标公司名不对：%s", got)
		}
		if got := brandLogoURL(); got != "/static/img/logo.svg" {
			t.Fatalf("没开白标用了别的 logo：%s", got)
		}

		db.Settings[wlLicSetting] = wlTestSign(t, priv, wlClaim{V: 1, To: "某公司", Features: []string{"whitelabel"}, Exp: "2027-12-31"})
		db.Settings["wl_name"] = "某某云面板"
		db.Settings["wl_company"] = "某某科技有限公司"
		db.Settings["wl_footer"] = "服务电话 400-000-0000"
		db.Settings["wl_home"] = "https://example.com"

		if !whiteLabelOn() {
			t.Fatal("授权码是好的，却说没开")
		}
		if brandName() != "某某云面板" {
			t.Fatalf("面板名没换：%s", brandName())
		}
		if brandCompany() != "某某科技有限公司" {
			t.Fatalf("公司名没换：%s", brandCompany())
		}
		if brandFooter() != "服务电话 400-000-0000" {
			t.Fatalf("页脚没换：%s", brandFooter())
		}
		if brandHomeURL() != "https://example.com" {
			t.Fatalf("官网没换：%s", brandHomeURL())
		}

		// 公司名留空：宁可空着，也不能把作者公司名挂到别人面板上
		db.Settings["wl_company"] = ""
		if got := brandCompany(); got != "" {
			t.Fatalf("白标公司名留空时不该回退到作者公司：%q", got)
		}

		// 关掉：立刻回原样
		db.Settings[wlLicSetting] = ""
		if whiteLabelOn() {
			t.Fatal("清掉授权码还说开着")
		}
		if brandName() != PanelName {
			t.Fatalf("关掉白标后名字没回来：%s", brandName())
		}
	})
}

func TestWhiteLabelSaveNeedsLicense(t *testing.T) {
	priv := withWLTestKey(t)
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			admin := mkUser(1, "admin", RoleAdmin)
			admin.AgreedAt = "2026-12-17 10:00:00"
			db.Users = []User{admin}
			db.Settings["multi_user_enabled"] = "1"

			// 没有授权码，改不动任何东西
			r := reqAs(t, admin)
			r.Method = "POST"
			r.URL.Path = "/api/whitelabel"
			r.Body = httpBody(`{"name":"偷改的名字"}`)
			w := httptest.NewRecorder()
			apiAuth(adminOnly(apiWhiteLabelSave))(w, r)
			if w.Code == 200 && strings.Contains(w.Body.String(), `"on":true`) {
				t.Fatalf("没有授权码却开成了：%s", w.Body.String())
			}
			if db.getSetting("wl_name") == "偷改的名字" {
				t.Fatal("没授权却把名字写进台账了")
			}

			// 正经开启
			code := wlTestSign(t, priv, wlClaim{V: 1, To: "某公司", Features: []string{"whitelabel"}})
			r2 := reqAs(t, admin)
			r2.Method = "POST"
			r2.URL.Path = "/api/whitelabel"
			body, _ := json.Marshal(map[string]any{"license": code, "name": "某某云", "company": "某某公司"})
			r2.Body = httpBody(string(body))
			w2 := httptest.NewRecorder()
			apiAuth(adminOnly(apiWhiteLabelSave))(w2, r2)
			if w2.Code != 200 || !strings.Contains(w2.Body.String(), `"on":true`) {
				t.Fatalf("好码开不了：%d %s", w2.Code, w2.Body.String())
			}
			if brandName() != "某某云" {
				t.Fatalf("开了白标名字没生效：%s", brandName())
			}

			// 只改资料、不带 license：授权码不能被冲掉
			r3 := reqAs(t, admin)
			r3.Method = "POST"
			r3.URL.Path = "/api/whitelabel"
			r3.Body = httpBody(`{"company":"新公司名"}`)
			w3 := httptest.NewRecorder()
			apiAuth(adminOnly(apiWhiteLabelSave))(w3, r3)
			if !whiteLabelOn() {
				t.Fatal("只改公司名就把白标关了")
			}
			if brandCompany() != "新公司名" {
				t.Fatalf("公司名没改上：%s", brandCompany())
			}

			// 带空 license：关掉
			r4 := reqAs(t, admin)
			r4.Method = "POST"
			r4.URL.Path = "/api/whitelabel"
			r4.Body = httpBody(`{"license":""}`)
			w4 := httptest.NewRecorder()
			apiAuth(adminOnly(apiWhiteLabelSave))(w4, r4)
			if whiteLabelOn() {
				t.Fatal("传了空授权码却没关掉")
			}
		})
	})
}

// 白标没开的时候，logo 接口一个字节都不给。
func TestBrandLogoBlockedWhenOff(t *testing.T) {
	withTestDB(t, func() {
		w := httptest.NewRecorder()
		handleBrandLogo(w, httptest.NewRequest("GET", "/brand/logo", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("没开白标却给了 logo：%d", w.Code)
		}
	})
}

// 改了名字，页面标题和页脚要真的跟着变。
func TestWhiteLabelShowsOnPages(t *testing.T) {
	priv := withWLTestKey(t)
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		admin.AgreedAt = "2026-12-17 10:00:00"
		db.Users = []User{admin}
		db.Settings["multi_user_enabled"] = "1"
		db.Settings[wlLicSetting] = wlTestSign(t, priv, wlClaim{V: 1, To: "某公司", Features: []string{"whitelabel"}, Exp: "2027-12-31"})
		db.Settings["wl_name"] = "某某云面板"
		db.Settings["wl_company"] = "某某科技有限公司"
		db.Settings["wl_footer"] = "服务电话 400-000-0000"

		w := httptest.NewRecorder()
		pageAuth(handleDashboard)(w, reqAs(t, admin))
		if w.Code != 200 {
			t.Fatalf("仪表盘打开失败：%d", w.Code)
		}
		html := w.Body.String()
		if !strings.Contains(html, "某某云面板") {
			t.Fatal("页面标题/侧栏没换成新面板名")
		}
		if strings.Contains(html, "三亿控云") {
			t.Fatal("白标开了，页面里还留着“三亿控云”字样")
		}
		if !strings.Contains(html, "某某科技有限公司") {
			t.Fatal("页脚没换成新公司名")
		}
		if strings.Contains(html, "泗水县亿晨信息科技工作室") {
			t.Fatal("白标开了，页脚还挂着作者的公司名")
		}
		if !strings.Contains(html, "服务电话 400-000-0000") {
			t.Fatal("页脚那一行没显示")
		}
		// 协议行只在没白标时出现
		if strings.Contains(html, "AGPLv3 协议开源") {
			t.Fatal("白标面板上还挂着上游的协议行")
		}
	})
}

func httpBody(s string) *nopCloser {
	return &nopCloser{strings.NewReader(s)}
}

type nopCloser struct{ *strings.Reader }

func (n *nopCloser) Close() error { return nil }

var _ = time.Now
