package panel

// 自检从 3 项扩成 7 项之后的回归测试。
//
// 为什么要钉：这七项是"我的面板现在到底好不好"的唯一答案。少一项不是少一行字，
// 是那一类毛病彻底没人看——数据库停了、盘满了、备份一个月没做，面板全绿。
// 每一类都只测"没有的时候怎么说"和"有毛病的时候会不会报"，不去真连公网。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 七项一个都不能少，key 也不能重复（前端按 key 画行）。
func TestRunSelfCheckCoversSevenThings(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			items := runSelfCheck()
			if len(items) != 7 {
				t.Fatalf("应该七项，实际 %d 项：%+v", len(items), items)
			}
			want := []string{"panel", "web", "cert", "db", "disk", "backup", "app"}
			got := map[string]bool{}
			for _, it := range items {
				if it.Name == "" || it.Msg == "" {
					t.Errorf("每一项都要有名字和一句结论，这一项缺：%+v", it)
				}
				if got[it.Key] {
					t.Errorf("key 重复了：%s", it.Key)
				}
				got[it.Key] = true
			}
			for _, k := range want {
				if !got[k] {
					t.Errorf("少了 %s 这一项", k)
				}
			}
		})
	})
}

// 磁盘这项在真实目录上跑：读得出容量就给百分比，读不出就说没测到，不许崩。
func TestCheckDiskSpaceAnswers(t *testing.T) {
	it := checkDiskSpace()
	if it.Key != "disk" || it.Name != "磁盘" || it.Msg == "" {
		t.Fatalf("磁盘这行不像话：%+v", it)
	}
	switch it.Status {
	case stOK, stWarn, stError:
	default:
		t.Fatalf("状态只许这三档，拿到 %q", it.Status)
	}
}

// 没建站就明说"先不用管"，别拿"一次备份都没做过"去吓还没建站的人。
func TestCheckBackupFreshNoSites(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			if it := checkBackupFresh(); it.Status != stOK {
				t.Fatalf("没建站时应该 ok，实际 %+v", it)
			}
		})
	})
}

// 有站、一次整站备份都没有：必须报提醒。只有自选包不算备份过（跟首页那张待办一个口径）。
func TestCheckBackupFreshWarnsWhenNone(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Sites = []Site{{ID: 1, Name: "s1", Domain: "a.com", Status: 1}}
			it := checkBackupFresh()
			if it.Status != stWarn || !strings.Contains(it.Msg, "一次整站备份") {
				t.Fatalf("没备份过应该提醒，实际 %+v", it)
			}
		})
	})
}

// 七天前备份过报提醒，昨天的说正常。
func TestCheckBackupFreshDays(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Sites = []Site{{ID: 1, Name: "s1", Domain: "a.com", Status: 1}}
			db.Backups = []BackupItem{{ID: 1, Kind: "full",
				CreatedAt: time.Now().Add(-8 * 24 * time.Hour).Format("2006-01-02 15:04:05")}}
			if it := checkBackupFresh(); it.Status != stWarn {
				t.Fatalf("八天前备份应该提醒，实际 %+v", it)
			}
			db.Backups = []BackupItem{{ID: 2, Kind: "full",
				CreatedAt: time.Now().Add(-24 * time.Hour).Format("2006-01-02 15:04:05")}}
			if it := checkBackupFresh(); it.Status != stOK {
				t.Fatalf("昨天备份过应该正常，实际 %+v", it)
			}
		})
	})
}

// 没登数据库、没托管应用都说"先不用管"，不能报红。
func TestCheckDatabaseAndAppsEmpty(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			if it := checkDatabase(); it.Status != stOK {
				t.Fatalf("没建库应该 ok，实际 %+v", it)
			}
			if it := checkApps(); it.Status != stOK {
				t.Fatalf("没应用应该 ok，实际 %+v", it)
			}
		})
	})
}

// 一个应用的后端根本连不上：自检要报出来，别等访客看到 502。
func TestCheckAppsReportsDeadBackend(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			db.Apps = []App{{ID: 1, Name: "点单", Domain: "app.a.com", Target: "127.0.0.1:1", Path: "/"}}
			it := checkApps()
			if it.Status != stError || !strings.Contains(it.Msg, "点单") {
				t.Fatalf("后端连不上应该报错，实际 %+v", it)
			}
		})
	})
}

// 地址判定：同一个地址（只差结尾斜杠）算对；不一样必须报出两个地址。
func TestWPAddrVerdict(t *testing.T) {
	if st, _, _ := wpAddrVerdict("https://a.com/", "https://a.com"); st != healthOK {
		t.Fatalf("只差结尾斜杠应该算一致，实际 %q", st)
	}
	st, detail, fix := wpAddrVerdict("http://1.2.3.4:8081", "https://a.com")
	if st != healthWarn {
		t.Fatalf("地址不一致应该 warn，实际 %q", st)
	}
	if !strings.Contains(detail, "http://1.2.3.4:8081") || !strings.Contains(detail, "https://a.com") {
		t.Fatalf("两个地址都要摆出来给用户看：%q", detail)
	}
	if fix == "" {
		t.Fatal("不一致时要给出怎么修")
	}
	if st, _, _ := wpAddrVerdict("", "https://a.com"); st != healthWarn {
		t.Fatalf("库里地址是空的应该 warn，实际 %q", st)
	}
}

// 不是 WordPress 的站，地址这项不能报"没记着地址"，要明说不用管。
func TestHealthWPAddrNonWordPress(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>hi</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	it := healthWPAddr(Site{ID: 1, Name: "static", RootPath: dir, Status: 1, Port: 80})
	if it.Status != healthOK || !strings.Contains(it.Detail, "不是 WordPress") {
		t.Fatalf("纯网页站不该被当成 WordPress 报毛病：%+v", it)
	}
}

// 备份导入的端口判定：没域名 + 80 被占 => 换端口，而且必须说清换成哪个、要放行哪个。
func TestImportSitePortExplains(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			// 已有一个没域名的站占着 80
			db.Sites = []Site{{ID: 1, Name: "occupied", Domain: "", Port: 80, Status: 1}}
			port, note := importSitePort("fresh", "", 80)
			if port == 80 {
				t.Fatalf("80 被占了还给了 80：%d", port)
			}
			if !strings.Contains(note, "IP:"+itoa(port)) || !strings.Contains(note, "安全组") {
				t.Fatalf("换端口必须说清怎么打开、要不要放行：%q", note)
			}

			// 有域名就不动端口
			if p2, n2 := importSitePort("fresh", "a.com", 80); p2 != 80 || n2 != "" {
				t.Fatalf("有域名的站不该换端口：port=%d note=%q", p2, n2)
			}

			// 端口号乱填的按 80 处理
			if p3, _ := importSitePort("fresh", "a.com", 99999); p3 != 80 {
				t.Fatalf("乱填端口应该按 80 算，实际 %d", p3)
			}
		})
	})
}

// 只有一张证书时不能读成"1 张证书都在……"
func TestCountMsgSaysNaturalWords(t *testing.T) {
	if got := countMsg(1, "证书在有效期内。", "%d 张证书都在有效期内。"); got != "证书在有效期内。" {
		t.Fatalf("1 个时该说人话，实际 %q", got)
	}
	if got := countMsg(0, "证书在有效期内。", "%d 张证书都在有效期内。"); got != "证书在有效期内。" {
		t.Fatalf("0 个时也该说人话，实际 %q", got)
	}
	if got := countMsg(3, "证书在有效期内。", "%d 张证书都在有效期内。"); got != "3 张证书都在有效期内。" {
		t.Fatalf("多个时要报数字，实际 %q", got)
	}
}
