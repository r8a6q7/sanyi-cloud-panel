package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// setupAIPerm 造两个账号两个站：管理员 admin、站点管理员 laoban；
// mysite 归 laoban，other 归管理员（OwnerID=0）。
func setupAIPerm(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldData, oldPath, oldDB := DataDir, DBPath, db
	DataDir = dir
	DBPath = filepath.Join(dir, "store.json")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	db.Users = []User{
		{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1},
		{ID: 2, Username: "laoban", Role: RoleSite, Status: 1},
	}
	db.Sites = []Site{
		{ID: 10, Name: "mysite", OwnerID: 2, Status: 1},
		{ID: 11, Name: "other", OwnerID: 0, Status: 1},
	}
	t.Cleanup(func() { DataDir, DBPath, db = oldData, oldPath, oldDB })
}

func reqAsSiteAdmin() *http.Request {
	r := httptest.NewRequest("POST", "/api/sites/10/ai/checks", nil)
	return withSession(r, &Session{UID: 2, Username: "laoban", Role: RoleSite})
}

func reqAsAdmin() *http.Request {
	r := httptest.NewRequest("POST", "/api/sites/11/ai/checks", nil)
	return withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
}

// 站点管理员登录进来，只能碰自己名下的站。
func TestAIRequireTokenSiteByOwner(t *testing.T) {
	setupAIPerm(t)
	r := reqAsSiteAdmin()

	if issue := aiRequireTokenSite(r, 10); issue != nil {
		t.Fatalf("自己名下的站不该拦，却报了：%s", issue.Msg)
	}

	issue := aiRequireTokenSite(r, 11)
	if issue == nil {
		t.Fatal("别人的站必须拦住")
	}
	if issue.Error != "SITE_FORBIDDEN" {
		t.Fatalf("错误码不对，应该是 SITE_FORBIDDEN，实际 %s", issue.Error)
	}
	if issue.Msg == "" || issue.Action == "" {
		t.Fatal("拦下来要给人话，说明白为什么、该怎么办")
	}

	if issue := aiRequireTokenSite(r, 999); issue == nil {
		t.Fatal("不存在的站也要拦")
	}
}

// 管理员还是随便发。
func TestAIRequireTokenSiteAdminPass(t *testing.T) {
	setupAIPerm(t)
	if issue := aiRequireTokenSite(reqAsAdmin(), 11); issue != nil {
		t.Fatalf("管理员不该被拦：%s", issue.Msg)
	}
}

// 部署令牌照旧只看绑的站。
func TestAIRequireTokenSiteByToken(t *testing.T) {
	setupAIPerm(t)
	r := withSession(httptest.NewRequest("POST", "/", nil),
		&Session{UID: 0, Username: "api:部署", Role: RoleAdmin})
	r = withAPIToken(r, &APIToken{SiteID: 10})

	if issue := aiRequireTokenSite(r, 10); issue != nil {
		t.Fatalf("令牌绑的站不该拦：%s", issue.Msg)
	}
	if issue := aiRequireTokenSite(r, 11); issue == nil {
		t.Fatal("令牌去发别人的站要拦")
	}

	// 没绑站的令牌不能发网页。
	r2 := withSession(httptest.NewRequest("POST", "/", nil),
		&Session{UID: 0, Username: "api:全局", Role: RoleAdmin})
	r2 = withAPIToken(r2, &APIToken{SiteID: 0})
	if issue := aiRequireTokenSite(r2, 10); issue == nil {
		t.Fatal("没绑站的令牌不能发网页")
	}
}

// 确认、回滚、改设置这三处靠它把令牌和站点管理员挡在外面。
func TestAIIsAdminHuman(t *testing.T) {
	setupAIPerm(t)

	if !aiIsAdminHuman(reqAsAdmin()) {
		t.Fatal("管理员本人应该放行")
	}
	if aiIsAdminHuman(reqAsSiteAdmin()) {
		t.Fatal("站点管理员不能被当成管理员——这就是原来那个越权口子")
	}

	tok := withSession(httptest.NewRequest("POST", "/", nil),
		&Session{UID: 0, Username: "api:部署", Role: RoleAdmin})
	tok = withAPIToken(tok, &APIToken{SiteID: 10})
	if aiIsAdminHuman(tok) {
		t.Fatal("部署令牌不能被当成管理员本人")
	}
}

// 站点管理员就算是自己名下的站，也不能替管理员点确认——整条发布流程的闸在管理员手里。
func TestAIDeployConfirmRejectsSiteAdmin(t *testing.T) {
	site := aiDeployEnv(t)
	db.Users = append(db.Users, User{ID: 2, Username: "laoban", Role: RoleSite, Status: 1})

	rec := AIDeployRecord{ID: aiRandID(), SiteID: site.ID, Status: aiStWaitingConfirm, CreatedAt: now()}
	aiDeploys.put(rec)

	req := httptest.NewRequest(http.MethodPost, "/api/sites/1/ai/deployments/"+rec.ID+"/confirm", nil)
	req.SetPathValue("id", "1")
	req.SetPathValue("deployment_id", rec.ID)
	req = withSession(req, &Session{UID: 2, Username: "laoban", Role: RoleSite})
	w := httptest.NewRecorder()
	apiAIDeployConfirm(w, req)

	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	data, _ := body["data"].(map[string]any)
	if data["error"] != "ADMIN_REQUIRED" {
		t.Fatalf("站点管理员不该能确认，实际 %v（%s）", data["error"], w.Body.String())
	}
	got, _ := aiDeploys.get(rec.ID)
	if got.Status != aiStWaitingConfirm {
		t.Fatalf("被拒之后状态不该变，实际 %s", got.Status)
	}
	if got := aiReadIndex(t, site.RootPath); got != "<h1>old</h1>" {
		t.Fatalf("被拒之后不该动网站，实际 %q", got)
	}
}
