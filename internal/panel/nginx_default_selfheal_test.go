package panel

// 回收站恢复站点时踩过的坑：兜底页占着 80 的默认位，新配置也想占，
// nginx -t 报 duplicate default server，配置被撤回，文件回来了站却接不回来。
// 这里守住三件：报错认得出来、面板自己的兜底能认出来、文案别再把人往改文件名上带。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsDuplicateDefaultServer(t *testing.T) {
	yes := []string{
		`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-yongle.conf:3`,
		`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-default.conf:3`,
	}
	for _, in := range yes {
		if !isDuplicateDefaultServer(in) {
			t.Errorf("该认出来却没认出来：%s", in)
		}
	}
	no := []string{
		``,
		`nginx: [emerg] bind() to 0.0.0.0:80 failed (98: Address already in use)`,
		`nginx: [emerg] cannot load certificate "/x/fullchain.pem": BIO_new_file() failed`,
		`nginx: configuration file /etc/nginx/nginx.conf test is successful`,
	}
	for _, in := range no {
		if isDuplicateDefaultServer(in) {
			t.Errorf("不该认成默认位冲突：%s", in)
		}
	}
}

// 兜底页自己占着默认位时，文案要让用户"再点一次"，而不是让小白去 conf.d 改文件名。
func TestExplainDuplicateDefaultPointsToSelfHeal(t *testing.T) {
	got := explainNginxErr(`nginx: [emerg] a duplicate default server for 0.0.0.0:80 in /etc/nginx/conf.d/sanyi-default.conf:3`)
	for _, want := range []string{"默认位", "让位", "再"} {
		if !strings.Contains(got, want) {
			t.Errorf("译文里少了 %q：%s", want, got)
		}
	}
	if strings.Contains(got, "\n") {
		t.Errorf("只该给一行：%q", got)
	}
}

// panelDefaultHolds80 只在"系统里那份兜底配置带 default_server"时才成立。
// 它决定面板要不要自己让位，判错一边就是要么白折腾一次、要么该救没救。
func TestPanelDefaultHolds80ReadsSystemConf(t *testing.T) {
	dir := t.TempDir()
	oldDir := systemNginxConfDir
	systemNginxConfDir = dir
	defer func() { systemNginxConfDir = oldDir }()

	if panelDefaultHolds80() {
		t.Fatal("系统里还没有兜底配置，不该说它占着默认位")
	}

	hold := filepath.Join(dir, "sanyi-"+defaultConfName+".conf")
	if err := os.WriteFile(hold, []byte(renderDefaultConf(true)), 0o600); err != nil {
		t.Fatal(err)
	}
	if !panelDefaultHolds80() {
		t.Error("兜底是占位版，应该说它在占")
	}

	if err := os.WriteFile(hold, []byte(renderDefaultConf(false)), 0o600); err != nil {
		t.Fatal(err)
	}
	if panelDefaultHolds80() {
		t.Error("兜底已经让位了，不该再说它在占")
	}
}

// systemNginxConf 是把站点名拼成系统目录下的文件名，兜底页必须拼成 sanyi-default.conf。
func TestSystemNginxConfNameForDefault(t *testing.T) {
	if got := filepath.Base(systemNginxConf(defaultConfName)); got != "sanyi-default.conf" {
		t.Fatalf("兜底配置文件名变了：%s", got)
	}
}
