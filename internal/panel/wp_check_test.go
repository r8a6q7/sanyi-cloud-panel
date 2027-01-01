package panel

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 体检的每一档判定都单独测：这些判断直接决定用户看到"能用"还是"不能用"，
// 判错一次比不做更坏——他会以为站是好的。

func TestParseIniSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"128M", 128},
		{"256m", 256},
		{"1G", 1024},
		{"2g", 2048},
		{"512K", 0},
		{"-1", -1},
		{"", 0},
		{"abc", 0},
		{`"128M"`, 128},
		{"134217728", 128}, // 不带单位按字节
		{"67108864", 64},
	}
	for _, c := range cases {
		if got := parseIniSize(c.in); got != c.want {
			t.Errorf("parseIniSize(%q) = %d，应为 %d", c.in, got, c.want)
		}
	}
}

func TestJudgeExts(t *testing.T) {
	all := map[string]bool{"mysqli": true, "curl": true, "mbstring": true, "zip": true, "gd": true}
	if it := judgeExts(all); it.Status != healthOK {
		t.Fatalf("全都装了应该 ok，实际 %s：%s", it.Status, it.Detail)
	}

	noGd := map[string]bool{"mysqli": true, "curl": true, "mbstring": true, "zip": true}
	it := judgeExts(noGd)
	if it.Status != healthWarn {
		t.Fatalf("只缺 gd 应该 warn，实际 %s", it.Status)
	}
	if !strings.Contains(it.Detail, "gd") {
		t.Fatalf("得说清缺的是 gd，实际：%s", it.Detail)
	}

	noMysql := map[string]bool{"curl": true, "mbstring": true, "zip": true, "gd": true}
	it = judgeExts(noMysql)
	if it.Status != healthBad {
		t.Fatalf("缺 mysqli 应该 bad，实际 %s", it.Status)
	}
	if !strings.Contains(it.Detail, "mysqli") {
		t.Fatalf("得说清缺的是 mysqli，实际：%s", it.Detail)
	}

	// 一个都没装：不能崩，也不能只报一个
	if it := judgeExts(map[string]bool{}); it.Status != healthBad {
		t.Fatalf("空表应该 bad，实际 %s", it.Status)
	}
}

func TestJudgeMem(t *testing.T) {
	cases := []struct {
		mb   int64
		want string
	}{
		{-1, healthOK},
		{0, healthOK},
		{64, healthWarn},
		{127, healthWarn},
		{128, healthOK},
		{256, healthOK},
	}
	for _, c := range cases {
		if it := judgeMem(c.mb); it.Status != c.want {
			t.Errorf("%dM 应该是 %s，实际 %s", c.mb, c.want, it.Status)
		}
	}
}

func TestJudgeHome(t *testing.T) {
	wpBody := `<html><head><link href="/wp-content/themes/x/style.css"></head></html>`
	cases := []struct {
		name string
		code int
		body string
		err  error
		want string
	}{
		{"正常", 200, wpBody, nil, healthOK},
		{"502", 502, "", nil, healthBad},
		{"500", 500, "", nil, healthBad},
		{"连不上", 0, "", errors.New("connection refused"), healthBad},
		{"404", 404, "", nil, healthWarn},
		{"空白页", 200, "   ", nil, healthWarn},
		{"不是 WP", 200, "<html>nginx 欢迎页</html>", nil, healthWarn},
	}
	for _, c := range cases {
		it := judgeHome(c.code, c.body, c.err, "127.0.0.1:80")
		if it.Status != c.want {
			t.Errorf("%s：应该 %s，实际 %s（%s）", c.name, c.want, it.Status, it.Detail)
		}
	}
}

func TestWorstOfAndSummary(t *testing.T) {
	items := []WPHealthItem{
		{Label: "网站文件", Status: healthOK},
		{Label: "PHP 扩展", Status: healthWarn},
	}
	if lv := worstOf(items); lv != healthWarn {
		t.Fatalf("有一条 warn 整体就是 warn，实际 %s", lv)
	}
	items = append(items, WPHealthItem{Label: "首页能不能打开", Status: healthBad})
	if lv := worstOf(items); lv != healthBad {
		t.Fatalf("有一条 bad 整体就是 bad，实际 %s", lv)
	}
	sum := summarizeHealth(healthBad, items)
	if !strings.Contains(sum, "首页能不能打开") {
		t.Fatalf("坏的那几项要点名，实际：%s", sum)
	}
	if s := summarizeHealth(healthOK, []WPHealthItem{{Status: healthOK}}); !strings.Contains(s, "正常") {
		t.Fatalf("全绿要说正常，实际：%s", s)
	}
}

