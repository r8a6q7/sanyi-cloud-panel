package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleWpConfig = `<?php
define( 'DB_NAME', 'wpdb1' );
define( 'DB_USER', 'wpdb1' );
define( 'DB_PASSWORD', 'old-pass-1' );
define( 'DB_HOST', 'localhost' );
`

// 改库密码必须顺手改掉网站的 wp-config.php，不然 WordPress 当场白屏，
// 而面板只说"密码已改好"，用户完全不知道还要去改哪个文件。
func TestSyncWordPressDBPassword(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := syncWordPressDBPassword(root, "wpdb1", "New-Pass-2026")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if len(got) != 1 || got[0] != p {
		t.Fatalf("改的文件不对：%v", got)
	}
	raw, _ := os.ReadFile(p)
	txt := string(raw)
	if !strings.Contains(txt, `define( 'DB_PASSWORD', 'New-Pass-2026' );`) {
		t.Fatalf("密码没写进去：%s", txt)
	}
	// 别的行一个都不能动
	if !strings.Contains(txt, `define( 'DB_NAME', 'wpdb1' );`) || !strings.Contains(txt, `define( 'DB_HOST', 'localhost' );`) {
		t.Fatalf("别的配置被改坏了：%s", txt)
	}
	// 旧文件要留底，改错了能退
	baks, _ := filepath.Glob(p + ".sanyi-bak-*")
	if len(baks) != 1 {
		t.Fatalf("应该留一份备份，实际 %d 份", len(baks))
	}
	bak, _ := os.ReadFile(baks[0])
	if !strings.Contains(string(bak), "old-pass-1") {
		t.Fatal("备份里不是旧内容")
	}
}

// 密码里有单引号、反斜杠：写进 PHP 单引号字符串必须转义，否则 wp-config.php 直接语法错误，整站白屏。
func TestSyncWordPressDBPasswordEscapes(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncWordPressDBPassword(root, "wpdb1", `a'b\c"d`); err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), `define( 'DB_PASSWORD', 'a\'b\\c"d' );`) {
		t.Fatalf("转义不对：%s", raw)
	}
}

// 库名对不上就别动：同一台机器可能放着好几套配置，改错一处就是另一个站白屏。
func TestSyncWordPressDBPasswordSkipsOtherDB(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "wp-config.php")
	if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := syncWordPressDBPassword(root, "otherdb", "New-Pass-2026")
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if len(got) != 0 {
		t.Fatalf("不该改别的库的配置：%v", got)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), "old-pass-1") {
		t.Fatal("文件被改了")
	}
}

// 没有 wp-config.php（纯静态站、或者这个库还没接站）不算错，别拦着用户改密码。
func TestSyncWordPressDBPasswordNoFile(t *testing.T) {
	root := t.TempDir()
	got, err := syncWordPressDBPassword(root, "wpdb1", "New-Pass-2026")
	if err != nil || len(got) != 0 {
		t.Fatalf("没有配置文件时应该安静跳过，实际 %v / %v", got, err)
	}
}

// 有的站根目录一份 wp-config.php、public 子目录又一份（搬迁、换过结构的常见）。
// 以前只改到第一份就收手，另一份还留着旧密码，站点照样白屏。
func TestSyncWordPressDBPasswordBothPlaces(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "public"), 0o750); err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(root, "wp-config.php")
	p2 := filepath.Join(root, "public", "wp-config.php")
	for _, p := range []string{p1, p2} {
		if err := os.WriteFile(p, []byte(sampleWpConfig), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := syncWordPressDBPassword(root, "wpdb1", "Both-Pass-9")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	if len(got) != 2 {
		t.Fatalf("两处都该改，实际只改了 %v", got)
	}
	for _, p := range []string{p1, p2} {
		raw, _ := os.ReadFile(p)
		if !strings.Contains(string(raw), "'Both-Pass-9'") {
			t.Fatalf("%s 没改到：%s", p, raw)
		}
	}
}
