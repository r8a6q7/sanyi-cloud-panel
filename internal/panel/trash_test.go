package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 原 trash_seq_test.go =====
// 恢复备份会把台账换成备份那一刻的，序号跟着退回去，可磁盘上的东西还是新的。
// 这一组盯着两件事：
//   1) 序号不能比台账里现有的最大编号小，否则新建的东西会顶着老记录
//   2) 回收站取号必须绕开磁盘上已经存在的编号，不能把别人的东西顶掉

func TestResyncSeqBumpsToMaxID(t *testing.T) {
	s := &Store{Seq: map[string]int{"sites": 2, "trash": 5}}
	s.Sites = []Site{{ID: 9}, {ID: 4}}
	s.Trash = []TrashItem{{ID: 3}}
	s.resyncSeq()

	if s.Seq["sites"] != 9 {
		t.Fatalf("序号没跟上现有最大编号：拿到 %d，应该是 9。下一个新建站点会顶着 4 号或 9 号", s.Seq["sites"])
	}
	if s.Seq["trash"] != 5 {
		t.Fatalf("序号被改小了：%d。回收站已经用过的号不能再发一次", s.Seq["trash"])
	}
}

func TestMoveToTrashSkipsOccupiedID(t *testing.T) {
	root := t.TempDir()
	oldData, oldDB := DataDir, db
	DataDir = root
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{"trash": 10}}
	defer func() { DataDir, db = oldData, oldDB }()

	if err := os.MkdirAll(trashRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	// 盘上已经躺着 11 号（比如恢复备份时挪进来的旧台账，台账换了之后它成了孤儿）
	occupied := filepath.Join(trashRoot(), "11")
	if err := os.WriteFile(occupied, []byte("old-store-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	it, err := moveToTrash(victim)
	if err != nil {
		t.Fatalf("挪进回收站失败：%v", err)
	}
	if it.ID == 11 {
		t.Fatal("直接拿了 11 号，把盘上已有的那份东西顶掉了")
	}
	b, err := os.ReadFile(occupied)
	if err != nil {
		t.Fatal("预先存在的 11 号被删掉了")
	}
	if string(b) != "old-store-json" {
		t.Fatalf("11 号里的内容被覆盖了：%q", string(b))
	}
	if _, err := os.Stat(trashItemPath(it.ID)); err != nil {
		t.Fatalf("挪进去的文件不在该在的位置：%v", err)
	}
}

// 恢复完全量包之后：序号得跟上，挪进去的旧台账也得在回收站里看得见。
func TestRestoreResyncsSeqAndKeepsTrashItem(t *testing.T) {
	root := t.TempDir()

	oldDataDir, oldDBPath, oldWeb, oldFree := DataDir, DBPath, NginxWebRoot, freeBytesAt
	DataDir = root
	DBPath = filepath.Join(root, "store.json")
	NginxWebRoot = filepath.Join(root, "wwwroot")
	freeBytesAt = func(string) int64 { return 1 << 30 }
	defer func() { DataDir, DBPath, NginxWebRoot, freeBytesAt = oldDataDir, oldDBPath, oldWeb, oldFree }()

	if err := os.MkdirAll(filepath.Join(root, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 包里：序号是备份那一刻的，很小，而且没有任何回收站条目
	pkgStore := Store{
		Settings: map[string]string{"panel_name": "老包"},
		Seq:      map[string]int{"trash": 0, "sites": 0},
		Sites:    []Site{{ID: 28, Name: "古早站点"}},
		Users:    []User{{ID: 1, Username: "admin", Password: hashPassword("Pkg-Pass-123"), Role: RoleAdmin, Status: 1, SessToken: "pkg-tok"}},
	}
	pkgBytes, err := json.MarshalIndent(&pkgStore, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	pkgName := "backup-seq.tar.gz"
	writeBackupPkg(t, filepath.Join(root, "backups", pkgName), pkgBytes)

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{"trash": 69, "sites": 40}}
	defer func() { db = old }()
	db.Users = []User{{ID: 1, Username: "admin", Password: hashPassword("Cur-Pass-123"), Role: RoleAdmin, Status: 1, SessToken: "cur-tok"}}
	db.Backups = []BackupItem{{ID: 1, Filename: pkgName, Kind: "full"}}
	db.save()

	r := httptest.NewRequest("POST", "/api/backup/1/restore", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{
		UID: 1, Username: "admin", Role: RoleAdmin, Token: "cur-tok",
	}))
	r.SetPathValue("id", "1")
	w := httptest.NewRecorder()
	apiBackupRestore(w, r)

	if w.Code != 200 {
		t.Fatalf("恢复接口出错：%s", w.Body.String())
	}

	// 1) 序号必须跟上台账里现有的最大编号，否则下一个新建站点会顶着 28 号
	if db.Seq["sites"] < 28 {
		t.Fatalf("站点序号退回到 %d，下一个建站会顶掉已有的 28 号", db.Seq["sites"])
	}

	// 2) 恢复时挪进回收站的旧台账，必须能在回收站里看见 ——
	//    看不见就是一个占着盘、还删不掉的孤儿文件
	if len(db.Trash) == 0 {
		t.Fatal("恢复后回收站里一条记录都没有，那份旧台账成了看不见、清不掉的孤儿")
	}
	last := db.Trash[len(db.Trash)-1]
	if _, err := os.Stat(trashItemPath(last.ID)); err != nil {
		t.Fatalf("回收站记录指向的文件不在：%v", err)
	}
	if db.Seq["trash"] < last.ID {
		t.Fatalf("回收站序号 %d 比最后一条记录 %d 还小，下次取号会撞上它", db.Seq["trash"], last.ID)
	}

	// 3) 当前这个人的密码还得能进
	if u := db.findUser("admin"); u == nil || !checkPassword(u.Password, "Cur-Pass-123") {
		t.Fatal("恢复完当前账号的密码被换掉了")
	}
}

// 删站点时目录挪不动，界面必须说实话，不能报「文件在回收站里」。
// stubRootCommands 把需要 root 的步骤（往系统 nginx 目录塞配置、nginx -t、重载）换成假的，
// 一律当成功，并把发过的命令记下来给断言用。
// 为什么必须这么做：这些测试在 CI 的干净机器上跑，那上面 nginx 未必在运行，
// 真去调就会拿到"nginx 没在运行"，测试跟着红——那是环境差异，不是代码坏了。
func stubRootCommands(t *testing.T) *[][]string {
	t.Helper()
	var calls [][]string
	old := runRootHook
	runRootHook = func(bin string, args []string, timeout time.Duration) (string, int, error) {
		calls = append(calls, append([]string{bin}, args...))
		return "", 0, nil
	}
	t.Cleanup(func() { runRootHook = old })
	return &calls
}

func TestSiteDeleteSaysTruthWhenDirStuck(t *testing.T) {
	stubRootCommands(t)
	root := t.TempDir()
	oldData, oldDB, oldWeb := DataDir, db, NginxWebRoot
	DataDir = root
	NginxWebRoot = filepath.Join(root, "wwwroot")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { DataDir, db, NginxWebRoot = oldData, oldDB, oldWeb }()

	if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nginxConfDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	siteDir := filepath.Join(NginxWebRoot, "stuck")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 回收站根做成一个普通文件：不管怎么挪都会失败
	if err := os.WriteFile(trashRoot(), []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 故意不放 nginx 配置：让流程越过配置那一步，直奔站点目录
	db.Sites = []Site{{ID: 7, Name: "stuck", RootPath: siteDir}}
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "t"}}

	r := httptest.NewRequest("DELETE", "/api/sites/7", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{UID: 1, Username: "admin", Role: RoleAdmin, Token: "t"}))
	r.SetPathValue("id", "7")
	w := httptest.NewRecorder()
	apiSitesDelete(w, r)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)

	if resp.Code != 0 {
		t.Fatalf("目录挪不动不该拦下整个删除：%s", w.Body.String())
	}
	if strings.Contains(resp.Msg, "文件在回收站里") {
		t.Fatalf("目录明明没挪走，却告诉用户进了回收站：%s", resp.Msg)
	}
	if !strings.Contains(resp.Msg, "网站目录没挪进回收站") {
		t.Fatalf("没跟用户说目录没挪走：%s", resp.Msg)
	}
	if _, err := os.Stat(siteDir); err != nil {
		t.Fatal("说没挪走，结果目录真没了，前后对不上")
	}
	if len(db.Sites) != 0 {
		t.Fatal("站点台账没删掉")
	}
}

