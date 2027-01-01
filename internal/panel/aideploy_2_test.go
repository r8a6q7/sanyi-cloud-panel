package panel

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ===== 原 aideploy_test.go =====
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

// ===== 原 aideploy_mcp_test.go =====
// mcpCallAI 调一个 AI 相关工具，返回结构化结果和原始报文。
func mcpCallAI(t *testing.T, token, tool string, args map[string]any) (map[string]any, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 9, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := mcpPost(t, string(body), token)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	result, _ := out["result"].(map[string]any)
	if result == nil {
		t.Fatalf("没拿到 result：%s", rec.Body.String())
	}
	if isErr, _ := result["isError"].(bool); isErr {
		return map[string]any{"isError": true}, rec.Body.String()
	}
	data, _ := result["structuredContent"].(map[string]any)
	if data == nil {
		t.Fatalf("缺 structuredContent：%s", rec.Body.String())
	}
	return data, rec.Body.String()
}

// zip 文件的 Base64，模拟 AI 那头把包传上来
func zipB64(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestMCPListsAITools(t *testing.T) {
	guardStore(t, map[string]string{})
	tok := mcpToken(t, apiLevelRead, 0)
	rec := mcpPost(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, tok)
	var out struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	got := map[string]bool{}
	for _, tl := range out.Result.Tools {
		got[tl.Name] = true
	}
	for _, want := range []string{"ai_site_rules", "ai_check_package", "ai_publish", "ai_deploy_status", "ai_versions"} {
		if !got[want] {
			t.Fatalf("MCP 里少了工具 %s", want)
		}
	}
	// 确认发布这类操作压根不给工具，只能人在面板里点
	for _, never := range []string{"ai_confirm", "ai_cancel", "ai_settings"} {
		if got[never] {
			t.Fatalf("不该出现 %s：确认、取消只给人在面板里点", never)
		}
	}
}

// 传包检查 + 申请发布，一条链走通
func TestMCPCheckThenPublish(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	// aiTestEnv 会换数据目录，部署记录得跟着挪，否则落在旧路径上互相污染
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}

	tok := mcpToken(t, apiLevelWrite, 1)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>ai 做的</h1>"},
		{name: "style.css", body: "body{}"},
	})

	// 第一步：只检查
	data, raw := mcpCallAI(t, tok, "ai_check_package", map[string]any{
		"package_base64": zipB64(t, pkg),
	})
	if data["isError"] == true {
		t.Fatalf("检查不该失败：%s", raw)
	}
	if data["passed"] != true {
		t.Fatalf("正常包应通过：%s", raw)
	}
	if data["deployable"] != true {
		t.Fatalf("确认模式下通过就该能发：%s", raw)
	}
	checkID, _ := data["check_id"].(string)
	if checkID == "" {
		t.Fatalf("没给 check_id：%s", raw)
	}

	// 第二步：拿 check_id 去发，不用再传一遍包
	data, raw = mcpCallAI(t, tok, "ai_publish", map[string]any{
		"check_id": checkID, "request_id": "req-1",
	})
	if data["isError"] == true {
		t.Fatalf("发布不该报错：%s", raw)
	}
	if data["published"] != true {
		t.Fatalf("应该受理：%s", raw)
	}
	dep, _ := data["deployment"].(map[string]any)
	if dep == nil || dep["status"] != aiStWaitingConfirm {
		t.Fatalf("确认模式下应停在「等确认」：%s", raw)
	}
	// 网站目录这会儿必须还没动 —— 人没点确认之前不许换文件
	idx, err := os.ReadFile(site.RootPath + "/index.html")
	if err != nil || !strings.Contains(string(idx), "old") {
		t.Fatalf("人还没确认就把线上文件换了，绝对不行：%s", string(idx))
	}
}

// 一步到位：包和 request_id 一起给，检查通过就直接提交
func TestMCPPublishInOneShot(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelWrite, 1)
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>one shot</h1>"}})

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-2",
	})
	if data["published"] != true {
		t.Fatalf("应该一步受理成功：%s", raw)
	}
	if _, ok := data["check"].(map[string]any); !ok {
		t.Fatalf("一步到位也要把检查报告带回来：%s", raw)
	}

	// 同一个 request_id 再发一次：幂等，回原来那条，不许多插一条
	data, raw = mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-2",
	})
	if data["published"] != true {
		t.Fatalf("重试应该回原来那条：%s", raw)
	}
	first, _ := data["deployment"].(map[string]any)
	if first == nil || first["request_id"] != "req-2" {
		t.Fatalf("幂等回的不对：%s", raw)
	}
}

// 带 PHP 的包：检查就挂了，绝不能提交发布
func TestMCPPublishRejectsServerCode(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelWrite, 1)
	pkg := aiMakeZip(t, []aiZipItem{
		{name: "index.html", body: "<h1>x</h1>"},
		{name: "wp.php", body: "<?php system($_GET['c']); ?>"},
	})

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-3",
	})
	if data["published"] != false {
		t.Fatalf("带 PHP 的包不该被受理：%s", raw)
	}
	chk, _ := data["check"].(map[string]any)
	if chk == nil || chk["passed"] != false {
		t.Fatalf("应该回一份没通过的报告：%s", raw)
	}
	if v, _ := chk["violations"].([]any); len(v) == 0 {
		t.Fatalf("得说清楚哪儿不对：%s", raw)
	}
	if _, busy := aiDeploys.activeForSite(1); busy {
		t.Fatal("检查没过还占了发布位")
	}
}

