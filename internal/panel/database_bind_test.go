package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mariadb-server.cnf")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// 发行版默认 0.0.0.0：必须换成只监听本机。
func TestHardenMariaDBBindReplacesWildcard(t *testing.T) {
	p := writeTemp(t, "[mysqld]\ndatadir=/var/lib/mysql\nbind-address=0.0.0.0\nport=3306\n")
	changed, err := hardenMariaDBBindAt(p)
	if err != nil || !changed {
		t.Fatalf("应该改掉，结果 changed=%v err=%v", changed, err)
	}
	got, _ := os.ReadFile(p)
	if strings.Contains(string(got), "0.0.0.0") {
		t.Fatalf("还留着 0.0.0.0：\n%s", got)
	}
	if !strings.Contains(string(got), "bind-address=127.0.0.1") {
		t.Fatalf("没写进 127.0.0.1：\n%s", got)
	}
	// 原件要留一份，用户能自己退回
	if _, err := os.Stat(p + ".sanyi.bak"); err != nil {
		t.Fatal("没留备份文件，改坏了退不回去")
	}
}

// 已经收口过的不要重复改（幂等：重复点"装环境"不能每次都重启数据库）。
func TestHardenMariaDBBindIdempotent(t *testing.T) {
	p := writeTemp(t, "[mysqld]\nbind-address = 127.0.0.1\n")
	changed, err := hardenMariaDBBindAt(p)
	if err != nil || changed {
		t.Fatalf("已经是本机监听，不该动：changed=%v err=%v", changed, err)
	}
}

// 配置里压根没写 bind-address：插到 [mysqld] 段里，不能插到文件末尾变成无主配置。
func TestHardenMariaDBBindInsertsIntoSocketSection(t *testing.T) {
	p := writeTemp(t, "[client]\nport=3306\n\n[mysqld]\nport=3306\ndatadir=/var/lib/mysql\n")
	changed, _ := hardenMariaDBBindAt(p)
	if !changed {
		t.Fatal("该插入一条 bind-address")
	}
	got, _ := os.ReadFile(p)
	text := string(got)
	iMy := strings.Index(text, "[mysqld]")
	iBind := strings.Index(text, "bind-address=127.0.0.1")
	iPort := strings.LastIndex(text, "port=3306")
	if iBind < 0 || iMy < 0 {
		t.Fatalf("没插进去：\n%s", text)
	}
	if !(iMy < iBind && iBind < iPort) {
		t.Fatalf("插错位置了，应该在 [mysqld] 之后、其它项之前：\n%s", text)
	}
}

// 连 [mysqld] 都没有（极少见）：补一个段，而不是扔一行裸配置（裸配置对所有程序生效，会误伤客户端）。
func TestHardenMariaDBBindAppendsSectionWhenMissing(t *testing.T) {
	p := writeTemp(t, "# 空的配置\n")
	changed, _ := hardenMariaDBBindAt(p)
	if !changed {
		t.Fatal("该补一段")
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "[mysqld]") || !strings.Contains(string(got), "bind-address=127.0.0.1") {
		t.Fatalf("没补对：\n%s", got)
	}
}
