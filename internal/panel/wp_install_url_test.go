package panel

import "testing"

// 装 WordPress 写进库里的地址要跟着站点走：开了「只让 https」就必须记 https。
// 记成 http 的话，装完第一次打开就被 301 甩回 http，后台还会因为地址对不上连不上。
func TestWPInstallTargetURLFollowsForceHTTPS(t *testing.T) {
	testSite(t)
	db.Sites = []Site{{ID: 7, Name: "w1", Domain: "a.com", Port: 8081, Status: 1, ForceHTTPS: 1}}
	if got := wpInstallTargetURL(7, "a.com:8081"); got != "https://a.com:8081" {
		t.Fatalf("开了只让 https，该记 https 地址：%q", got)
	}
	db.Sites[0].ForceHTTPS = 0
	if got := wpInstallTargetURL(7, "a.com:8081"); got != "http://a.com:8081" {
		t.Fatalf("没开只让 https、也没有证书，该记 http 地址：%q", got)
	}
	// 台账里找不到这个站时不能瞎猜 https
	if got := wpInstallTargetURL(999, "x.com"); got != "http://x.com" {
		t.Fatalf("找不到站该按 http 给：%q", got)
	}
}

func TestWPInstallSiteURLPrefersExplicitURL(t *testing.T) {
	if got := wpInstallSiteURL(WordPressOptions{SiteDomain: "a.com:8081"}); got != "http://a.com:8081" {
		t.Fatalf("没给完整地址时该按老规矩拼 http：%q", got)
	}
	if got := wpInstallSiteURL(WordPressOptions{SiteDomain: "a.com", SiteURL: "https://a.com"}); got != "https://a.com" {
		t.Fatalf("给了完整地址就该照用：%q", got)
	}
	if got := wpInstallSiteURL(WordPressOptions{SiteDomain: "a.com", SiteURL: "   "}); got != "http://a.com" {
		t.Fatalf("只填空白也该回退成 http：%q", got)
	}
}
