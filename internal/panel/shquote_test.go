package panel

import (
	"testing"
	"time"
)

// shQuote 拼出来的东西必须让 shell 原样还原：远端备份目录是管理员填的，
// 里面只要有一个单引号，手写 "'" + s + "'" 就会变意思。
func TestShQuoteRoundTrip(t *testing.T) {
	cases := []string{
		"/www/backup",
		"a b",
		"it's",
		`x'; rm -rf /; echo '`,
		"带中文的目录",
		"$(whoami)`id`",
	}
	for _, in := range cases {
		out, code, err := runArgs("bash", []string{"-c", "printf '%s' " + shQuote(in)}, 5*time.Second)
		if err != nil || code != 0 {
			t.Fatalf("%q 拼出来的命令跑不动：%v code=%d", in, err, code)
		}
		if out != in {
			t.Fatalf("转义没还原：想 %q，得到 %q", in, out)
		}
	}
}
