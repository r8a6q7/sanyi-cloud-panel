package panel

// 台账里有这个站、磁盘上那个目录却不见了。
// 这种站最坑的不是"打不开"，是用户点「网站文件」「备份」只看到一个说不清的报错，
// 还以为是面板坏了。所以：列表里必须一眼看得见，并且给一条"补个空壳"的路。

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSiteDirMissing(t *testing.T) {
	web := testSite(t)
	made := filepath.Join(web, "hasshell")
	if err := os.MkdirAll(made, 0o755); err != nil {
		t.Fatal(err)
	}
	if siteDirMissing(Site{Name: "hasshell", RootPath: made}) {
		t.Fatal("目录在的站被标成目录缺失")
	}
	if !siteDirMissing(Site{Name: "ghost", RootPath: filepath.Join(web, "nope")}) {
		t.Fatal("目录不在的站没被标出来")
	}
	if !siteDirMissing(Site{Name: "noinput", RootPath: ""}) {
		t.Fatal("根目录都没填的站也应该算问题站")
	}
	db.Sites = []Site{
		{ID: 1, Name: "hasshell", RootPath: made},
		{ID: 2, Name: "ghost", RootPath: filepath.Join(web, "nope")},
	}
	got := missingDirSites()
	if len(got) != 1 || got[0].Name != "ghost" {
		t.Fatalf("缺失清单不对：%+v", got)
	}
}

func repairReq(id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/sites/"+id+"/repair-dir", nil)
	req.SetPathValue("id", id)
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1}}
	req = withAdminSession(req)
	w := httptest.NewRecorder()
	apiSiteRepairDir(w, req)
	return w
}

// 补目录只建壳：目录不在就建出来、记一笔；目录在就一个文件都不动。
func TestRepairDirBuildsShellOnly(t *testing.T) {
	web := testSite(t)
	if !pathSelfLocked("POST", "/api/sites/7/repair-dir") {
		t.Fatal("补目录要读台账、还要跟建站排队，锁应该自己管")
	}
	oldOwn := repairDirOwn
	repairDirOwn = func(site Site, root string) error { return nil }
	t.Cleanup(func() { repairDirOwn = oldOwn })

	root := filepath.Join(web, "shellme")
	db.Sites = []Site{{ID: 7, Name: "shellme", RootPath: root, Port: 8097, Status: 1}}
	db.Ops = nil

	w := repairReq("7")
	if !strings.Contains(w.Body.String(), `"repaired":true`) {
		t.Fatalf("没补成：%s", w.Body.String())
	}
	if !dirExists(root) {
		t.Fatal("说补好了，目录却不在")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatalf("补出来的是空壳，不该有任何文件：%d 个", len(entries))
	}
	logged := false
	for _, op := range db.Ops {
		if op.Action == "补站点目录" && strings.Contains(op.Detail, "shellme") {
			logged = true
		}
	}
	if !logged {
		t.Fatal("补了目录却没记操作日志")
	}

	// 再来一次：目录已经在，直接说不用修，别去动它。
	// 先往里面放个文件，确认不会被清掉。
	keep := filepath.Join(root, "index.html")
	if err := os.WriteFile(keep, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	w = repairReq("7")
	if !strings.Contains(w.Body.String(), `"repaired":false`) {
		t.Fatalf("目录在的时候应该直接说不用修：%s", w.Body.String())
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "hello" {
		t.Fatalf("已有文件被动了：%v %q", err, b)
	}
}

func TestRepairDirRefusesNoRoot(t *testing.T) {
	testSite(t)
	db.Sites = []Site{{ID: 8, Name: "noroot", Port: 8098, Status: 1}}
	w := repairReq("8")
	if !strings.Contains(w.Body.String(), "没记根目录") {
		t.Fatalf("根目录没填就建目录会建到奇怪的地方，应当拒绝：%s", w.Body.String())
	}
}

// 体检不能把"目录不在"说成"根目录是空的"——用户照着传文件也对不上。
func TestHealthFilesSaysDirMissing(t *testing.T) {
	web := testSite(t)
	it := healthFiles(filepath.Join(web, "gone"))
	if it.Status != healthBad {
		t.Fatalf("目录不在应当是红：%+v", it)
	}
	if !strings.Contains(it.Detail, "已经不在了") {
		t.Fatalf("说反了，用户会以为是空目录：%q", it.Detail)
	}
	if !strings.Contains(it.Fix, "补一个空目录") {
		t.Fatalf("要给出补目录这条路：%q", it.Fix)
	}
}
