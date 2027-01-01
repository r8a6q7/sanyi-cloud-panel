package panel

// 删库这条路径的三件事：
//
//  1. 库里其实已经没有这个库了（手删过、或从别的机器只搬了台账），也得能把这条记录删掉，
//     不能卡在"导出失败"上——那样页面上永远挂着一个不存在的库。
//  2. 外部库只忘掉记录，人家机器上的库一根手指都不碰，说法也要说透。
//  3. 整段不在全局写锁里跑（大库导出几十秒到几分钟），锁是 handler 自己分三段拿的。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeleteDbWhenMissingOnServer(t *testing.T) {
	withTestStore(t)
	oldDir := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldDir }()
	oldExists := dbExistsOnServerFn
	dbExistsOnServerFn = func(string) bool { return false }
	defer func() { dbExistsOnServerFn = oldExists }()

	db.Dbs = []Database{{ID: 1, Name: "gone", Account: "sanyi_gone", Password: "p"}}
	req := httptest.NewRequest(http.MethodDelete, "/api/databases/1", nil)
	req.SetPathValue("id", "1")
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	// 不在全局锁里调：这条路径本来就不该由 storeGuard 持锁进来
	apiDatabasesDelete(w, r)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("库里已经没有这个库，记录该能删掉，实际 code=%v msg=%v", resp["code"], resp["msg"])
	}
	if msg, _ := resp["msg"].(string); !strings.Contains(msg, "已经没有了") || !strings.Contains(msg, "没东西可备") {
		t.Fatalf("要说清库在服务器上已经没了、所以没备份，实际：%q", msg)
	}
	if len(db.Dbs) != 0 {
		t.Fatalf("台账那条该摘掉，实际还剩 %d 条", len(db.Dbs))
	}
	if len(db.DbTrash) != 0 {
		t.Fatalf("没东西可备，回收站不该多出记录，实际 %d 条", len(db.DbTrash))
	}
}

func TestDeleteExternalDbOnlyForgets(t *testing.T) {
	withTestStore(t)
	oldDir := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = oldDir }()

	db.Dbs = []Database{{ID: 2, Name: "clouddb", Account: "u", Password: "p",
		Host: "10.0.0.9", Port: 3307, External: true}}
	req := httptest.NewRequest(http.MethodDelete, "/api/databases/2", nil)
	req.SetPathValue("id", "2")
	r := withSession(req, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
	w := httptest.NewRecorder()

	apiDatabasesDelete(w, r)

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回的不是 JSON：%s", w.Body.String())
	}
	if code, _ := resp["code"].(float64); code != 0 {
		t.Fatalf("外部库该能忘掉，实际 code=%v msg=%v", resp["code"], resp["msg"])
	}
	if msg, _ := resp["msg"].(string); !strings.Contains(msg, "还在") {
		t.Fatalf("要告诉用户人家机器上的库还在，实际：%q", msg)
	}
	if len(db.Dbs) != 0 {
		t.Fatalf("记录该摘掉，实际还剩 %d 条", len(db.Dbs))
	}
	if len(db.DbTrash) != 0 {
		t.Fatalf("外部库不做什么备份，实际 %d 条", len(db.DbTrash))
	}
}
