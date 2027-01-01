package panel

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// 白标：面板名、公司名、logo、页脚都换成买授权那家自己的，去掉"三亿"字样。
//
// 它是商业授权功能，所以：
//  1. 默认关着，界面上不出现"试用""剩余几天"这类字眼，什么都没有；
//  2. 开不开只看一串授权码，本机离线验签，不联网、不回调服务器、不发任何请求；
//  3. 授权码被改一个字符就验不过，换台机器复制过去照样能用（不绑机器，方便客户换服务器）。
//
// 授权码长这样（三段，点隔开）：
//   SYWL1.<载荷>.<签名>
// 载荷是 JSON，签名是版权方私钥对 "SYWL1.<载荷>" 的 Ed25519 签名。
// 面板里只放公钥，私钥在作者手上（不进仓库），所以别人签不出来，也伪造不了。

const (
	wlCodePrefix = "SYWL1"
	wlFeature    = "whitelabel"
	wlLicSetting = "wl_license"
)

// 白标签名公钥（Ed25519，base64url）。换公钥等于换一把锁：老授权码全作废，得重新签。
const wlPubKeyB64 = "v1PP5tdpEoDL1NPTwsK-4mRJlCAQ5FbCaBr-a7KTSoc"

// 测试里换公钥用；正常运行为 nil，一律用上面那把。
var wlPubKeyForTest ed25519.PublicKey

type wlClaim struct {
	V        int      `json:"v"`
	ID       string   `json:"id"`
	To       string   `json:"to"`
	Features []string `json:"features"`
	Exp      string   `json:"exp"`      // 空 = 永久
	Machines int      `json:"machines"` // 只写给人看，程序不数机器
}

func (c *wlClaim) has(feature string) bool {
	for _, f := range c.Features {
		if f == feature {
			return true
		}
	}
	return false
}

func wlPublicKey() (ed25519.PublicKey, error) {
	if wlPubKeyForTest != nil {
		return wlPubKeyForTest, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(wlPubKeyB64)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("面板自己的白标公钥坏了，这事儿得找作者")
	}
	return ed25519.PublicKey(raw), nil
}

// verifyWhiteLabel 验一串授权码。过了返回里面写了什么，没过返回人话原因。
func verifyWhiteLabel(code string, today time.Time) (*wlClaim, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("还没填授权码")
	}
	parts := strings.Split(code, ".")
	if len(parts) != 3 || parts[0] != wlCodePrefix {
		return nil, errors.New("这串授权码不对，多半是复制的时候少了几位，整串重新拷一遍")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, errors.New("这串授权码不对，签名那段读不出来")
	}
	pub, err := wlPublicKey()
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("这串授权码验不过，不是作者签发的，或者中间被改过")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("这串授权码不对，里面那段读不出来")
	}
	var c wlClaim
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, errors.New("这串授权码不对，内容看不懂")
	}
	if !c.has(wlFeature) {
		return nil, errors.New("这串授权码里没有白标这项，找签发的人换一张")
	}
	if c.Exp != "" {
		exp, err := time.Parse(dateLayout, c.Exp)
		if err != nil {
			return nil, errors.New("这串授权码的到期日写错了，找签发的人重新签一张")
		}
		// 到期日当天还能用，第二天起不行
		if today.After(exp.AddDate(0, 0, 1)) {
			return nil, errors.New("这串授权码 " + c.Exp + " 就到期了，找签发的人续一张")
		}
	}
	return &c, nil
}

// whiteLabelClaim 台账里那串授权码验一遍。没填或验不过都返回 nil（= 没开）。
func whiteLabelClaim() *wlClaim {
	if db == nil {
		return nil
	}
	c, err := verifyWhiteLabel(db.getSetting(wlLicSetting), time.Now())
	if err != nil {
		return nil
	}
	return c
}

// whiteLabelOn 白标是不是开着。
func whiteLabelOn() bool {
	return whiteLabelClaim() != nil
}

// ---------- 品牌取值：没开白标就是原来那套 ----------

func brandName() string {
	if whiteLabelOn() {
		if v := strings.TrimSpace(db.getSetting("wl_name")); v != "" {
			return v
		}
	}
	// 老早就有个 panel_name，没开白标也能改名字，这里一并认
	if db != nil {
		if v := strings.TrimSpace(db.getSetting("panel_name")); v != "" {
			return v
		}
	}
	return PanelName
}

func brandCompany() string {
	if whiteLabelOn() {
		if v := strings.TrimSpace(db.getSetting("wl_company")); v != "" {
			return v
		}
		// 开了白标又没填公司名：宁可空着，也别把作者的公司名挂上去
		return ""
	}
	return PanelCompany
}

func brandFooter() string {
	if whiteLabelOn() {
		return strings.TrimSpace(db.getSetting("wl_footer"))
	}
	return ""
}

// brandLogoURL 白标上传过 logo 就用它，否则用自带的。
func brandLogoURL() string {
	if whiteLabelOn() && strings.TrimSpace(db.getSetting("wl_logo")) != "" {
		return "/brand/logo"
	}
	return "/static/img/logo.svg"
}

// brandHomeURL 侧栏/登录页点 logo 回哪儿。白标时可以指到客户自己的官网。
func brandHomeURL() string {
	if whiteLabelOn() {
		if v := strings.TrimSpace(db.getSetting("wl_home")); v != "" {
			return v
		}
	}
	return "https://www.sishuix.com"
}
