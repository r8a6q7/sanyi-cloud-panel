package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCronAcmePath(t *testing.T) {
	cases := []struct{ line, want string }{
		{`39 4,10,16,22 * * * "/root/.acme.sh/acme.sh" --cron --home "/root/.acme.sh" > /dev/null`, "/root/.acme.sh/acme.sh"},
		{`0 3 * * * /usr/local/bin/acme.sh --cron`, ""},
		{`# 注释`, ""},
		{``, ""},
	}
	for _, c := range cases {
		if got := cronAcmePath(c.line); got != c.want {
			t.Fatalf("cronAcmePath(%q) = %q，应为 %q", c.line, got, c.want)
		}
	}
}

// fakeAcme 造一个真的存在、真的可执行的假 acme.sh，
// 好让"任务指向的文件还在不在"这一层判得准。
func fakeAcme(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "acme.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("造假的 acme.sh 失败：%v", err)
	}
	return p
}

func TestRenewJudgement(t *testing.T) {
	bin := fakeAcme(t)
	good := []string{`39 4,10,16,22 * * * "` + bin + `" --cron --home "` + filepath.Dir(bin) + `" > /dev/null`}

	t.Run("工具不见了", func(t *testing.T) {
		a := renewJudgement("", good, crondOn)
		if a == nil || !strings.Contains(a.Title, "工具不见了") {
			t.Fatalf("应报工具不见了，实得 %+v", a)
		}
		if a.Level != stWarn {
			t.Fatalf("级别应为黄字 warn，实得 %q", a.Level)
		}
	})

	t.Run("任务不见了", func(t *testing.T) {
		a := renewJudgement(bin, []string{`0 3 * * * /usr/bin/backup.sh`}, crondOn)
		if a == nil || !strings.Contains(a.Title, "不会自动续期") {
			t.Fatalf("应报任务不见，实得 %+v", a)
		}
	})

	t.Run("任务指向已删文件", func(t *testing.T) {
		gone := []string{`39 4,10,16,22 * * * "/tmp/已经被删/acme.sh" --cron --home "/tmp/已经被删" > /dev/null`}
		a := renewJudgement(bin, gone, crondOn)
		if a == nil || !strings.Contains(a.Title, "不存在的文件") {
			t.Fatalf("应报指向已删文件，实得 %+v", a)
		}
	})

	t.Run("定时服务停着", func(t *testing.T) {
		a := renewJudgement(bin, good, crondOff)
		if a == nil || !strings.Contains(a.Title, "定时服务停着") {
			t.Fatalf("应报定时服务停着，实得 %+v", a)
		}
	})

	t.Run("一切正常", func(t *testing.T) {
		if a := renewJudgement(bin, good, crondOn); a != nil {
			t.Fatalf("正常情况不该报，实得 %+v", a)
		}
	})

	t.Run("判断不了定时服务时不冤枉人", func(t *testing.T) {
		if a := renewJudgement(bin, good, crondUnknown); a != nil {
			t.Fatalf("拿不到 crond 状态时不该报，实得 %+v", a)
		}
	})
}

// 没有证书的机器一律不查：没申请过证书的人，这些事跟他无关。
func TestAlertCertRenewSkipsWhenNoCert(t *testing.T) {
	if out := alertCertRenew(nil); len(out) != 0 {
		t.Fatalf("没有证书时不该有提醒，实得 %+v", out)
	}
}
