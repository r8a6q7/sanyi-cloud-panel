package panel

// 「网站文件」里进一个目录已经不在了的站。
//
// 以前读目录的错误被吞成空列表：用户看到一页"这个文件夹是空的"，
// 以为文件被自己弄丢了，其实是整个目录都没了——照着一页空目录怎么传都对不上。
// 现在要当场说清"目录已经不在了"，并指回站点页那条「补一个空目录」。

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestFilesListSaysDirMissing(t *testing.T) {
	withTestDB(t, func() {
		_, a, _ := scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		// 目录整个没了（搬机器只搬了台账、被人手删过）
		if err := os.RemoveAll(a.RootPath); err != nil {
			t.Fatal(err)
		}
		got := listAs(t, site, "/api/files?path=")
		if got.Code == 0 {
			t.Fatalf("目录都不在了还回空目录，用户会以为文件被自己弄丢了：%+v", got.Data.Entries)
		}
		r := reqAs(t, site)
		r.URL, _ = r.URL.Parse("/api/files?path=")
		w := httptest.NewRecorder()
		apiFilesList(w, r)
		body := w.Body.String()
		if !strings.Contains(body, "找不到了") || !strings.Contains(body, "补一个空目录") {
			t.Fatalf("要说清目录不在、并指回补目录那条路：%s", body)
		}
	})
}

func TestFilesListSaysSubDirMissing(t *testing.T) {
	withTestDB(t, func() {
		_, _, _ = scopeEnv(t)
		site := mkUser(2, "site2", RoleSite)
		db.Users = []User{site}
		db.Settings["multi_user_enabled"] = "1"

		// 站根在，只是某个子目录没了：说"这个目录不在了"，别把人指去补整个站
		r := reqAs(t, site)
		r.URL, _ = r.URL.Parse("/api/files?path=gone/sub")
		w := httptest.NewRecorder()
		apiFilesList(w, r)
		body := w.Body.String()
		if !strings.Contains(body, "这个目录不在了") {
			t.Fatalf("子目录不在要单独说一句：%s", body)
		}
		if strings.Contains(body, "补一个空目录") {
			t.Fatalf("子目录不在不该让人去补整站根目录：%s", body)
		}
	})
}
