package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// 数据没存上，界面必须能看出来。
// 不然用户点完"建站成功"，重启之后站点没了，还以为是自己操作错了。

func TestSaveFailureIsRecorded(t *testing.T) {
	oldPath := DBPath
	// 父目录根本不存在，写 temp 文件必然失败 —— 模拟磁盘满、权限错这类真实故障
	DBPath = filepath.Join(t.TempDir(), "no-such-dir", "store.json")
	defer func() { DBPath = oldPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	clearSaveFail()
	db.Settings["panel_name"] = "测一下"
	db.save()

	reason, at := saveFailState()
	if reason == "" {
		t.Fatal("写盘明明失败了，却没记下原因，界面上照样显示成功")
	}
	if at == "" {
		t.Fatal("没记时间，出问题后不知道是什么时候开始的")
	}

	// 恢复正常路径后，错误要自动清掉，不能一直挂着吓人
	DBPath = filepath.Join(t.TempDir(), "store.json")
	db.save()
	reason, _ = saveFailState()
	if reason != "" {
		t.Fatalf("恢复正常后旧错误没清掉：%s", reason)
	}
}

func TestSettingsHidesSaveErrorFromSiteUser(t *testing.T) {
	oldPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	site := mkUser(2, "siteuser", RoleSite)
	admin := mkUser(1, "admin", RoleAdmin)
	db.Users = []User{admin, site}
	db.Settings["multi_user_enabled"] = "1"
	noteSaveFail("磁盘满了")
	defer clearSaveFail()

	get := func(u User) map[string]any {
		r := httptest.NewRequest("GET", "/api/settings", nil)
		r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{
			UID: u.ID, Username: u.Username, Role: u.Role, Token: u.SessToken,
		}))
		w := httptest.NewRecorder()
		apiSettingsGet(w, r)
		var resp struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("返回不是 JSON：%s", w.Body.String())
		}
		return resp.Data
	}

	if got := get(site); got["save_error"] != nil {
		t.Fatal("站点管理员不该看到服务器的落盘错误")
	}
	if got := get(admin); got["save_error"] == nil {
		t.Fatal("管理员面板上必须看得到「数据没存上」，否则出了问题他完全不知道")
	}
}

var _ = http.MethodGet
