package panel

// 中文域名（IDN）：用户填「王强.中国」，面板里显示中文，交给 nginx、
// acme.sh、证书路径的一律换成浏览器认的 ASCII 形态（xn--...）。
//
// 为什么不引第三方库：README 上写着"依赖只有两个"，为一个编码算法塞
// 一整个 x/net 进来不划算。Punycode 是 RFC 3492 定死的东西，一百来行，
// 自己实现还能写测试对着标准例子核。
//
// 口径：
//   - 台账里存 ASCII（域名、配置、证书、比较全用它，省得处处做归一化）
//   - 页面上显示中文（domainDisplay 转回来）

import (
	"fmt"
	"strings"
	"unicode"
)

const (
	pcBase        = 36
	pcTMin        = 1
	pcTMax        = 26
	pcSkew        = 38
	pcDamp        = 700
	pcInitialBias = 72
	pcInitialN    = 128
)

// pcDigit 数字转 punycode 字母表里的字符：0..25 => a..z，26..35 => 0..9
func pcDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}

// pcUndigit 反过来。不是合法字符返回 -1。
func pcUndigit(c byte) int {
	switch {
	case c >= 'a' && c <= 'z':
		return int(c - 'a')
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= '0' && c <= '9':
		return int(c-'0') + 26
	}
	return -1
}

// pcAdapt 偏置自适应：让后面的码点用尽量少的字符表示。
func pcAdapt(delta, numPoints int, firstTime bool) int {
	if firstTime {
		delta /= pcDamp
	} else {
		delta /= 2
	}
	delta += delta / numPoints
	k := 0
	for delta > ((pcBase-pcTMin)*pcTMax)/2 {
		delta /= pcBase - pcTMin
		k += pcBase
	}
	return k + (pcBase*delta)/(delta+pcSkew)
}

