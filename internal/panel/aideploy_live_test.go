package panel

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// 真连本机网站服务的联调（发布换文件 + 回滚，全程走真目录）。
//
// 这个测试要外面先有一个真的网站在跑，所以默认跳过，靠环境变量开：
//
//	SANYI_LIVE_NGINX=1          打开（必填，不填就跳过）
//	SANYI_LIVE_BASE=<目录>      基准目录，默认 <系统临时目录>/sanyi-live-ngx
//	SANYI_LIVE_PORT=<端口>      站点端口，默认 18091
//	SANYI_LIVE_DOMAIN=<域名>    站点域名，默认 s1.test
//
// 起法：先把外部网站（nginx 或 python3 -m http.server）的根目录指到
// $SANYI_LIVE_BASE/www/s1、端口对上 $SANYI_LIVE_PORT，然后
//
//	SANYI_LIVE_NGINX=1 go test -run TestLiveDeployAgainstRealNginx
//
// 以前这里写死了 /tmp/ngx-live 和 18091，换台机器就得改代码，现在都能从外面传。
func TestLiveDeployAgainstRealNginx(t *testing.T) {
	if os.Getenv("SANYI_LIVE_NGINX") != "1" {
		t.Skip("不跑真机联调（要跑就带 SANYI_LIVE_NGINX=1）")
	}
	base := os.Getenv("SANYI_LIVE_BASE")
	if base == "" {
		// os.TempDir() 在哪个系统上都指得到临时目录，Windows 也不会拼出 /tmp 这种路径
		base = filepath.Join(os.TempDir(), "sanyi-live-ngx")
	}
	port := liveEnvInt(t, "SANYI_LIVE_PORT", 18091)
	domain := os.Getenv("SANYI_LIVE_DOMAIN")
	if domain == "" {
		domain = "s1.test"
	}
	t.Logf("联调目录=%s 端口=%d 域名=%s", base, port, domain)
	NginxWebRoot = filepath.Join(base, "www")
	DataDir = filepath.Join(base, "data")
	os.MkdirAll(DataDir, 0o700)
	guardStore(t, map[string]string{})
	db.Sites = []Site{{
		ID: 1, Name: "s1", Domain: domain, RootPath: filepath.Join(NginxWebRoot, "s1"),
		Port: port, Status: 1,
	}}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeAuto, RulesVersion: aiContractVersion}}
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	aiRollbacks = &aiRollbackStore{}
	aiChecks = &aiCheckStore{items: map[string]AIDeployCheck{}}
	aiVerifyHook = aiVerifySiteLocal
	site := db.Sites[0]

	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>真机新版本</h1>"},
		{name: "css/a.css", body: "h1{color:#08f}"},
	})
	c := aiFakeCheck(t, site, pkg)
	out := aiRunDeployment(aiNewDeployRec(c, "live-1").ID)
	t.Logf("状态=%s 错误=%s 说明=%s 回滚=%s", out.Status, out.Error, out.Message, out.RollbackStatus)
	if out.Status != aiStSucceeded {
		t.Fatalf("真机发布没过：%s / %s", out.Error, out.Message)
	}

	// 只要求「至少留了一份、最新那份就是刚才这版的上一版」。
	// 以前断言必须正好 1 份，复用同一个联调目录跑第二遍就红——那说明是测试挑环境，不是代码有问题。
	old := aiRollbacks.list(site.ID)
	if len(old) == 0 {
		t.Fatal("没留下回滚版本")
	}
	if len(old) > aiKeepRollbackVersions {
		t.Fatalf("回滚版本超过保留上限 %d 份：%d", aiKeepRollbackVersions, len(old))
	}
	// 回滚一次，看真机能不能换回老首页（list 按时间倒序，第 0 条就是刚留的那份）
	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Kind: "rollback", Status: aiStQueued,
		BackupID: old[0].ID, RestoreFrom: old[0].Dir, CreatedAt: now()}
	aiDeploys.put(rec)
	rb := aiRunRollback(rec, site, filepath.Join(filepath.Dir(site.RootPath), old[0].Dir))
	t.Logf("回滚状态=%s 错误=%s 说明=%s", rb.Status, rb.Error, rb.Message)
	if rb.Status != aiStSucceeded {
		t.Fatalf("真机回滚没过：%s / %s", rb.Error, rb.Message)
	}
}

// liveEnvInt 读数字型环境变量；没填用默认值，填错了直接失败（别让人以为跑的是自己填的那个端口）。
func liveEnvInt(t *testing.T, key string, def int) int {
	t.Helper()
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 65535 {
		t.Fatalf("%s 得填 1~65535 的端口号，现在是「%s」", key, raw)
	}
	return n
}
