package panel

// 中文域名编码的测试。对照值来自 RFC 3492 的标准例子和 Python 的 idna 编解码，
// 不是我自己拍脑袋写的——自己编一个"看起来像"的期望值，等于测了个寂寞。
import (
	"testing"
)

func TestPunyEncode(t *testing.T) {
	cases := []struct{ in, want string }{
		{"中国", "fiqs8s"},
		{"中文", "fiq228c"},
		{"王强", "41t256b"},
		{"泗水", "1rwnn"},
		{"三亿", "ehq2q"},
		{"例子", "fsqu00a"},
		{"他们为什么不说中文", "ihqwcrb4cv8a8dqg056pqjye"},
		{"münchen", "mnchen-3ya"}, // RFC 3492 原例子
		{"bücher", "bcher-kva"},
		{"abc", "abc-"}, // 纯 ASCII 段也带分隔符，这是标准行为
		{"abc中国", "abc-x68dy61b"},
		{"a中", "a-lq6a"},
	}
	for _, c := range cases {
		got, err := punyEncode(c.in)
		if err != nil {
			t.Fatalf("%q 编码失败: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("%q 应该编成 %q，实际 %q", c.in, c.want, got)
		}
	}
}

func TestPunyRoundTrip(t *testing.T) {
	words := []string{"中国", "王强", "泗水亿晨", "三亿财团", "münchen", "日本語", "한국어", "😀测试"}
	for _, w := range words {
		enc, err := punyEncode(w)
		if err != nil {
			t.Fatalf("%q 编码失败: %v", w, err)
		}
		dec, err := punyDecode(enc)
		if err != nil {
			t.Fatalf("%q 解码失败: %v", w, err)
		}
		if dec != w {
			t.Fatalf("%q 编完再解回来变成了 %q", w, dec)
		}
	}
}

func TestDomainToASCII(t *testing.T) {
	ok := []struct{ in, want string }{
		{"王强.中国", "xn--41t256b.xn--fiqs8s"},
		{"www.王强.中国", "www.xn--41t256b.xn--fiqs8s"},
		{"王强.中国.", "xn--41t256b.xn--fiqs8s"}, // 末尾的根点去掉
		{"中国.", "xn--fiqs8s"},
		{"王强。中国", "xn--41t256b.xn--fiqs8s"}, // 全角句号
		{"WWW.SANYI.COM", "www.sanyi.com"},
		{"  sanyi.com  ", "sanyi.com"},
		{"", ""},
		{"sanyi.com", "sanyi.com"},
	}
	for _, c := range ok {
		got, err := domainToASCII(c.in)
		if err != nil {
			t.Fatalf("%q 不该报错: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("%q 应该转成 %q，实际 %q", c.in, c.want, got)
		}
	}

	bad := []string{"王强..中国", ".中国", "王 强.中国"}
	for _, in := range bad {
		if _, err := domainToASCII(in); err == nil {
			t.Fatalf("%q 这种输入应该被拦下来", in)
		}
	}
}

func TestDomainDisplay(t *testing.T) {
	cases := []struct{ in, want string }{
		{"xn--41t256b.xn--fiqs8s", "王强.中国"},
		{"www.xn--41t256b.xn--fiqs8s", "www.王强.中国"},
		{"sanyi.com", "sanyi.com"}, // 没编码的原样
		{"xn--坏码", "xn--坏码"},       // 解不出来就原样，不能变空白
		{"", ""},
	}
	for _, c := range cases {
		if got := domainDisplay(c.in); got != c.want {
			t.Fatalf("%q 应该显示成 %q，实际 %q", c.in, c.want, got)
		}
	}
}

func TestDomainIsChinese(t *testing.T) {
	if !domainIsChinese("王强.中国") {
		t.Fatal("含中文的要判成中文域名")
	}
	if domainIsChinese("sanyi.com") {
		t.Fatal("纯英文的不该判成中文")
	}
}