// 删站时本地配置直接清掉：回收站只认站点目录内的路径，
// 配置放进去永远还不回来，留着只会堆一堆点不动的「还原」。
func TestSiteDeleteDropsConf(t *testing.T) {
	calls := stubRootCommands(t)
	root := t.TempDir()
	oldData, oldDB, oldWeb := DataDir, db, NginxWebRoot
	DataDir = root
	NginxWebRoot = filepath.Join(root, "wwwroot")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { DataDir, db, NginxWebRoot = oldData, oldDB, oldWeb }()

	if err := os.MkdirAll(NginxWebRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nginxConfDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(nginxConfDir(), "gone.conf")
	if err := os.WriteFile(conf, []byte("server{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	db.Sites = []Site{{ID: 7, Name: "gone"}}
	db.Users = []User{{ID: 1, Username: "admin", Role: RoleAdmin, Status: 1, SessToken: "t"}}

	r := httptest.NewRequest("DELETE", "/api/sites/7", nil)
	r = r.WithContext(context.WithValue(r.Context(), sessKey, &Session{UID: 1, Username: "admin", Role: RoleAdmin, Token: "t"}))
	r.SetPathValue("id", "7")
	w := httptest.NewRecorder()
	apiSitesDelete(w, r)

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Code != 0 {
		t.Fatalf("删站没成功：%s", w.Body.String())
	}
	// 系统 nginx 里那份也得摘掉，不然删了站配置还挂在 nginx 上
	wantRm := filepath.Join(systemNginxConfDir, "sanyi-gone.conf")
	found := false
	for _, c := range *calls {
		if len(c) >= 3 && c[0] == "rm" && c[1] == "-f" && c[2] == wantRm {
			found = true
		}
	}
	if !found {
		t.Fatalf("没去系统 nginx 目录摘配置，发过的命令：%v", *calls)
	}
	if _, err := os.Stat(conf); err == nil {
		t.Fatal("配置应该直接删掉，不该留在盘上")
	}
	if len(db.Sites) != 0 {
		t.Fatal("台账没删掉")
	}
}

// ===== 原 trash_keep_test.go =====
// trashEnv 把回收站根挪到临时目录，并造出 n 条台账 + 磁盘条目。
func trashEnv(t *testing.T, names ...string) []TrashItem {
	t.Helper()
	dir := t.TempDir()
	oldData, oldPath, oldDB := DataDir, DBPath, db
	DataDir = dir
	DBPath = filepath.Join(dir, "store.json")
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { DataDir, DBPath, db = oldData, oldPath, oldDB })
	if err := os.MkdirAll(trashRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	var items []TrashItem
	for i, n := range names {
		id := i + 1
		p := trashItemPath(id)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "f.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		it := TrashItem{ID: id, Name: n, OriginalPath: "/tmp/" + n, IsDir: true,
			DeletedAt: time.Now(), ExpireAt: time.Now().Add(24 * time.Hour)}
		items = append(items, it)
		db.Trash = append(db.Trash, it)
	}
	return items
}

// 有一条删不掉时，清空回收站不能把它的台账一起抹掉：
// 否则那份东西还在磁盘上占地方，页面上再也看不到、也没法再删。
func TestEmptyTrashKeepsUndeletable(t *testing.T) {
	trashEnv(t, "a", "b")
	orig := trashRemoveAll
	defer func() { trashRemoveAll = orig }()
	trashRemoveAll = func(p string) error {
		if filepath.Base(p) == "2" {
			return errors.New("文件正被占用")
		}
		return os.RemoveAll(p)
	}
	removed, kept := emptyTrash()
	if removed != 1 || len(kept) != 1 || kept[0] != "b" {
		t.Fatalf("清掉的/留下的不对：removed=%d kept=%v", removed, kept)
	}
	if len(db.Trash) != 1 || db.Trash[0].Name != "b" {
		t.Fatalf("删不掉的那条台账被抹掉了，磁盘上那份就成了隐形占用：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(2)); err != nil {
		t.Fatal("删不掉的条目磁盘上也不见了，测试现场不对")
	}
}

// 到期自动清理：删不掉就留着下一轮再试，不能只删台账。
func TestPurgeExpiredKeepsUndeletable(t *testing.T) {
	items := trashEnv(t, "old")
	orig := trashRemoveAll
	defer func() { trashRemoveAll = orig }()
	trashRemoveAll = func(p string) error { return errors.New("权限不对") }
	db.Trash[0].ExpireAt = time.Now().Add(-time.Hour)
	purgeExpiredTrash()
	if len(db.Trash) != 1 {
		t.Fatalf("到期但删不掉，台账不该消失：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(items[0].ID)); err != nil {
		t.Fatal("磁盘条目没了，测试现场不对")
	}
}

// 能删的照旧删干净。
func TestPurgeExpiredRemovesWhenOk(t *testing.T) {
	trashEnv(t, "old")
	db.Trash[0].ExpireAt = time.Now().Add(-time.Hour)
	purgeExpiredTrash()
	if len(db.Trash) != 0 {
		t.Fatalf("该清的没清：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(1)); !os.IsNotExist(err) {
		t.Fatal("台账清了，磁盘上还留着")
	}
}

// 磁盘上有一份、台账里没有的回收站条目：页面上永远看不到，也不会被
// 30 天到期清理碰到（清理只认台账）。必须能被列出来、也能一键清掉。
func TestOrphanTrashDetectAndPurge(t *testing.T) {
	trashEnv(t, "known")
	// 多造两个"台账里没有"的条目，编号跟已有的错开
	for _, id := range []int{901, 902} {
		p := trashItemPath(id)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "x.bin"), []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ids, bytes := orphanTrashStats()
	if len(ids) != 2 || ids[0] != 901 || ids[1] != 902 {
		t.Fatalf("孤儿没认出来：%v", ids)
	}
	if bytes != 10 {
		t.Fatalf("孤儿占用算错了：%d", bytes)
	}
	removed, freed := purgeOrphanTrash()
	if removed != 2 || freed != 10 {
		t.Fatalf("清理结果不对：removed=%d freed=%d", removed, freed)
	}
	// 台账里那条不许被碰到
	if _, err := os.Stat(trashItemPath(1)); err != nil {
		t.Fatal("有台账的条目被误删了")
	}
	if len(orphanTrashItems()) != 0 {
		t.Fatal("清完还剩孤儿")
	}
}

// 彻底删除：先删磁盘，删成功了才摘记录。
// 反过来的话，几个 G 的目录删到一半失败，记录已经没了，剩下的半个目录就再也找不到。
func TestPurgeTrashKeepsRecordWhenRemoveFails(t *testing.T) {
	trashEnv(t, "big")
	orig := trashRemoveAll
	defer func() { trashRemoveAll = orig }()
	trashRemoveAll = func(p string) error { return errors.New("删到一半失败") }
	if err := purgeTrash(1); err == nil {
		t.Fatal("删不掉却回成功了")
	}
	if len(db.Trash) != 1 {
		t.Fatal("磁盘没删干净，台账却已经摘掉了——剩下的半个目录就永远找不到了")
	}
	if _, err := os.Stat(trashItemPath(1)); err != nil {
		t.Fatal("磁盘条目不该消失")
	}
}

// 正常情况：磁盘和台账一起清掉。
func TestPurgeTrashRemovesBoth(t *testing.T) {
	trashEnv(t, "a", "b")
	if err := purgeTrash(1); err != nil {
		t.Fatalf("正常删除报错了：%v", err)
	}
	if len(db.Trash) != 1 || db.Trash[0].ID != 2 {
		t.Fatalf("台账摘错了：%+v", db.Trash)
	}
	if _, err := os.Stat(trashItemPath(1)); !os.IsNotExist(err) {
		t.Fatal("磁盘上还留着")
	}
	if _, err := os.Stat(trashItemPath(2)); err != nil {
		t.Fatal("不该动到别的条目")
	}
}

// ===== 原 trash_janitor_test.go =====
// 页面写着"30 天到期自动清"。如果只在启动时清一次，长期不重启就是个空承诺，
// 回收站会一直吃磁盘，用户根本不知道空间去哪了。
func TestPurgeExpiredTrashRemovesOnlyExpired(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			old := TrashItem{ID: 1, Name: "old.txt", IsDir: false}
			old.ExpireAt = time.Now().Add(-48 * time.Hour)
			fresh := TrashItem{ID: 2, Name: "fresh.txt", IsDir: false}
			fresh.ExpireAt = time.Now().Add(48 * time.Hour)
			db.Trash = []TrashItem{old, fresh}

			// 两条都在盘上造出来
			for _, id := range []int{1, 2} {
				_ = os.MkdirAll(trashItemPath(id), 0o700)
				_ = os.WriteFile(trashItemPath(id)+"/f.txt", []byte("x"), 0o600)
			}

			purgeExpiredTrash()

			if len(db.Trash) != 1 || db.Trash[0].ID != 2 {
				t.Fatalf("清理后应该只剩第 2 条，实际 %+v", db.Trash)
			}
			if _, err := os.Lstat(trashItemPath(1)); !os.IsNotExist(err) {
				t.Fatal("过期那条的文件还在盘上，等于没清")
			}
			if _, err := os.Lstat(trashItemPath(2)); err != nil {
				t.Fatal("没过期的那条被误删了")
			}
		})
	})
}
