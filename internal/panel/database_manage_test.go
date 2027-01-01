package panel

import "testing"

func TestValidDbIdent(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"myshop", true},
		{"a_b_3", true},
		{"abcdefghijklmnopqrstuvwxyz012345", true}, // 32 位
		{"a", false},       // 太短
		{"ab", false},      // 不足 3 位
		{"1abc", false},    // 数字开头
		{"_abc", false},    // 下划线开头
		{"MyShop", false},  // 大写
		{"my-shop", false}, // 横线
		{"my shop", false}, // 空格
		{"my`shop", false}, // 反引号
		{"my'shop", false}, // 单引号
		{"my;drop", false}, // 分号
		{"", false},        // 空
		{"abcdefghijklmnopqrstuvwxyz0123456", false}, // 33 位超长
	}
	for _, c := range cases {
		if got := validDbIdent(c.in); got != c.want {
			t.Errorf("validDbIdent(%q) = %v, 想要 %v", c.in, got, c.want)
		}
	}
}

func TestSqlEscape(t *testing.T) {
	cases := map[string]string{
		"plain":     "plain",
		"a'b":       "a''b",
		"'":         "''",
		"a''b":      "a''''b",
		"no quote":  "no quote",
		`a\b`:       `a\\b`,
		`x\'; DROP`: `x\\''; DROP`,
		`\`:         `\\`,
	}
	for in, want := range cases {
		if got := sqlEscape(in); got != want {
			t.Errorf("sqlEscape(%q) = %q, 想要 %q", in, got, want)
		}
	}
}
