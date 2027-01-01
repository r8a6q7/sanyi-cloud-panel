package panel

import (
	"path/filepath"
	"strings"
	"testing"
)

// 证书是按域名放进 DataDir/ssl/<域名>/ 的，域名来自前端填的表单。
// 正常域名直接过，带路径的东西必须被洗干净——不能被 ".." 带出 ssl 目录。
func TestSafeDomainDirNameNeverEscapes(t *testing.T) {
	for _, in := range []string{
		"example.com",
		"Example.COM",
		"../../etc/cron.d",
		"..",
		".",
		"",
		"a..b",
		"a/b/c",
		"exa mple.com",
		`x\..\..\windows`,
		"中文.com",
	} {
		got := safeDomainDirName(in)
		if got == "" {
			t.Fatalf("%q 洗出来是空的，目录会变成 DataDir/ssl 本身", in)
		}
		if strings.ContainsAny(got, `/\`) || strings.Contains(got, "..") {
			t.Fatalf("%q 洗完还带着能穿越的东西：%q", in, got)
		}
		if got != strings.ToLower(got) {
			t.Fatalf("%q 洗完没转小写：%q", in, got)
		}
	}
}

func TestSSLDirStaysUnderSSL(t *testing.T) {
	old := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = old }()

	for _, in := range []string{"example.com", "../../etc/cron.d", "a..b"} {
		got := sslDirFor(in)
		want := filepath.Join(DataDir, "ssl")
		if !strings.HasPrefix(got, want+string(filepath.Separator)) {
			t.Fatalf("%q 的证书目录跑到 ssl 外面去了：%q", in, got)
		}
	}
}

// 前端填的域名本身要过 validDomain，这一条是给用户看的那句拒绝理由的依据。
func TestValidDomainRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"../../etc", "a/b", "exa mple.com", "..", "a..b", "example", "-a.com"} {
		if validDomain(bad) {
			t.Fatalf("%q 被当成合法域名了", bad)
		}
	}
	for _, good := range []string{"example.com", "a.example.com", "xn--fiqs8s.com"} {
		if !validDomain(good) {
			t.Fatalf("%q 是正常域名，却被拒了", good)
		}
	}
}
