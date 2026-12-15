package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 真连本机 nginx 的联调（临时文件，验证完就删）。
// 起法：先起一个临时 nginx（监听 127.0.0.1:18091，root 指到 /tmp/ngx-live/www/s1，
// server_name s1.test），然后 SANYI_LIVE_NGINX=1 go test -run TestLiveDeployAgainstRealNginx。
// 平时不带这个环境变量，它自己跳过，不影响正常测试。
func TestLiveDeployAgainstRealNginx(t *testing.T) {
	if os.Getenv("SANYI_LIVE_NGINX") != "1" {
		t.Skip("不跑真机联调")
	}
	base := "/tmp/ngx-live"
	NginxWebRoot = filepath.Join(base, "www")
	DataDir = filepath.Join(base, "data")
	os.MkdirAll(DataDir, 0o700)
	guardStore(t, map[string]string{})
	db.Sites = []Site{{
		ID: 1, Name: "s1", Domain: "s1.test", RootPath: filepath.Join(NginxWebRoot, "s1"),
		Port: 18091, Status: 1,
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

	old := aiRollbacks.list(site.ID)
	if len(old) != 1 {
		t.Fatalf("没留下回滚版本：%d", len(old))
	}
	// 回滚一次，看真机能不能换回老首页
	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Kind: "rollback", Status: aiStQueued,
		BackupID: old[0].ID, RestoreFrom: old[0].Dir, CreatedAt: now()}
	aiDeploys.put(rec)
	rb := aiRunRollback(rec, site, filepath.Join(filepath.Dir(site.RootPath), old[0].Dir))
	t.Logf("回滚状态=%s 错误=%s 说明=%s", rb.Status, rb.Error, rb.Message)
	if rb.Status != aiStSucceeded {
		t.Fatalf("真机回滚没过：%s / %s", rb.Error, rb.Message)
	}
}
