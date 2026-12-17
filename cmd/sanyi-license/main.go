// sanyi-license 给白标签发授权码。
//
// 只在作者自己机器上跑，私钥不进仓库、不上传。
//
//	go run ./cmd/sanyi-license -key ../license-keys/wl_ed25519.key \
//	    -to "某某公司" -exp 2027-12-31 -machines 1
//
// 不给 -exp 就是永久授权；输出的一长串就是发给客户的授权码，
// 客户在面板「设置 → 白标」里粘进去，点保存就开了。
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

type claim struct {
	V        int      `json:"v"`
	ID       string   `json:"id"`
	To       string   `json:"to"`
	Features []string `json:"features"`
	Exp      string   `json:"exp,omitempty"`
	Machines int      `json:"machines,omitempty"`
}

func main() {
	keyPath := flag.String("key", "", "私钥文件（base64url 的 Ed25519 私钥）")
	to := flag.String("to", "", "授权给谁，写公司或个人名字")
	exp := flag.String("exp", "", "到期日 YYYY-MM-DD，留空=永久")
	machines := flag.Int("machines", 0, "允许几台机器，只是写给人看，程序不数")
	id := flag.String("id", "", "授权编号，留空自动生成")
	flag.Parse()

	if strings.TrimSpace(*keyPath) == "" || strings.TrimSpace(*to) == "" {
		fmt.Fprintln(os.Stderr, "缺参数：-key 私钥文件、-to 授权给谁，这两个必填")
		os.Exit(2)
	}
	if *exp != "" {
		if _, err := time.Parse("2006-01-02", *exp); err != nil {
			fmt.Fprintln(os.Stderr, "到期日要写成 2027-12-31 这样")
			os.Exit(2)
		}
	}

	raw, err := os.ReadFile(*keyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读不到私钥文件："+err.Error())
		os.Exit(1)
	}
	privRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(privRaw) != ed25519.PrivateKeySize {
		fmt.Fprintln(os.Stderr, "私钥格式不对，应该是 base64url 的 64 字节 Ed25519 私钥")
		os.Exit(1)
	}
	priv := ed25519.PrivateKey(privRaw)

	c := claim{
		V:        1,
		ID:       *id,
		To:       strings.TrimSpace(*to),
		Features: []string{"whitelabel"},
		Exp:      *exp,
		Machines: *machines,
	}
	if c.ID == "" {
		c.ID = "WL-" + time.Now().Format("20060102-150405")
	}
	payload, err := json.Marshal(c)
	if err != nil {
		fmt.Fprintln(os.Stderr, "载荷打包失败："+err.Error())
		os.Exit(1)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(priv, []byte("SYWL1."+payloadB64))
	code := "SYWL1." + payloadB64 + "." + base64.RawURLEncoding.EncodeToString(sig)

	expText := c.Exp
	if expText == "" {
		expText = "永久"
	}
	fmt.Fprintf(os.Stderr, "授权对象：%s\n编号：%s\n到期：%s\n（这台机器的公钥指纹：%s）\n\n",
		c.To, c.ID, expText, base64.RawURLEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))[:16])
	fmt.Println(code)
}