// punyEncode 把一段 Unicode 标签编成 punycode（不含 xn-- 前缀）。
func punyEncode(label string) (string, error) {
	runes := []rune(label)
	out := make([]byte, 0, len(label)+8)

	basic := 0
	for _, r := range runes {
		if r < 0x80 {
			out = append(out, byte(r))
			basic++
		}
	}
	h := basic
	if basic > 0 {
		out = append(out, '-')
	}

	n, delta, bias := pcInitialN, 0, pcInitialBias
	for h < len(runes) {
		m := int(^uint(0) >> 1)
		for _, r := range runes {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		// 溢出保护：域名再长也不该碰到这个分支，真碰到了说明输入不对劲
		if m-n > (1<<30)/maxInt(1, h+1) {
			return "", fmt.Errorf("这段域名太长了")
		}
		delta += (m - n) * (h + 1)
		n = m

		for _, r := range runes {
			if int(r) < n {
				delta++
			}
			if int(r) == n {
				q := delta
				for k := pcBase; ; k += pcBase {
					t := k - bias
					if t < pcTMin {
						t = pcTMin
					} else if t > pcTMax {
						t = pcTMax
					}
					if q < t {
						break
					}
					out = append(out, pcDigit(t+(q-t)%(pcBase-t)))
					q = (q - t) / (pcBase - t)
				}
				out = append(out, pcDigit(q))
				bias = pcAdapt(delta, h+1, h == basic)
				delta = 0
				h++
			}
		}
		delta++
		n++
	}
	return string(out), nil
}

// punyDecode 把 punycode 还原成 Unicode 标签（不含 xn-- 前缀）。
func punyDecode(s string) (string, error) {
	out := make([]rune, 0, len(s))
	pos := 0
	// 最后一个 - 前面全是原样保留的 ASCII
	if i := strings.LastIndexByte(s, '-'); i >= 0 {
		for _, c := range s[:i] {
			if c >= 0x80 {
				return "", fmt.Errorf("这串不是合法的编码")
			}
			out = append(out, c)
		}
		pos = i + 1
	}

	n, i, bias := pcInitialN, 0, pcInitialBias
	for pos < len(s) {
		oldi := i
		w := 1
		for k := pcBase; ; k += pcBase {
			if pos >= len(s) {
				return "", fmt.Errorf("这串编码不完整")
			}
			d := pcUndigit(s[pos])
			pos++
			if d < 0 {
				return "", fmt.Errorf("这串编码里有不认识的字符")
			}
			if d > (1<<30-i)/w {
				return "", fmt.Errorf("这串编码太长")
			}
			i += d * w
			t := k - bias
			if t < pcTMin {
				t = pcTMin
			} else if t > pcTMax {
				t = pcTMax
			}
			if d < t {
				break
			}
			if w > (1<<30)/(pcBase-t) {
				return "", fmt.Errorf("这串编码太长")
			}
			w *= pcBase - t
		}
		bias = pcAdapt(i-oldi, len(out)+1, oldi == 0)
		n += i / (len(out) + 1)
		i %= len(out) + 1
		out = append(out, 0)
		copy(out[i+1:], out[i:])
		out[i] = rune(n)
		i++
	}
	return string(out), nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// validIDNLabel 看一段含中文的标签是不是干净。
// 只认文字（含汉字、日文假名、韩文、带音符的拉丁字母）、数字、组合符和横线。
// 空格、下划线、标点、表情符号一律拒——这些东西编出来是能编，但证书签不下来、
// 浏览器也打不开，让用户填进去等于挖坑。
func validIDNLabel(lab string) bool {
	if lab == "" {
		return false
	}
	// 横线不能打头或收尾，这是主机名的老规矩
	if strings.HasPrefix(lab, "-") || strings.HasSuffix(lab, "-") {
		return false
	}
	for _, r := range lab {
		switch {
		case r == '-':
			continue
		case r < 0x80:
			return false // 混进 ASCII 符号（空格、下划线之类）就不干
		case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsMark(r):
			continue
		}
		return false
	}
	return true
}

// domainToASCII 把用户填的域名换成浏览器、nginx 认的形态。
// 普通域名只做小写化；哪一段里有中文（或别的非 ASCII 字符），那一段加 xn--。
// 空串进空串出——"没绑域名"是合法状态。
func domainToASCII(s string) (string, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return "", nil
	}
	// 全角点、中文句号这些容易误输入的，先统一成英文点
	s = strings.NewReplacer("。", ".", "．", ".", "｡", ".").Replace(s)
	if strings.HasSuffix(s, ".") {
		s = strings.TrimSuffix(s, ".")
	}
	labels := strings.Split(s, ".")
	out := make([]string, 0, len(labels))
	for _, lab := range labels {
		if lab == "" {
			return "", fmt.Errorf("域名里有连着两个点")
		}
		ascii := true
		for _, r := range lab {
			if r > 0x7f {
				ascii = false
				break
			}
		}
		if ascii {
			out = append(out, lab)
			continue
		}
		if !validIDNLabel(lab) {
			return "", fmt.Errorf("域名里有不允许的字符（只能用文字、数字和横线）")
		}
		enc, err := punyEncode(lab)
		if err != nil {
			return "", err
		}
		out = append(out, "xn--"+enc)
	}
	res := strings.Join(out, ".")
	if len(res) > 253 {
		return "", fmt.Errorf("域名太长了")
	}
	return res, nil
}

// domainDisplay 把台账里的 ASCII 域名转成给人看的样子。
// 转不了的原样返回——宁可显示 xn--，也不能把好好的域名弄成空白。
func domainDisplay(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	labels := strings.Split(s, ".")
	changed := false
	for i, lab := range labels {
		if len(lab) > 4 && strings.EqualFold(lab[:4], "xn--") {
			if d, err := punyDecode(lab[4:]); err == nil && d != "" {
				labels[i] = d
				changed = true
			}
		}
	}
	if !changed {
		return s
	}
	return strings.Join(labels, ".")
}

// domainIsChinese 判断这个域名里有没有中文，用来给页面提示"已自动转成 xxx"。
func domainIsChinese(s string) bool {
	for _, r := range s {
		if r > 0x7f {
			return true
		}
	}
	return false
}
