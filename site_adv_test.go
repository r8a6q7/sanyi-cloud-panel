package main

// 站点「进阶」三项（防盗链、下载限速、自定义响应头）的测试。
//
// 要守住四条：
//  1. 三项都没设时，生成的配置必须跟加这个能力之前一个字节都不差；
//  2. 设了就要真进配置，而且 80 和 443 两块都得有（只给 80 加，https 那边等于没设）；
//  3. 坏值在保存那一步就拦下来——配置是要 reload 进系统的，漏一条就是整机起不来；
//  4. 只改备注这类无关字段，不能把用户设过的进阶顺手清空。

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSiteAdvEmptyKeepsConfUntouched(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			root := t.TempDir()
			plain, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", false)
			if err != nil {
				t.Fatal(err)
			}
			withOpts, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", false, nginxOpts{})
			if err != nil {
				t.Fatal(err)
			}
			zeroAdv, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", false, nginxOpts{Adv: SiteAdv{}})
			if err != nil {
				t.Fatal(err)
			}
			if plain != withOpts || plain != zeroAdv {
				t.Fatalf("进阶什么都没设，配置却变了：\n--- 老写法 ---\n%s\n--- 带空 opts ---\n%s", plain, withOpts)
			}
			for _, bad := range []string{"valid_referers", "limit_rate", "add_header"} {
				if strings.Contains(plain, bad) {
					t.Fatalf("没设进阶却出现了 %s", bad)
				}
			}
		})
	})
}

func TestSiteAdvAppearsInBothBlocks(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			root := t.TempDir()
			putMultiCert(t, "demo.test", []string{"demo.test"})
			adv := SiteAdv{
				AntiLeech:  1,
				LeechAllow: "cdn.demo.test",
				RateKB:     512,
				Headers:    "X-Frame-Options: SAMEORIGIN\nX-Content-Type-Options: nosniff",
			}
			// 开 HTTPS + 只让 https：会生成 80 跳转块 + 443 主块，主块里必须有这三样。
			conf, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", true, nginxOpts{Adv: adv})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(conf, "valid_referers none blocked server_names cdn.demo.test www.cdn.demo.test;") {
				t.Fatalf("防盗链没写进配置，或者额外放行的域名没带上：\n%s", conf)
			}
			if !strings.Contains(conf, "limit_rate 512k;") {
				t.Fatalf("限速没写进配置：\n%s", conf)
			}
			if !strings.Contains(conf, `add_header X-Frame-Options "SAMEORIGIN" always;`) {
				t.Fatalf("第一条响应头没写进配置：\n%s", conf)
			}
			if !strings.Contains(conf, `add_header X-Content-Type-Options "nosniff" always;`) {
				t.Fatalf("第二条响应头没写进配置：\n%s", conf)
			}
			// 443 那块也得有，不然 https 下这些设置等于没开
			httpsAt := strings.Index(conf, "listen 443 ssl;")
			if httpsAt < 0 {
				t.Fatal("没生成 443 的块")
			}
			if !strings.Contains(conf[httpsAt:], "valid_referers") {
				t.Fatal("443 的块里没有防盗链：https 打开时防盗链等于没开")
			}
			if !strings.Contains(conf[httpsAt:], "limit_rate 512k;") {
				t.Fatal("443 的块里没有限速")
			}
			if !strings.Contains(conf[httpsAt:], "add_header X-Frame-Options") {
				t.Fatal("443 的块里没有响应头")
			}
		})
	})
}

// 没绑域名的站开防盗链会把自己也挡掉（referer 是 IP，认不出来），必须当场拒。
func TestSiteAdvRejectsAntiLeechWithoutDomain(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			_, _, err := siteAdvConf(SiteAdv{AntiLeech: 1}, "")
			if err == nil || !strings.Contains(err.Error(), "先绑上域名") {
				t.Fatalf("没域名开防盗链应该拒，实际：%v", err)
			}
			// 限速跟域名无关，没域名也该放行
			if _, _, err := siteAdvConf(SiteAdv{RateKB: 512}, ""); err != nil {
				t.Fatalf("没域名开限速不该被拦：%v", err)
			}
		})
	})
}

