package panel

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 白标的接口和 logo 存取。
//
// 两件事守住：
//  1. 没有有效授权码，一个字都改不了（POST 直接拒，不是只把界面藏起来）；
//  2. logo 只能是小图片，只认 png/jpg/svg，最大 512 KB，路径由面板自己定，不认上传的文件名。

const (
	wlLogoMaxBytes = 512 << 10
	wlBrandingDir  = "branding"
)

func wlBrandingPath() string { return filepath.Join(DataDir, wlBrandingDir) }

// wlLogoFile 当前 logo 的落盘路径；没设置或有设置但文件不在，返回空。
func wlLogoFile() string {
	if db == nil {
		return ""
	}
	name := strings.TrimSpace(db.getSetting("wl_logo"))
	if name == "" {
		return ""
	}
	// 只认面板自己写进去的简单文件名，别让台账里被人塞 ../ 走出去
	name = filepath.Base(name)
	p := filepath.Join(wlBrandingPath(), name)
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return p
}

func apiWhiteLabelGet(w http.ResponseWriter, r *http.Request) {
	c := whiteLabelClaim()
	out := map[string]any{
		"on": c != nil,
	}
	if c != nil {
		out["to"] = c.To
		out["id"] = c.ID
		out["exp"] = c.Exp
		out["name"] = db.getSetting("wl_name")
		out["company"] = db.getSetting("wl_company")
		out["footer"] = db.getSetting("wl_footer")
		out["home"] = db.getSetting("wl_home")
	}
	out["logo"] = wlLogoFile() != ""
	okJSON(w, out, "ok")
}

// apiWhiteLabelSave 保存白标设置。授权码空 = 关掉白标、恢复原样。
func apiWhiteLabelSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	_, hasLic := m["license"]
	code := strings.TrimSpace(strVal(m, "license"))

	// 三种情况分清楚：
	//   没带 license 字段  = 只改资料，授权码照旧
	//   带了但是空的      = 关掉白标
	//   带了有内容        = 验一遍再开
	if !hasLic {
		code = strings.TrimSpace(db.getSetting(wlLicSetting))
	} else if code == "" {
		db.setSetting(wlLicSetting, "")
		db.save()
		db.logOp(sessionOf(r).Username, "关掉白标", "")
		okJSON(w, map[string]any{"on": false}, "白标已关掉，界面恢复成原来的样子")
		return
	}

	claim, err := verifyWhiteLabel(code, time.Now())
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	// 名字留空就还叫原来的；公司名留空表示"干脆不署名"，两者不一样，别混
	setIfPresent := func(key, setting string) {
		if v, ok := m[key].(string); ok {
			db.setSetting(setting, strings.TrimSpace(v))
		}
	}
	setIfPresent("name", "wl_name")
	setIfPresent("company", "wl_company")
	setIfPresent("footer", "wl_footer")
	setIfPresent("home", "wl_home")
	db.setSetting(wlLicSetting, code)
	db.save()
	db.logOp(sessionOf(r).Username, "开白标", claim.To)
	okJSON(w, map[string]any{"on": true, "to": claim.To, "exp": claim.Exp}, "白标已打开，界面已经换成你自己的牌子")
}

// apiWhiteLabelLogo 上传 logo。存成 branding/logo.<ext>，台账里只记文件名。
func apiWhiteLabelLogo(w http.ResponseWriter, r *http.Request) {
	if !whiteLabelOn() {
		failJSON(w, "白标还没开，logo 先不用传", 1)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, wlLogoMaxBytes+4096)
	if err := r.ParseMultipartForm(wlLogoMaxBytes + 4096); err != nil {
		failJSON(w, "图片太大了，控制在 512 KB 以内（logo 不用那么清楚）", 1)
		return
	}
	defer multipartTempCleaner(r)
	file, hdr, err := r.FormFile("file")
	if err != nil {
		failJSON(w, "没收到图片，再选一次", 1)
		return
	}
	defer file.Close()

	// 只信文件头，不信扩展名
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	var ext, mime string
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		ext, mime = ".png", "image/png"
	case bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF}):
		ext, mime = ".jpg", "image/jpeg"
	case bytes.Contains(head, []byte("<svg")) || bytes.Contains(head, []byte("<?xml")):
		ext, mime = ".svg", "image/svg+xml"
	default:
		failJSON(w, "只认 png、jpg、svg 三种，别的浏览器不认", 1)
		return
	}
	_ = mime
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		failJSON(w, "读这张图的时候出错了，再传一次", 1)
		return
	}
	if err := os.MkdirAll(wlBrandingPath(), 0o755); err != nil {
		failJSON(w, "存图片的目录建不出来："+err.Error(), 1)
		return
	}
	tmp := filepath.Join(wlBrandingPath(), "logo"+ext+".tmp")
	dst := filepath.Join(wlBrandingPath(), "logo"+ext)
	out, err := os.Create(tmp) // #nosec G304 -- tmp 在面板自己的品牌目录下，扩展名只可能是 .png/.jpg/.svg
	if err != nil {
		failJSON(w, "写不进文件："+err.Error(), 1)
		return
	}
	if _, err := io.Copy(out, io.LimitReader(file, wlLogoMaxBytes)); err != nil {
		out.Close()
		os.Remove(tmp)
		failJSON(w, "这张图没传完，再试一次", 1)
		return
	}
	out.Close()
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		failJSON(w, "存图片失败："+err.Error(), 1)
		return
	}
	// 换格式了就把老的删掉，免得两份都在
	for _, e := range []string{".png", ".jpg", ".svg"} {
		if e != ext {
			os.Remove(filepath.Join(wlBrandingPath(), "logo"+e))
		}
	}
	db.setSetting("wl_logo", "logo"+ext)
	db.save()
	db.logOp(sessionOf(r).Username, "换白标 logo", hdr.Filename)
	okJSON(w, nil, "logo 换好了")
}

func apiWhiteLabelLogoClear(w http.ResponseWriter, r *http.Request) {
	if !whiteLabelOn() {
		failJSON(w, "白标还没开", 1)
		return
	}
	for _, e := range []string{".png", ".jpg", ".svg"} {
		os.Remove(filepath.Join(wlBrandingPath(), "logo"+e))
	}
	db.setSetting("wl_logo", "")
	db.save()
	okJSON(w, nil, "logo 已经换回自带的那个")
}

// handleBrandLogo 把上传的 logo 吐给页面。没开白标或没传就是 404。
func handleBrandLogo(w http.ResponseWriter, r *http.Request) {
	if !whiteLabelOn() {
		http.NotFound(w, r)
		return
	}
	p := wlLogoFile()
	if p == "" {
		http.NotFound(w, r)
		return
	}
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".jpg":
		w.Header().Set("Content-Type", "image/jpeg")
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	}
	// 换 logo 之后浏览器别拿着旧的
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, p)
}
