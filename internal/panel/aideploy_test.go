package panel

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// aiTestEnv 把网站根和数据目录都挪到临时目录，测试之间互不影响。
func aiTestEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	oldWeb, oldData := NginxWebRoot, DataDir
	oldChecks := aiChecks
	NginxWebRoot = filepath.Join(base, "www")
	DataDir = filepath.Join(base, "data")
	if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	aiChecks = &aiCheckStore{items: map[string]AIDeployCheck{}}
	t.Cleanup(func() {
		NginxWebRoot, DataDir, aiChecks = oldWeb, oldData, oldChecks
	})
	return NginxWebRoot
}

// aiTestSite 建一个纯静态站点目录和台账记录。
func aiTestSite(t *testing.T, id int, name string) Site {
	t.Helper()
	root := filepath.Join(NginxWebRoot, name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<h1>old</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return Site{ID: id, Name: name, Domain: name + ".test", RootPath: root, Status: 1}
}

type aiZipItem struct {
	name string
	body string
	mode os.FileMode
}

func aiMakeZip(t *testing.T, items []aiZipItem) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, it := range items {
		h := &zip.FileHeader{Name: it.name, Method: zip.Deflate}
		mode := it.mode
		if mode == 0 {
			mode = 0o644
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(it.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "pkg.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// 1x1 透明 PNG，用来过真实类型检查
const aiTinyPNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\nIDATx\x9cc\x00\x01\x00\x00\x05\x00\x01\r\n-\xb4\x00\x00\x00\x00IEND\xaeB`\x82"

// 路径本身的检查：穿越、盘符、点文件、黑名单目录、超长
func TestAICheckEntryNameRejectsBadPaths(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"../etc/passwd", "PATH_TRAVERSAL"},
		{"a/../../b", "PATH_TRAVERSAL"},
		{"/etc/passwd", "PATH_TRAVERSAL"},
		{"C:/windows/x.html", "PATH_TRAVERSAL"},
		{"..\\x.html", "PATH_TRAVERSAL"},
		{".git/config", "DOTFILE_NOT_ALLOWED"},
		{".env", "DOTFILE_NOT_ALLOWED"},
		{"node_modules/x.js", "INVALID_PATH"},
		{"__MACOSX/x.png", "INVALID_PATH"},
		{"a//b.html", "INVALID_PATH"},
		{"a/\x01b.html", "INVALID_PATH"},
		{"", "INVALID_PATH"},
	}
	for _, c := range cases {
		_, issue := aiCheckEntryName(aiCleanEntryName(c.name))
		if issue == nil {
			t.Fatalf("%q 应该被拒绝，却放行了", c.name)
		}
		if issue.Error != c.want {
			t.Fatalf("%q 的错误号应为 %s，实际 %s", c.name, c.want, issue.Error)
		}
	}
	if rel, issue := aiCheckEntryName("css/style.css"); issue != nil || rel != "css/style.css" {
		t.Fatalf("正常路径不该被拒：%v %v", rel, issue)
	}
}

// 正常包：应该通过，并给出新增数量
func TestAIScanPackagePassesStaticSite(t *testing.T) {
	root := aiTestEnv(t)
	site := aiTestSite(t, 1, "s1")
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<!doctype html><h1>hi</h1>"},
		{name: "css/style.css", body: "body{color:#000}"},
		{name: "img/a.png", body: aiTinyPNG},
	})
	res, err := aiScanPackage(pkg, t.TempDir(), site.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Violations) != 0 {
		t.Fatalf("正常包不该有违规项：%+v", res.Violations)
	}
	if res.Files != 3 || res.Entrypoint != "index.html" {
		t.Fatalf("文件数或入口不对：%+v", res)
	}
	if res.ManifestSHA256 == "" {
		t.Fatal("没有生成文件清单指纹")
	}
	if res.Changes == nil || res.Changes.Modified != 1 || res.Changes.Added != 2 {
		t.Fatalf("相对线上版本的变化不对：%+v", res.Changes)
	}
	if !strings.HasPrefix(root, os.TempDir()) {
		t.Fatalf("测试目录异常：%s", root)
	}
}

// 套一层外层目录：不自动剥，必须报入口缺失
func TestAIScanPackageRequiresRootIndex(t *testing.T) {
	aiTestEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{{name: "mysite/index.html", body: "<h1>x</h1>"}})
	res, err := aiScanPackage(pkg, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !hasAIError(res.Violations, "ENTRYPOINT_MISSING") {
		t.Fatalf("应该报入口缺失，实际 %+v", res.Violations)
	}
}

// PHP 文件和文本里的服务端标记都要拦
func TestAIScanPackageRejectsServerCode(t *testing.T) {
	aiTestEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "admin.php", body: "<?php echo 1;"},
	})
	res, _ := aiScanPackage(pkg, t.TempDir(), "")
	if !hasAIError(res.Violations, "FILE_TYPE_NOT_ALLOWED") {
		t.Fatalf("PHP 文件应被拒，实际 %+v", res.Violations)
	}

	pkg2 := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>\n<?= system('id'); ?>"},
	})
	res2, _ := aiScanPackage(pkg2, t.TempDir(), "")
	if !hasAIError(res2.Violations, "SERVER_CODE_NOT_ALLOWED") {
		t.Fatalf("HTML 里的 PHP 标记应被拒，实际 %+v", res2.Violations)
	}
}

// 程序改名成图片：按真实类型拒绝
func TestAIScanPackageRejectsMaskedImage(t *testing.T) {
	aiTestEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "shell.php.jpg", body: "<?php system($_GET['c']); ?>"},
	})
	res, _ := aiScanPackage(pkg, t.TempDir(), "")
	if !hasAIError(res.Violations, "FILE_TYPE_MISMATCH") {
		t.Fatalf("改名图片应被拒，实际 %+v", res.Violations)
	}
}

// 软链接：整包拒绝，不能静默跳过
func TestAIScanPackageRejectsSymlink(t *testing.T) {
	aiTestEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "leak", body: "/etc/passwd", mode: os.ModeSymlink | 0o777},
	})
	res, _ := aiScanPackage(pkg, t.TempDir(), "")
	if !hasAIError(res.Violations, "LINK_NOT_ALLOWED") {
		t.Fatalf("软链接应整包拒绝，实际 %+v", res.Violations)
	}
}

// 只有大小写不同的路径：Linux 上会互相覆盖，必须拒绝
func TestAIScanPackageRejectsCaseDuplicate(t *testing.T) {
	aiTestEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "A.html", body: "a"},
		{name: "a.html", body: "b"},
	})
	res, _ := aiScanPackage(pkg, t.TempDir(), "")
	if !hasAIError(res.Violations, "DUPLICATE_PATH") {
		t.Fatalf("大小写冲突应被拒，实际 %+v", res.Violations)
	}
}

// 外链资源进 warnings，不阻断
func TestAIScanPackageWarnsExternalResources(t *testing.T) {
	aiTestEnv(t)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: `<script src="https://cdn.example.com/a.js"></script>`},
	})
	res, _ := aiScanPackage(pkg, t.TempDir(), "")
	if len(res.Violations) != 0 {
		t.Fatalf("外链不该阻断：%+v", res.Violations)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("外链应该进 warnings")
	}
}

// 文件树指纹：不动就稳定，改内容就变
func TestAITreeHashDetectsEdit(t *testing.T) {
	aiTestEnv(t)
	root := t.TempDir()
	f := filepath.Join(root, "index.html")
	if err := os.WriteFile(f, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	h1, mode1, err := aiTreeHash(root)
	if err != nil || h1 == "" {
		t.Fatalf("算不出指纹：%v", err)
	}
	h2, _, _ := aiTreeHash(root)
	if h1 != h2 {
		t.Fatal("同一棵树两次指纹应该一样")
	}
	if err := os.WriteFile(f, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	h3, _, _ := aiTreeHash(root)
	if h3 == h1 {
		t.Fatal("改了内容指纹必须变，否则发现不了人工改动")
	}
	if mode1 != "content" {
		t.Fatalf("小站应该算内容指纹，实际 %s", mode1)
	}
}

// 部署令牌只能走 AI 部署那几个口子
func TestAIDeployTokenScope(t *testing.T) {
	if !aiDeployPathAllowed(http.MethodGet, "/api/sites/3/ai/rules") {
		t.Fatal("规则接口应放行")
	}
	if !aiDeployPathAllowed(http.MethodPost, "/api/sites/3/ai/checks") {
		t.Fatal("预检接口应放行")
	}
	for _, c := range []struct{ m, p string }{
		{http.MethodGet, "/api/sites"},
		{http.MethodPost, "/api/backups"},
		{http.MethodPost, "/api/files/write"},
		{http.MethodGet, "/api/tokens"},
		{http.MethodGet, "/api/sites/3/ai/rules/extra"},
	} {
		if aiDeployPathAllowed(c.m, c.p) {
			t.Fatalf("部署令牌不该能走 %s %s", c.m, c.p)
		}
	}
}

func hasAIError(items []AIDeployIssue, code string) bool {
	for _, it := range items {
		if it.Error == code {
			return true
		}
	}
	return false
}

// ---------- 接口层 ----------

func aiRulesReq(t *testing.T, siteID int, tok *APIToken) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/sites/"+itoa(siteID)+"/ai/rules", nil)
	req.SetPathValue("id", itoa(siteID))
	req = withSession(req, &Session{Username: "api:部署", Role: RoleAdmin})
	if tok != nil {
		req = withAPIToken(req, tok)
	}
	return req
}

func TestAIRulesReportsModeAndHash(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeInspect, RulesVersion: 4}}

	rec := httptest.NewRecorder()
	apiAIRules(rec, aiRulesReq(t, 1, &APIToken{ID: 7, Level: apiLevelDeploy, SiteID: 1, Status: 1}))

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if out["code"].(float64) != 0 {
		t.Fatalf("应该成功：%s", rec.Body.String())
	}
	data := out["data"].(map[string]any)
	if data["mode"] != aiModeInspect {
		t.Fatalf("模式不对：%v", data["mode"])
	}
	if data["rules_version"].(float64) != 4 {
		t.Fatalf("规则版本不对：%v", data["rules_version"])
	}
	if data["base_tree_hash"] == "" {
		t.Fatal("应返回当前线上指纹")
	}
	if data["can_publish"] != false {
		t.Fatal("只检查模式下不能发布")
	}
}

func TestAIRulesRejectsCrossSiteToken(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	db.Sites = []Site{aiTestSite(t, 1, "s1"), aiTestSite(t, 2, "s2")}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}

	rec := httptest.NewRecorder()
	apiAIRules(rec, aiRulesReq(t, 2, &APIToken{ID: 8, Level: apiLevelDeploy, SiteID: 1, Status: 1}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨站访问应 403，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "s2") {
		t.Fatal("拒绝时不该泄露另一个站的信息")
	}
}

// 用管理员会话（没有 API 令牌）也能看规则
func TestAIRulesAllowsAdminSession(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	db.Sites = []Site{aiTestSite(t, 1, "s1")}
	rec := httptest.NewRecorder()
	apiAIRules(rec, aiRulesReq(t, 1, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("管理员会话应允许：%d %s", rec.Code, rec.Body.String())
	}
}

func aiCheckReq(t *testing.T, siteID int, tok *APIToken, zipPath string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "site.zip")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/sites/"+itoa(siteID)+"/ai/checks", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("id", itoa(siteID))
	req = withSession(req, &Session{Username: "api:部署", Role: RoleAdmin})
	if tok != nil {
		req = withAPIToken(req, tok)
	}
	return req
}

// 预检通过，但网站目录一个字节都不能动
func TestAICheckPassesAndLeavesSiteUntouched(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 2}}

	before, _, _ := aiTreeHash(site.RootPath)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>new</h1>"},
		{name: "img/a.png", body: aiTinyPNG},
	})
	rec := httptest.NewRecorder()
	apiAICheck(rec, aiCheckReq(t, 1, &APIToken{ID: 9, Level: apiLevelDeploy, SiteID: 1, Status: 1}, pkg))

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	if out["code"].(float64) != 0 {
		t.Fatalf("应该成功：%s", rec.Body.String())
	}
	data := out["data"].(map[string]any)
	if data["passed"] != true {
		t.Fatalf("正常包应该通过：%+v", data)
	}
	if data["deployable"] != true {
		t.Fatal("确认模式下通过预检应可发布")
	}
	after, _, _ := aiTreeHash(site.RootPath)
	if before != after {
		t.Fatal("预检动了网站目录，绝对不行")
	}
	// 预检记录能落盘，重启后查得到
	if c, ok := aiChecks.get(data["check_id"].(string)); !ok || !c.Passed {
		t.Fatal("预检记录没存住")
	}
}

// 开关没开：预检必须拒绝
func TestAICheckRequiresEnabled(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>x</h1>"}})
	rec := httptest.NewRecorder()
	apiAICheck(rec, aiCheckReq(t, 1, &APIToken{ID: 9, Level: apiLevelDeploy, SiteID: 1, Status: 1}, pkg))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("没开开关应 403，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "MODE_NOT_ALLOWED") {
		t.Fatalf("应给固定错误号：%s", rec.Body.String())
	}
}

// 开了 PHP 的站不能接 AI 部署
func TestAICheckRejectsPHPSite(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	site.PHPEnabled = 1
	site.PHPVersion = "8.3"
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>x</h1>"}})
	rec := httptest.NewRecorder()
	apiAICheck(rec, aiCheckReq(t, 1, &APIToken{ID: 9, Level: apiLevelDeploy, SiteID: 1, Status: 1}, pkg))
	if !strings.Contains(rec.Body.String(), "SITE_NOT_STATIC") {
		t.Fatalf("PHP 站应被拒：%d %s", rec.Code, rec.Body.String())
	}
}

// 违规包也要返回 200 + 明细，让 AI 一次改到位
func TestAICheckReturnsViolationsWith200(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeInspect, RulesVersion: 1}}
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "..\u002fevil.html", body: "x"},
	})
	rec := httptest.NewRecorder()
	apiAICheck(rec, aiCheckReq(t, 1, &APIToken{ID: 9, Level: apiLevelDeploy, SiteID: 1, Status: 1}, pkg))
	if rec.Code != http.StatusOK {
		t.Fatalf("违规包也应 200，实际 %d", rec.Code)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	data := out["data"].(map[string]any)
	if data["passed"] != false {
		t.Fatal("违规包不能报通过")
	}
	if data["deployable"] != false {
		t.Fatal("违规包不能部署")
	}
	v, _ := data["violations"].([]any)
	if len(v) == 0 {
		t.Fatal("应列违规项")
	}
}

// 走真实路由和 apiAuth：确认令牌那一关是按预期拦的，
// 不是只有 handler 自己说了算。
func TestAIDeployRoutesThroughAuth(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	db.Sites = []Site{aiTestSite(t, 1, "s1"), aiTestSite(t, 2, "s2")}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeInspect, RulesVersion: 1}}

	plain, hash, prefix := newAPITokenSecret()
	db.Tokens = []APIToken{
		{ID: 1, Name: "ai", Hash: hash, Prefix: prefix, Level: apiLevelDeploy, SiteID: 1, Status: 1},
	}
	readPlain, readHash, readPrefix := newAPITokenSecret()
	db.Tokens = append(db.Tokens, APIToken{ID: 2, Name: "read", Hash: readHash, Prefix: readPrefix,
		Level: apiLevelRead, SiteID: 1, Status: 1})

	srv := newServer()
	call := func(method, path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	if rec := call(http.MethodGet, "/api/sites/1/ai/rules", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("不带令牌应 401，实际 %d", rec.Code)
	}
	if rec := call(http.MethodGet, "/api/sites/1/ai/rules", plain); rec.Code != http.StatusOK {
		t.Fatalf("部署令牌读本规则应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "/api/sites/1/ai/rules", readPlain); rec.Code != http.StatusOK {
		t.Fatalf("只读令牌读规则应 200，实际 %d", rec.Code)
	}
	if rec := call(http.MethodGet, "/api/sites/2/ai/rules", plain); rec.Code != http.StatusForbidden {
		t.Fatalf("部署令牌跨站应 403，实际 %d", rec.Code)
	}
	// 部署令牌不能碰别的接口
	if rec := call(http.MethodPost, "/api/backups", plain); rec.Code != http.StatusForbidden {
		t.Fatalf("部署令牌不能建备份，实际 %d", rec.Code)
	}
	if rec := call(http.MethodGet, "/api/sites/1/ai/rules", "sanyi_bogus"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("假令牌应 401，实际 %d", rec.Code)
	}
}