// 只读令牌不能传包、不能发布
func TestMCPReadTokenCannotPublish(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{"request_id": "x"})
	if data["isError"] != true {
		t.Fatalf("只读令牌不该能发布：%s", raw)
	}
	if !strings.Contains(raw, "权限不够") {
		t.Fatalf("拒绝的理由要说清楚：%s", raw)
	}
}

// 单站令牌：报别的站的名字，直接拒
func TestMCPRejectsCrossSite(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	a := aiTestSite(t, 1, "s1")
	b := aiTestSite(t, 2, "s2")
	db.Sites = []Site{a, b}
	db.AIDeploy = []AIDeploySetting{
		{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1},
		{SiteID: 2, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1},
	}
	tok := mcpToken(t, apiLevelWrite, 1)
	data, raw := mcpCallAI(t, tok, "ai_site_rules", map[string]any{"site": "s2"})
	if data["isError"] != true {
		t.Fatalf("单站令牌不该看到 s2：%s", raw)
	}
	// 不填站点名就默认自己绑的那个
	data, raw = mcpCallAI(t, tok, "ai_site_rules", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("不填站点应默认绑定的站：%s", raw)
	}
	info, _ := data["site"].(map[string]any)
	if info == nil || info["name"] != "s1" {
		t.Fatalf("应返回 s1 的规则：%s", raw)
	}
}

// 规则里要如实说清几件事：能不能发、走哪些地址、MCP 有哪些工具
func TestMCPRulesPayloadKeys(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 3}}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "ai_site_rules", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("查规则不该失败：%s", raw)
	}
	if data["can_publish"] != true {
		t.Fatalf("开着确认模式应该能发：%s", raw)
	}
	if tools, _ := data["mcp_tools"].([]any); len(tools) != 5 {
		t.Fatalf("mcp_tools 应列 5 个：%s", raw)
	}
	ep, _ := data["endpoints"].(map[string]any)
	if ep == nil || ep["human_only"] == nil {
		t.Fatalf("要说清楚哪些只能人干：%s", raw)
	}
}

// 空站点：能退回的版本是空的，现在跑的是空的，别报错
func TestMCPVersionsEmpty(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelRead, 1)

	data, raw := mcpCallAI(t, tok, "ai_versions", map[string]any{})
	if data["isError"] == true {
		t.Fatalf("查版本不该失败：%s", raw)
	}
	if items, _ := data["items"].([]any); len(items) != 0 {
		t.Fatalf("新站不该有历史版本：%s", raw)
	}
}

// 这一条是拿血换的：/mcp 原来被 storeGuard 套着全局写锁，AI 工具内部又 RLock 一遍，
// 同一把锁重入，整个面板当场冻住，连线都进不来，只能杀进程重启。
// 测试必须从中间件那一层往下打，绕过去测 handler 是测不出来的。
func TestMCPUnderStoreGuardDoesNotDeadlock(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelDeploy, 1)

	h := storeGuard(recoverPanic(securityHeaders(mcpAuth(handleMCP))))
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ai_site_rules","arguments":{}}}`

	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("应该正常返回，实际 %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("MCP 调 AI 工具把整个面板卡住了：storeGuard 的全局锁和工具内部的锁重入")
	}
}

// 部署令牌（不是 write 级）也要能发网页：这串令牌本来就是给 AI 用的
func TestMCPDeployTokenCanPublish(t *testing.T) {
	aiTestEnv(t)
	guardStore(t, map[string]string{})
	aiDeploys = &aiDeployStore{items: map[string]AIDeployRecord{}}
	site := aiTestSite(t, 1, "s1")
	db.Sites = []Site{site}
	db.AIDeploy = []AIDeploySetting{{SiteID: 1, Enabled: true, Mode: aiModeConfirm, RulesVersion: 1}}
	tok := mcpToken(t, apiLevelDeploy, 1)
	pkg := aiMakeZip(t, []aiZipItem{{name: "index.html", body: "<h1>deploy token</h1>"}})

	data, raw := mcpCallAI(t, tok, "ai_publish", map[string]any{
		"package_base64": zipB64(t, pkg), "request_id": "req-deploy-tok",
	})
	if data["isError"] == true || data["published"] != true {
		t.Fatalf("发网页的令牌应该能发：%s", raw)
	}
	// 但普通写工具（建备份）不在这串令牌的范围里
	data, raw = mcpCallAI(t, tok, "create_backup", map[string]any{})
	if data["isError"] != true {
		t.Fatalf("发网页的令牌不该能建备份：%s", raw)
	}
}

// ===== 原 aideploy_live_test.go =====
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
