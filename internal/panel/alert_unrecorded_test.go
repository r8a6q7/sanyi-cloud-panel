package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 网站根目录下多出来的目录要报出来；台账里有的、点开头的都不算。
func TestAlertUnrecordedDirs(t *testing.T) {
	oldRoot, oldDB := NginxWebRoot, db
	defer func() { NginxWebRoot, db = oldRoot, oldDB }()

	root := t.TempDir()
	NginxWebRoot = root
	for _, n := range []string{"known", "stray1", "stray2", ".well-known"} {
		if err := os.MkdirAll(filepath.Join(root, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db = &Store{Sites: []Site{{Name: "known"}}}

	got := alertUnrecordedDirs()
	if len(got) != 1 {
		t.Fatalf("该报一条，实际 %d 条", len(got))
	}
	a := got[0]
	if a.Key != "site:unrecorded" {
		t.Fatalf("key 不对：%q", a.Key)
	}
	if !strings.Contains(a.Title, "2 个") {
		t.Fatalf("标题里的数量不对：%q", a.Title)
	}
	if !strings.Contains(a.Detail, "stray1") || !strings.Contains(a.Detail, "stray2") {
		t.Fatalf("没把多余目录列出来：%q", a.Detail)
	}
	if strings.Contains(a.Detail, "known") || strings.Contains(a.Detail, "well-known") {
		t.Fatalf("把不该列的也列了：%q", a.Detail)
	}
}

// 一个都不多的时候不报。
func TestAlertUnrecordedDirsClean(t *testing.T) {
	oldRoot, oldDB := NginxWebRoot, db
	defer func() { NginxWebRoot, db = oldRoot, oldDB }()

	root := t.TempDir()
	NginxWebRoot = root
	if err := os.MkdirAll(filepath.Join(root, "only"), 0o755); err != nil {
		t.Fatal(err)
	}
	db = &Store{Sites: []Site{{Name: "only"}}}
	if got := alertUnrecordedDirs(); len(got) != 0 {
		t.Fatalf("没有多余目录时不该报，实际 %+v", got)
	}
}

// 根目录本身不存在（演示模式、没装 nginx）时不能报，也不能崩。
func TestAlertUnrecordedDirsMissingRoot(t *testing.T) {
	oldRoot, oldDB := NginxWebRoot, db
	defer func() { NginxWebRoot, db = oldRoot, oldDB }()

	NginxWebRoot = filepath.Join(t.TempDir(), "nope")
	db = &Store{}
	if got := alertUnrecordedDirs(); len(got) != 0 {
		t.Fatalf("目录不存在时不该报，实际 %+v", got)
	}
}