func TestHealthFiles(t *testing.T) {
	root := t.TempDir()
	if it := healthFiles(root); it.Status != healthBad {
		t.Fatalf("空目录应该 bad（访问会 403），实际 %s", it.Status)
	}
	// 有网页但没 WordPress：那是纯网页站，不是毛病，只提醒不报警
	_ = os.WriteFile(filepath.Join(root, "index.html"), []byte("hi"), 0o644)
	if it := healthFiles(root); it.Status != healthWarn {
		t.Fatalf("纯网页站应该 warn，实际 %s", it.Status)
	}
	_ = os.Remove(filepath.Join(root, "index.html"))
	for _, f := range []string{"wp-config.php", "wp-includes/version.php", "wp-admin/index.php"} {
		p := filepath.Join(root, f)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("x"), 0o644)
	}
	if it := healthFiles(root); it.Status != healthOK {
		t.Fatalf("文件齐了应该 ok，实际 %s：%s", it.Status, it.Detail)
	}
	// 缺一个核心文件也要报出来，不能"大致齐了就算好的"
	_ = os.Remove(filepath.Join(root, "wp-includes/version.php"))
	it := healthFiles(root)
	if it.Status != healthBad || !strings.Contains(it.Detail, "version.php") {
		t.Fatalf("缺文件要报具体是哪个，实际 %s：%s", it.Status, it.Detail)
	}
}

func TestHealthPHPOn(t *testing.T) {
	// WordPress 站没开 PHP：页面会把源码吐出来，必须报 bad
	if it := healthPHPOn(Site{PHPEnabled: 0}, true); it.Status != healthBad {
		t.Fatalf("WordPress 站没开 PHP 应该 bad，实际 %s", it.Status)
	}
	// 纯网页站没开 PHP：完全正常，不能吓人
	if it := healthPHPOn(Site{PHPEnabled: 0}, false); it.Status != healthOK {
		t.Fatalf("纯网页站没开 PHP 应该 ok，实际 %s：%s", it.Status, it.Detail)
	}
	if it := healthPHPOn(Site{PHPEnabled: 1, PHPVersion: ""}, true); it.Status != healthBad {
		t.Fatalf("开了但没版本应该 bad，实际 %s", it.Status)
	}
	if it := healthPHPOn(Site{PHPEnabled: 1, PHPVersion: "8.3"}, true); it.Status != healthOK {
		t.Fatalf("正常应该 ok，实际 %s", it.Status)
	}
}

func TestWPInstalled(t *testing.T) {
	root := t.TempDir()
	if wpInstalled(root) {
		t.Fatal("空目录不该算装了 WordPress")
	}
	_ = os.WriteFile(filepath.Join(root, "wp-config.php"), []byte("x"), 0o644)
	if !wpInstalled(root) {
		t.Fatal("有 wp-config.php 就该算装了 WordPress")
	}
	if wpInstalled("") {
		t.Fatal("空路径必须返回 false，不能去撞根目录")
	}
}

func TestHealthDBNil(t *testing.T) {
	// 没配库要直说，不能拿 nil 去连然后报一个看不懂的错
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "wp-config.php"),
		[]byte(`<?php define( 'DB_HOST', 'localhost' );`), 0o644); err != nil {
		t.Fatal(err)
	}
	it := healthDB(nil, dir)
	if it.Status != healthBad || !strings.Contains(it.Detail, "数据库") {
		t.Fatalf("没配库应该 bad 并说清，实际 %s：%s", it.Status, it.Detail)
	}
}

// 台账里没这条、但 wp-config 指着别人那台机器：这是用户把外部库「忘掉」了。
// 站其实跑得好好的，不能喊"没有配数据库、去重装 WordPress"。
func TestHealthDBForgottenExternal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "wp-config.php"),
		[]byte(`<?php define( 'DB_HOST', '10.1.0.9:3306' );`), 0o644); err != nil {
		t.Fatal(err)
	}
	it := healthDB(nil, dir)
	if it.Status == healthBad {
		t.Fatalf("站还在用外部库，不该报坏：%s", it.Detail)
	}
	if !strings.Contains(it.Detail, "10.1.0.9") {
		t.Fatalf("该把库地址说出来，实际：%s", it.Detail)
	}
	if strings.Contains(it.Fix, "重装") {
		t.Fatalf("不该劝人重装：%s", it.Fix)
	}
}

func TestIsLocalDBHost(t *testing.T) {
	local := []string{"localhost", "127.0.0.1", "127.0.0.1:3306", "localhost:/tmp/mysql.sock", "::1"}
	for _, h := range local {
		if !isLocalDBHost(h) {
			t.Fatalf("「%s」该算本机", h)
		}
	}
	for _, h := range []string{"10.1.0.9", "db.example.com", "10.1.0.9:3307", ""} {
		if isLocalDBHost(h) {
			t.Fatalf("「%s」不该算本机", h)
		}
	}
}

func TestPlainErr(t *testing.T) {
	cases := []struct{ msg, want string }{
		{"dial tcp 127.0.0.1:3306: connect: connection refused", "服务没在跑"},
		{"Access denied for user 'x'@'localhost'", "账号或密码不对"},
		{"Unknown database 'demo'", "库不存在"},
		{"read tcp: i/o timeout", "没回应"},
	}
	for _, c := range cases {
		got := plainErr(errors.New(c.msg))
		if !strings.Contains(got, c.want) {
			t.Errorf("%q 应翻成含「%s」，实际：%s", c.msg, c.want, got)
		}
		// 不能把原始技术串直接漏给用户
		if strings.Contains(got, "dial tcp") || strings.Contains(got, "Access denied") {
			t.Errorf("%q 翻完还带着技术原文：%s", c.msg, got)
		}
	}
	if plainErr(nil) != "" {
		t.Error("nil 应该返回空串")
	}
}