func TestSiteAdvRejectsBadValues(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			cases := []struct {
				name string
				adv  SiteAdv
				want string
			}{
				{"限速太小", SiteAdv{RateKB: 5}, "限速"},
				{"限速太大", SiteAdv{RateKB: 200000}, "限速"},
				{"响应头缺冒号", SiteAdv{Headers: "X-Frame-Options SAMEORIGIN"}, "冒号"},
				{"响应头名字带空格", SiteAdv{Headers: "X Frame: v"}, "名字"},
				{"响应头值为空", SiteAdv{Headers: "X-Frame-Options:"}, "没有值"},
				{"响应头值含分号", SiteAdv{Headers: "X-A: a;b"}, "引号、分号"},
				{"响应头值含引号", SiteAdv{Headers: `X-A: a"b`}, "引号、分号"},
				{"额外域名不对", SiteAdv{AntiLeech: 1, LeechAllow: "http://x.com"}, "额外允许的域名"},
			}
			for _, c := range cases {
				_, _, err := siteAdvConf(c.adv, "demo.test")
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("%s：应该报含「%s」的错，实际 %v", c.name, c.want, err)
				}
			}
		})
	})
}

// 只改备注：进阶三项必须原样留着，不能被"没传就清零"顺手抹掉。
func TestSiteAdvSurvivesUnrelatedEdit(t *testing.T) {
	web := testSite(t)
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })

	siteDir := filepath.Join(web, "advkeep")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{
		ID: 31, Name: "advkeep", Domain: "keep.test", RootPath: siteDir, Port: 8090, Status: 1,
		Adv: SiteAdv{AntiLeech: 1, LeechAllow: "cdn.keep.test", RateKB: 1024, Headers: "X-Robots-Tag: noindex"},
	}}

	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/31", strings.NewReader(`{"remark":"只改个备注"}`)))
	r.SetPathValue("id", "31")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("改备注没成功：%s", w.Body.String())
	}
	got := db.Sites[0].Adv
	if got.AntiLeech != 1 || got.RateKB != 1024 || got.LeechAllow != "cdn.keep.test" || got.Headers != "X-Robots-Tag: noindex" {
		t.Fatalf("只改备注，进阶却被改了：%+v", got)
	}
}

// 进阶改了要真重发配置，不然用户点完保存、页面上"已保存"，线上一查什么都没变。
func TestSiteAdvEditRepublishesConf(t *testing.T) {
	web := testSite(t)
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	// 发布链路里会问面板端口/站点端口占用，统一当"没人占"。

	siteDir := filepath.Join(web, "advpub")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 32, Name: "advpub", Domain: "pub.test", RootPath: siteDir, Port: 8091, Status: 1}}

	body := `{"adv_anti_leech":1,"adv_leech_allow":"img.pub.test","adv_rate_kb":2048,"adv_headers":"X-Frame-Options: SAMEORIGIN"}`
	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/32", strings.NewReader(body)))
	r.SetPathValue("id", "32")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)
	if !strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("设进阶没成功：%s", w.Body.String())
	}
	if db.Sites[0].Adv.RateKB != 2048 {
		t.Fatalf("进阶没进台账：%+v", db.Sites[0].Adv)
	}
	conf, err := os.ReadFile(filepath.Join(nginxConfDir(), "advpub.conf"))
	if err != nil {
		t.Fatalf("配置没写：%v", err)
	}
	for _, want := range []string{"valid_referers none blocked server_names img.pub.test www.img.pub.test;", "limit_rate 2048k;", `add_header X-Frame-Options "SAMEORIGIN" always;`} {
		if !strings.Contains(string(conf), want) {
			t.Fatalf("配置里少了 %q：\n%s", want, string(conf))
		}
	}
}

// 坏值走接口时也得拦在落账之前，台账一个字都不能动。
func TestSiteAdvBadValueRejectedBeforeSave(t *testing.T) {
	web := testSite(t)
	siteDir := filepath.Join(web, "advbad")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 33, Name: "advbad", Domain: "bad.test", RootPath: siteDir, Port: 8092, Status: 1}}

	r := withAdmin(httptest.NewRequest("PUT", "/api/sites/33", strings.NewReader(`{"adv_headers":"坏头"}`)))
	r.SetPathValue("id", "33")
	w := httptest.NewRecorder()
	apiSitesUpdate(w, r)
	if strings.Contains(w.Body.String(), `"code":0`) {
		t.Fatalf("坏的响应头居然保存成功了：%s", w.Body.String())
	}
	if db.Sites[0].Adv.Headers != "" {
		t.Fatalf("坏值被写进台账了：%+v", db.Sites[0].Adv)
	}
}
