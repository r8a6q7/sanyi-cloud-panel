// 导入预检测试。核心要求只有一条：会撞车的东西必须在动手之前拦住，
// 而不是导到一半才发现「这个域名本机已经有了」。
package panel

import (
	"os"
	"path/filepath"
	"testing"
)

func hasBlock(issues []importIssue, sub string) bool {
	for _, it := range issues {
		if it.Level == "block" && containsStr(it.Text, sub) {
			return true
		}
	}
	return false
}

func hasWarn(issues []importIssue, sub string) bool {
	for _, it := range issues {
		if it.Level == "warn" && containsStr(it.Text, sub) {
			return true
		}
	}
	return false
}

func containsStr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestPrecheckImportBlocksDuplicateSiteName(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Name: "shop", Domain: "shop.example.com"}}
		xdir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(xdir, "files", "shop"), 0o755)

		man := &backupManifest{Kind: "selective", Sites: []manifestSite{{Name: "shop", Domain: "shop.example.com"}}}
		issues := precheckImport(man, xdir)
		if !hasBlock(issues, "已经有了") {
			t.Fatalf("重名站没拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportBlocksDomainClash(t *testing.T) {
	withTestDB(t, func() {
		db.Sites = []Site{{Name: "old", Domain: "www.shop.example.com"}}
		xdir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(xdir, "files", "shop"), 0o755)

		// 域名只是大小写/www 不同，也算撞车——nginx 会把它当同一个
		man := &backupManifest{Kind: "selective", Sites: []manifestSite{{Name: "shop", Domain: "shop.example.com"}}}
		issues := precheckImport(man, xdir)
		if !hasBlock(issues, "域名") {
			t.Fatalf("域名冲突没拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportBlocksExistingDB(t *testing.T) {
	withTestDB(t, func() {
		db.Dbs = []Database{{Name: "shopdb"}}
		man := &backupManifest{Kind: "selective", Databases: []manifestDB{{Name: "shopdb"}}}
		issues := precheckImport(man, t.TempDir())
		if !hasBlock(issues, "数据库") {
			t.Fatalf("同名库没拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportMissingSiteFiles(t *testing.T) {
	withTestDB(t, func() {
		man := &backupManifest{Kind: "selective", Sites: []manifestSite{{Name: "empty"}}}
		issues := precheckImport(man, t.TempDir())
		if !hasBlock(issues, "没有") {
			t.Fatalf("包里没文件应当拦住：%+v", issues)
		}
	})
}

func TestPrecheckImportCleanPackagePasses(t *testing.T) {
	withTestDB(t, func() {
		xdir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(xdir, "files", "shop"), 0o755)
		_ = os.MkdirAll(filepath.Join(xdir, "sql"), 0o755)
		_ = os.WriteFile(filepath.Join(xdir, "sql", "shopdb.sql"), []byte("select 1"), 0o600)

		man := &backupManifest{Kind: "selective",
			Sites:     []manifestSite{{Name: "shop", Domain: "shop.example.com"}},
			Databases: []manifestDB{{Name: "shopdb", Account: "shopdb", Password: "x", SiteName: "shop"}},
			Crons:     []manifestCron{{Name: "备份", Timing: "0 3 * * *", Command: "/bin/true", Status: 1}},
		}
		for _, it := range precheckImport(man, xdir) {
			if it.Level == "block" {
				t.Fatalf("干净的包不该被拦：%s", it.Text)
			}
		}
	})
}

func TestPrecheckImportBadCronTimingWarns(t *testing.T) {
	withTestDB(t, func() {
		man := &backupManifest{Kind: "selective",
			Crons: []manifestCron{{Name: "坏任务", Timing: "每天三点", Command: "/bin/true"}}}
		issues := precheckImport(man, t.TempDir())
		if !hasWarn(issues, "时间格式") {
			t.Fatalf("坏的时间表达式应当只是警告并跳过：%+v", issues)
		}
	})
}
