package panel

// 第二批（P2/P3）修复的守卫：这几条都是"别让用户看见奇怪的东西"，
// 一旦回退，界面上就会重新冒出空目录、xn-- 域名、隐藏站点名。

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 建站名：点开头、连续点、超长、全数字、大小写重名，全都要在建盘之前拦下。
func TestCreateSiteRejectsBadNames(t *testing.T) {
	_ = testSite(t)
	db.Sites = []Site{{ID: 1, Name: "demo1", Port: 80, Status: 1}}

	cases := []struct{ name, want string }{
		{".hidden", "隐藏目录"},
		{"a..b", "连续的句点"},
		{strings.Repeat("a", 33), "太长"},
		{"9527", "别全用数字"},
		{"DEMO1", "大小写不一样也算重名"},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		createSite(w, withAdmin(httptest.NewRequest("POST", "/api/sites", nil)),
			map[string]any{"name": c.name}, "")
		body := w.Body.String()
		if !strings.Contains(body, `"code":1`) {
			t.Fatalf("名字 %q 居然放过去了：%s", c.name, body)
		}
		if !strings.Contains(body, c.want) {
			t.Fatalf("名字 %q 的提示里没有「%s」：%s", c.name, c.want, body)
		}
	}
	// 拦住的名字不能留下半个站或半个目录
	if len(db.Sites) != 1 {
		t.Fatalf("被拒的名字写进了台账：%d 个站", len(db.Sites))
	}
}

// 访问地址：中文域名要给人看中文，绑了域名但不在 80 端口时要带上端口。
func TestAccessURLShowsChineseDomainAndPort(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/sites", nil)
	ascii, err := domainToASCII("王强.中国")
	if err != nil {
		t.Fatal(err)
	}
	if got := accessURLFor(req, ascii, 80); got != "http://王强.中国/" {
		t.Fatalf("中文域名没转回来：%s", got)
	}
	if got := accessURLFor(req, ascii, 8083); got != "http://王强.中国:8083/" {
		t.Fatalf("非 80 端口没带端口：%s", got)
	}
	// 普通域名照旧
	if got := accessURLFor(req, "www.sishuix.com", 80); got != "http://www.sishuix.com/" {
		t.Fatalf("普通域名被改了：%s", got)
	}
	// 回收站还原说的是同一个地址（两处必须一致，否则用户按提示点不开）
	if got := simpleAccessURL(Site{Domain: ascii, Port: 8083}); got != "http://王强.中国:8083/" {
		t.Fatalf("回收站还原的地址不对：%s", got)
	}
}

// 解压失败时，这次新建的空壳目标目录不能留在站里。
func TestUnzipFailRemovesNewEmptyDir(t *testing.T) {
	root := testSite(t)
	_ = os.WriteFile(filepath.Join(root, "mysite", "bad.zip"), []byte("这不是 zip"), 0o644)

	w := httptest.NewRecorder()
	apiFilesUnzip(w, unzipReq(t, map[string]any{"path": "mysite/bad.zip", "to": "mysite/newdir"}))
	if !strings.Contains(w.Body.String(), `"code":1`) {
		t.Fatalf("坏包居然算成功：%s", w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "mysite", "newdir")); !os.IsNotExist(err) {
		t.Fatal("解压失败后，新建的空目录还留在站里")
	}
}

// 文件列表：站外的绝对路径要当面说清"不看"，不能默默翻出一个空目录。
func TestFileListRejectsOutsideAbsolute(t *testing.T) {
	root := testSite(t)
	_ = os.WriteFile(filepath.Join(root, "mysite", "index.html"), []byte("hi"), 0o644)

	w := httptest.NewRecorder()
	apiFilesList(w, withAdmin(httptest.NewRequest("GET", "/api/files?path=/etc", nil)))
	body := w.Body.String()
	if !strings.Contains(body, `"code":1`) || !strings.Contains(body, "只能看网站目录") {
		t.Fatalf("站外绝对路径没被拦住：%s", body)
	}

	// 站内的绝对路径要照常能用（用户从服务器上复制过来的那种）
	w2 := httptest.NewRecorder()
	apiFilesList(w2, withAdmin(httptest.NewRequest("GET", "/api/files?path="+root+"/mysite", nil)))
	b2 := w2.Body.String()
	if strings.Contains(b2, `"code":1`) || !strings.Contains(b2, "index.html") {
		t.Fatalf("站内绝对路径被误拦：%s", b2)
	}
}

// nginx 旧配置：只挪停用的，真正加载的 .conf 一个都不能动。
func TestCleanNginxOldConfs(t *testing.T) {
	dir := t.TempDir()
	old := systemNginxConfDirFn
	systemNginxConfDirFn = func() string { return dir }
	t.Cleanup(func() { systemNginxConfDirFn = old })

	for _, n := range []string{"sanyi-live.conf", "sanyi-old.conf.off-20261217-091832", "bata.conf.disabled", "draft.conf.sanyi-prev"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("# x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	items := scanNginxOldConfs()
	if len(items) != 3 {
		t.Fatalf("该列 3 个旧配置，实到 %d 个：%v", len(items), items)
	}

	oldHook := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		switch bin {
		case "mkdir":
			return "", 0, os.MkdirAll(args[len(args)-1], 0o755)
		case "mv":
			return "", 0, os.Rename(args[len(args)-2], args[len(args)-1])
		}
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = oldHook })

	moved, kept, err := cleanNginxOldConfs()
	if err != nil || moved != 3 {
		t.Fatalf("收拾失败：moved=%d kept=%s err=%v", moved, kept, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sanyi-live.conf")); err != nil {
		t.Fatal("正在加载的 .conf 被挪走了")
	}
	for _, n := range []string{"sanyi-old.conf.off-20261217-091832", "bata.conf.disabled", "draft.conf.sanyi-prev"} {
		if _, err := os.Stat(filepath.Join(dir, kept, n)); err != nil {
			t.Fatalf("旧配置 %s 没挪进 %s", n, kept)
		}
	}

	// 再收拾一次：没东西可动了，别报错
	if n, _, err := cleanNginxOldConfs(); err != nil || n != 0 {
		t.Fatalf("空整理该安静返回：n=%d err=%v", n, err)
	}
}
