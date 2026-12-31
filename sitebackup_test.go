package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// siteAutoTestEnv 把数据目录挪到临时目录，并给一份干净的台账。
func siteAutoTestEnv(t *testing.T) string {
	t.Helper()
	oldDir := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = oldDir })
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	t.Cleanup(func() { db = old })
	return DataDir
}

func TestSiteAutoDefaults(t *testing.T) {
	if got := siteAutoTiming(SiteAdv{}); got != siteAutoTimingDefault {
		t.Fatalf("没填过周期该用默认 %q，拿到 %q", siteAutoTimingDefault, got)
	}
	if got := siteAutoKeep(SiteAdv{}); got != siteAutoKeepDefault {
		t.Fatalf("没填过份数该用默认 %d，拿到 %d", siteAutoKeepDefault, got)
	}
	if got := siteAutoKeep(SiteAdv{AutoBackupKeep: 999}); got != siteAutoKeepMax {
		t.Fatalf("份数超过上限该收在 %d，拿到 %d", siteAutoKeepMax, got)
	}
	if got := siteAutoTiming(SiteAdv{AutoBackupTiming: "  0 3 * * *  "}); got != "0 3 * * *" {
		t.Fatalf("填过的周期该原样用（去掉两边空格），拿到 %q", got)
	}
}

func TestSiteAutoCheck(t *testing.T) {
	if why := siteAutoCheck("30 4 * * *", 3); why != "" {
		t.Fatalf("合法周期被拦下：%s", why)
	}
	cases := []struct {
		timing string
		keep   int
		want   string
	}{
		{"", 3, "不能空"},
		{"每天4点", 3, "五段"},
		{"0 3 * *", 3, "五段"},
		{"0 3 * * mon", 3, "认不出来"},
		{"0 3 * * *", 0, "保留份数"},
		{"0 3 * * *", siteAutoKeepMax + 1, "保留份数"},
	}
	for _, c := range cases {
		why := siteAutoCheck(c.timing, c.keep)
		if why == "" {
			t.Fatalf("%q / %d 该被拦下，却放过了", c.timing, c.keep)
		}
		if !strings.Contains(why, c.want) {
			t.Fatalf("%q / %d 的提示该提到 %q，实际是 %q", c.timing, c.keep, c.want, why)
		}
	}
}

func TestDueSiteAutoBackups(t *testing.T) {
	siteAutoTestEnv(t)
	db.Sites = []Site{
		{Name: "on", Status: 1, Adv: SiteAdv{AutoBackup: 1}},
		{Name: "off", Status: 1, Adv: SiteAdv{AutoBackup: 0}},
		{Name: "stopped", Status: 0, Adv: SiteAdv{AutoBackup: 1}},
		{Name: "othertime", Status: 1, Adv: SiteAdv{AutoBackup: 1, AutoBackupTiming: "0 15 * * *"}},
	}
	at := time.Date(2026, 1, 1, 4, 30, 0, 0, time.Local)
	got := dueSiteAutoBackups(at)
	if len(got) != 1 || got[0] != "on" {
		t.Fatalf("4:30 这一刻只该备份开着的站 on，拿到 %v", got)
	}

	// 同一分钟再扫一次不能重复备
	db.Sites[0].Adv.AutoBackupLastRun = "2026-01-01 04:30"
	if got := dueSiteAutoBackups(at); len(got) != 0 {
		t.Fatalf("这一分钟已经跑过，不该再挑出来，拿到 %v", got)
	}
	// 到了别的站的时间就轮到它
	at2 := time.Date(2026, 1, 1, 15, 0, 0, 0, time.Local)
	got2 := dueSiteAutoBackups(at2)
	if len(got2) != 1 || got2[0] != "othertime" {
		t.Fatalf("15:00 该轮到 othertime，拿到 %v", got2)
	}
}

func TestPruneSiteAutoBackupsKeepsNewest(t *testing.T) {
	siteAutoTestEnv(t)
	var names []string
	for i := 1; i <= 5; i++ {
		fn := "auto-web1-2026010" + itoa(i) + "-0430.tar.gz"
		if err := os.WriteFile(filepath.Join(backupsDir(), fn), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		names = append(names, fn)
		db.Backups = append(db.Backups, BackupItem{
			ID: i, Filename: fn, Kind: "site-auto", Scope: "web1",
			CreatedAt: "2026-01-0" + itoa(i) + " 04:30:00",
		})
	}
	// 一份手动备份：清理时必须原样留着，那是用户自己点的
	manual := "backup-20260106-120000.tar.gz"
	if err := os.WriteFile(filepath.Join(backupsDir(), manual), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.Backups = append(db.Backups, BackupItem{ID: 99, Filename: manual, Kind: "full", CreatedAt: "2026-01-06 12:00:00"})

	db.Sites = []Site{{Name: "web1", Status: 1, Adv: SiteAdv{AutoBackup: 1}}}
	dropped := pruneSiteAutoBackupsLocked("web1", 2)
	if dropped != 3 {
		t.Fatalf("5 份留 2 份该删 3 份，实际删了 %d", dropped)
	}
	var autos []string
	for _, b := range db.Backups {
		if b.Kind == "site-auto" {
			autos = append(autos, b.Filename)
		}
	}
	if len(autos) != 2 {
		t.Fatalf("该剩 2 份自动备份，实际 %v", autos)
	}
	// 留下的是最新的两份
	if autos[0] != names[3] || autos[1] != names[4] {
		t.Fatalf("该留最新两份 %v，实际留了 %v", names[3:], autos)
	}
	// 老的三份文件真的删了
	for i := 0; i < 3; i++ {
		if _, err := os.Stat(filepath.Join(backupsDir(), names[i])); !os.IsNotExist(err) {
			t.Fatalf("老备份 %s 该被删掉", names[i])
		}
	}
	// 手动那份一个字都不能动
	if _, err := os.Stat(filepath.Join(backupsDir(), manual)); err != nil {
		t.Fatalf("手动备份被误删了：%v", err)
	}
	foundManual := false
	for _, b := range db.Backups {
		if b.Filename == manual {
			foundManual = true
		}
	}
	if !foundManual {
		t.Fatal("手动备份的台账记录被误删了")
	}
}

func TestSiteAutoStatusTexts(t *testing.T) {
	if s := siteAutoStatus(SiteAdv{}); s != "" {
		t.Fatalf("关着的站不该有状态文字，拿到 %q", s)
	}
	if s := siteAutoStatus(SiteAdv{AutoBackup: 1}); !strings.Contains(s, "还没跑过") {
		t.Fatalf("开着但没跑过该说还没跑过，拿到 %q", s)
	}
	if s := siteAutoStatus(SiteAdv{AutoBackup: 1, AutoBackupLastErr: "磁盘满了"}); !strings.Contains(s, "上次没成") {
		t.Fatalf("失败该说没成并带原因，拿到 %q", s)
	}
	if s := siteAutoStatus(SiteAdv{AutoBackup: 1, AutoBackupLastOK: "2026-01-01 04:30", AutoBackupLastSize: 2048}); !strings.Contains(s, "上次成功") {
		t.Fatalf("成功该说上次成功，拿到 %q", s)
	}
}
