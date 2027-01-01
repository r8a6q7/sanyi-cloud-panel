package panel

// 站点「进阶」三项（防盗链、下载限速、自定义响应头）的测试。
//
// 要守住四条：
//  1. 三项都没设时，生成的配置必须跟加这个能力之前一个字节都不差；
//  2. 设了就要真进配置，而且 80 和 443 两块都得有（只给 80 加，https 那边等于没设）；
//  3. 坏值在保存那一步就拦下来——配置是要 reload 进系统的，漏一条就是整机起不来；
//  4. 只改备注这类无关字段，不能把用户设过的进阶顺手清空。

import (
	"encoding/json"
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

// ---- 自定义伪静态规则 ----

// 合法的 rewrite / return 要真进 server 块，80 和 443 都得有。
func TestSiteAdvRewriteGoesIntoBothBlocks(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Certs = nil
			root := t.TempDir()
			putMultiCert(t, "demo.test", []string{"demo.test"})
			adv := SiteAdv{Rewrite: "rewrite ^/old/(.*)$ /new/$1 permanent;\nreturn 301 https://new.test$request_uri;"}
			conf, err := renderNginxConf("demo", "demo.test", root, 80, 0, "", false, nginxOpts{Adv: adv})
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(conf, "rewrite ^/old/(.*)$ /new/$1 permanent;"); n != 2 {
				t.Fatalf("rewrite 规则应该 80 和 443 各一份，实际 %d 份：\n%s", n, conf)
			}
			if n := strings.Count(conf, "return 301 https://new.test$request_uri;"); n != 2 {
				t.Fatalf("return 规则应该 80 和 443 各一份，实际 %d 份：\n%s", n, conf)
			}
			// 规则要排在 location / 之前（server 级），否则被 location 抢走就不生效。
			if strings.Index(conf, "rewrite ^/old/") > strings.Index(conf, "location / {") {
				t.Fatalf("伪静态规则排到 location / 后面去了：\n%s", conf)
			}
		})
	})
}

// 只写「rewrite 旧 新」没带标志时补 last：不补的话 nginx 重写到报循环，页面直接 500。
func TestSiteAdvRewriteAddsLastFlag(t *testing.T) {
	frag, err := siteAdvRewrite("rewrite ^/a$ /b;")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(frag, "rewrite ^/a$ /b last;") {
		t.Fatalf("没补 last：%q", frag)
	}
}

// 各种写错的都要当场说人话，不能等 reload 时整机 nginx -t 失败。
func TestSiteAdvRewriteRejectsBadInput(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"rewrite ^/a$ /b permanent", "分号"},
		{"if ($host = a.test) { return 301; }", "花括号"},
		{"location /x { }", "花括号"},
		{"proxy_pass http://127.0.0.1:8080;", "只认 rewrite 和 return"},
		{"rewrite ^/a$ /b wrongflag;", "只能是 last、break、redirect、permanent"},
		{"return 30x /x;", "三位状态码"},
		{"rewrite ^/a$;", "rewrite 不完整"},
		{"rewrite ^/a$ \"/b\" permanent;", "引号"},
		{"rewrite ^/a$ /b permanent; # 注释", "井号"},
		{strings.Repeat("rewrite ^/a$ /b permanent;\n", 21), "最多 20 行"},
		{"rewrite ^/" + strings.Repeat("a", 600) + "$ /b permanent;", "太长了"},
	}
	for _, c := range cases {
		_, err := siteAdvRewrite(c.in)
		if err == nil {
			t.Fatalf("这个居然过了：%q", c.in)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("报错没说到点子上（要含 %q）：%v", c.want, err)
		}
	}
}

// 走接口时坏规则不能落账，好规则要落账并进配置。
func TestSiteAdvRewriteThroughAPI(t *testing.T) {
	web := testSite(t)
	// 发布链路里会真去跑 nginx -t；测试机上没有那套配置，统一当"通过"。
	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })
	oldListen := portListeningFn
	portListeningFn = func(p int) bool { return false }
	t.Cleanup(func() { portListeningFn = oldListen })
	siteDir := filepath.Join(web, "advrw")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 34, Name: "advrw", Domain: "rw.test", RootPath: siteDir, Port: 8093, Status: 1}}

	send := func(body string) string {
		r := withAdmin(httptest.NewRequest("PUT", "/api/sites/34", strings.NewReader(body)))
		r.SetPathValue("id", "34")
		w := httptest.NewRecorder()
		apiSitesUpdate(w, r)
		return w.Body.String()
	}
	if got := send(`{"adv_rewrite":"location /x { }"}`); !strings.Contains(got, `"code":1`) {
		t.Fatalf("坏规则居然过了：%s", got)
	}
	if db.Sites[0].Adv.Rewrite != "" {
		t.Fatalf("坏规则进了台账：%+v", db.Sites[0].Adv)
	}
	if got := send(`{"adv_rewrite":"rewrite ^/p/([0-9]+)$ /post?id=$1 last;"}`); !strings.Contains(got, `"code":0`) {
		t.Fatalf("好规则没存上：%s", got)
	}
	if !strings.Contains(db.Sites[0].Adv.Rewrite, "post?id=$1") {
		t.Fatalf("台账里没有规则：%+v", db.Sites[0].Adv)
	}
	conf, err := os.ReadFile(filepath.Join(nginxConfDir(), "advrw.conf"))
	if err != nil {
		t.Fatalf("配置没写：%v", err)
	}
	if !strings.Contains(string(conf), `rewrite ^/p/([0-9]+)$ /post?id=$1 last;`) {
		t.Fatalf("配置里没有伪静态规则：\n%s", string(conf))
	}
	if !strings.Contains(siteAdvSummary(SiteAdv{Rewrite: "rewrite ^/a$ /b permanent;"}), "伪静态规则 1 条") {
		t.Fatalf("摘要没提伪静态：%q", siteAdvSummary(SiteAdv{Rewrite: "rewrite ^/a$ /b permanent;"}))
	}
}

// 备份清单里要带走这四项：搬站、恢复都要按台账重建配置，
// 清单里丢了就等于用户搬完发现规则没了。
func TestSiteAdvBackupManifestRoundTrip(t *testing.T) {
	adv := SiteAdv{
		AntiLeech:  1,
		LeechAllow: "cdn.demo.test",
		RateKB:     512,
		Headers:    "X-Frame-Options: SAMEORIGIN",
		Rewrite:    "rewrite ^/old/(.*)$ /new/$1 permanent;",
	}
	b, err := json.Marshal(manifestSite{Name: "demo", Domain: "demo.test", Adv: adv})
	if err != nil {
		t.Fatal(err)
	}
	var back manifestSite
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Adv != adv {
		t.Fatalf("清单往返丢了设置：%+v", back.Adv)
	}
	// 老包（当年还没这四项）里没有 adv 这段，读出来必须是零值：
	// 零值不往配置里加任何东西，老包导过来不会凭空多出一段。
	var old manifestSite
	if err := json.Unmarshal([]byte(`{"name":"old","domain":"old.test","port":80}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Adv != (SiteAdv{}) {
		t.Fatalf("老包读出来不是零值：%+v", old.Adv)
	}
	if head, loc, err := siteAdvConf(old.Adv, "old.test"); err != nil || head != "" || loc != "" {
		t.Fatalf("零值不该生成片段：%q %q %v", head, loc, err)
	}
}
