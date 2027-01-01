package panel

import (
	"strings"
	"testing"
)

// php.ini 出厂时几乎每一行都是注释，用户真正改了才有非注释行。
// 这一组用例盯的就是"别把注释当生效值"。
func TestIniValue(t *testing.T) {
	raw := `; upload_max_filesize = 2M
upload_max_filesize = 64M
memory_limit = 256M   ; 老张改的
date.timezone = "Asia/Shanghai"
display_errors = Off
`
	cases := map[string]string{
		"upload_max_filesize": "64M",  // 只看非注释那行
		"memory_limit":        "256M", // 行尾注释要切掉
		"date.timezone":       "Asia/Shanghai",
		"display_errors":      "Off",
		"post_max_size":       "", // 压根没写 → 空
	}
	for k, want := range cases {
		if got := iniValue(raw, k); got != want {
			t.Errorf("iniValue(%q) = %q, 期望 %q", k, got, want)
		}
	}
}

// 同一个键写两遍，后面的生效——这是 PHP 解析 ini 的规矩，不能只取第一条。
func TestIniValueLastWins(t *testing.T) {
	raw := "memory_limit = 128M\nmemory_limit = 512M\n"
	if got := iniValue(raw, "memory_limit"); got != "512M" {
		t.Fatalf("应取最后一条 512M，实际 %q", got)
	}
}

// 键名大小写不敏感（php.ini 里就是这么写的）。
func TestIniValueCaseInsensitiveKey(t *testing.T) {
	raw := "Memory_Limit = 128M\n"
	if got := iniValue(raw, "memory_limit"); got != "128M" {
		t.Fatalf("键名应大小写不敏感，实际 %q", got)
	}
}

func TestSetIniValueReplaces(t *testing.T) {
	raw := "; memory_limit = 128M\nmemory_limit = 128M\n"
	got := setIniValue(raw, "memory_limit", "512M")
	if iniValue(got, "memory_limit") != "512M" {
		t.Fatalf("改完读回来不对：%s", got)
	}
	// 注释那行不能被吃掉，用户可能还要看原来的值
	if !strings.Contains(got, "; memory_limit = 128M") {
		t.Fatalf("注释行被改掉了：%s", got)
	}
	// 不能越改越多行
	if countLines(got) != countLines(raw) {
		t.Fatalf("行数变了：%d → %d", countLines(raw), countLines(got))
	}
}

func TestSetIniValueAppends(t *testing.T) {
	raw := "; 全是注释的出厂配置\n;post_max_size = 8M\n"
	got := setIniValue(raw, "post_max_size", "64M")
	if iniValue(got, "post_max_size") != "64M" {
		t.Fatalf("追加后读不到：%s", got)
	}
	// 出厂注释保留
	if !strings.Contains(got, ";post_max_size = 8M") {
		t.Fatalf("注释被动了：%s", got)
	}
}

// 连改两次不能每次都往末尾堆一行，否则用户改十次文件末尾就十行重复。
func TestSetIniValueIdempotent(t *testing.T) {
	raw := "memory_limit = 128M\n"
	once := setIniValue(raw, "memory_limit", "256M")
	twice := setIniValue(once, "memory_limit", "256M")
	if once != twice {
		t.Fatalf("重复保存结果不稳定：\n%q\n%q", once, twice)
	}
}

func TestSetIniValueRoundTrip(t *testing.T) {
	raw := "; upload_max_filesize = 2M\nupload_max_filesize = 2M\npost_max_size = 8M\n"
	out := setIniValue(raw, "upload_max_filesize", "128M")
	out = setIniValue(out, "post_max_size", "128M")
	out = setIniValue(out, "memory_limit", "512M")
	if iniValue(out, "upload_max_filesize") != "128M" ||
		iniValue(out, "post_max_size") != "128M" ||
		iniValue(out, "memory_limit") != "512M" {
		t.Fatalf("三项都得改到：%s", out)
	}
}

func TestCheckIniValue(t *testing.T) {
	ok := []struct{ typ, v string }{
		{"size", "64M"}, {"size", "512M"}, {"size", "1G"}, {"size", "-1"},
		{"seconds", "300"}, {"seconds", "-1"}, {"number", "3000"}, {"number", "0"},
		{"onoff", "On"}, {"onoff", "Off"}, {"onoff", "1"},
		{"timezone", "Asia/Shanghai"}, {"timezone", "UTC"},
		{"pm", "dynamic"}, {"pm", "static"}, {"pm", "ondemand"},
	}
	for _, c := range ok {
		if why := checkIniValue(c.typ, c.v); why != "" {
			t.Errorf("本该通过却拦下了：%s=%s → %s", c.typ, c.v, why)
		}
	}
	bad := []struct{ typ, v string }{
		{"size", "64MB"}, {"size", "64 M"}, {"size", "abc"}, {"size", ""},
		{"seconds", "5s"}, {"seconds", "-5"}, {"seconds", ""},
		{"onoff", "yes"}, {"onoff", "开"},
		{"timezone", "北京"}, {"timezone", "Asia / Shanghai"}, {"timezone", ""},
		{"pm", "auto"},
		{"unknown", "x"},
	}
	for _, c := range bad {
		if why := checkIniValue(c.typ, c.v); why == "" {
			t.Errorf("本该拦住却放过去了：%s=%s", c.typ, c.v)
		}
	}
}

// 进程池文件的真实样子（Debian 的 www.conf 段），注释行千万不能动。
func TestSetIniValueOnFpmPool(t *testing.T) {
	raw := `[www]
;pm = dynamic
;pm.max_children = 5
pm.max_children = 5
pm.start_servers = 2
`
	out := setIniValue(raw, "pm.max_children", "20")
	if iniValue(out, "pm.max_children") != "20" {
		t.Fatalf("进程数没改到：%s", out)
	}
	if !strings.Contains(out, ";pm.max_children = 5") {
		t.Fatalf("注释行被动了：%s", out)
	}
	if !strings.Contains(out, ";pm = dynamic") {
		t.Fatalf("无关的注释行被动了：%s", out)
	}
}

func countLines(s string) int { return strings.Count(s, "\n") + 1 }
