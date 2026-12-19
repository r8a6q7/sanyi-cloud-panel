// 三亿控云 Sanyi Cloud Panel - Go 版全局配置
// 参考 Python 版 config.py，集中所有面板配置。
package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	// 基础路径
	BaseDir     string
	DataDir     string
	LogDir      string
	StaticDir   string
	TemplateDir string

	// 面板信息
	PanelName = "三亿控云"
	// PanelCompany 没开白标时挂在页脚、登录页的出品方
	PanelCompany     = "泗水县亿晨信息科技工作室"
	PanelVersion     = "1.12.1"
	DefaultAdminUser = "admin"

	// 服务
	Port = 8888
	Host = "0.0.0.0"

	// 安全
	// SecretKey 会话签名密钥。启动时由环境变量 SANYI_SECRET_KEY 或
	// data/secret_key 提供，源码里不留默认值（留了等于把伪造会话的钥匙公开）。
	SecretKey        string
	LoginFailLimit   = 5
	LoginLockSeconds = 300

	// 外部服务
	// 网站文件默认都放在这儿。老牌面板的机器习惯也是这个路径。
	// 有些人的 nginx 本来就在 /var/www 或 /home/wwwroot，可以用
	// SANYI_WEB_ROOT 指过去；不设就是 /www/wwwroot，跟以前一样。
	NginxWebRoot = "/www/wwwroot"

	// 数据
	DemoMode bool
	DBPath   string
)

func init() {
	// 工作目录优先取二进制所在目录（若含 web/templates），否则取当前目录
	BaseDir, _ = filepath.Abs(".")
	if exe, err := os.Executable(); err == nil {
		if dir, err2 := filepath.Abs(filepath.Dir(exe)); err2 == nil {
			if _, err3 := os.Stat(filepath.Join(dir, "web", "templates")); err3 == nil {
				BaseDir = dir
			}
		}
	}
	DataDir = filepath.Join(BaseDir, "data")
	// 生产部署建议把数据放到独立目录（如 /var/lib/sanyi-panel），
	// 避免程序目录被整体覆盖升级时丢数据。
	if v := os.Getenv("SANYI_DATA_DIR"); v != "" {
		DataDir = v
	}
	LogDir = filepath.Join(DataDir, "logs")
	StaticDir = filepath.Join(BaseDir, "web", "static")
	TemplateDir = filepath.Join(BaseDir, "web", "templates")

	if v := os.Getenv("SANYI_PANEL_PORT"); v != "" {
		Port = atoiSafe(v, 8888)
	}
	if v := os.Getenv("SANYI_HOST"); v != "" {
		Host = v
	}
	if v := os.Getenv("SANYI_SECRET_KEY"); v != "" {
		SecretKey = v
	} else {
		// 未显式指定时，为本部署自动生成并持久化一个随机密钥。
		// 生成不出来就直接停：绝不能退回源码里的公开默认值——那串字符
		// 写在 GitHub 上，谁都能拿去伪造管理员会话，比起不来危险得多。
		key, err := loadOrCreateSecret(DataDir)
		if err != nil {
			panic("无法生成会话密钥（随机源不可用，或 data 目录不可写）：" + err.Error() +
				"。可手动设置环境变量 SANYI_SECRET_KEY（至少 32 字符随机串）后再启动")
		}
		SecretKey = key
	}
	if v := os.Getenv("SANYI_NGINX_WEB_ROOT"); v != "" {
		NginxWebRoot = v
	}

	// 数据目录含密码哈希与会话密钥，权限收紧到 0700
	// 注意：secret_key 可能先于此处创建目录（见 loadOrCreateSecret），
	// 若目录已存在，MkdirAll 不会改权限，所以这里显式 Chmod 兜底。
	_ = os.MkdirAll(DataDir, 0o700)
	_ = os.MkdirAll(LogDir, 0o700)
	_ = os.Chmod(DataDir, 0o700)

	DemoMode = detectDemo()
	if DemoMode {
		NginxWebRoot = filepath.Join(DataDir, "demo", "www")
		os.MkdirAll(NginxWebRoot, 0o755)
	}

	DBPath = filepath.Join(DataDir, "store.json")
}

// 与 Python 版一致的演示模式判定：能否向站点根目录写入
func detectDemo() bool {
	if os.Getenv("SANYI_DEMO") == "1" {
		return true
	}
	root := NginxWebRoot
	if err := os.MkdirAll(root, 0o755); err != nil {
		return true
	}
	testFile := filepath.Join(root, ".sanyi_write_test")
	if err := os.WriteFile(testFile, []byte("1"), 0o644); err != nil {
		return true
	}
	os.Remove(testFile)
	return false
}

func atoiSafe(s string, def int) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return def
	}
	return n
}

// randomToken 生成 32 字节随机令牌，用于会话版本控制（改密后使旧会话失效）。
func randomToken() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("tok-%d", time.Now().UnixNano())
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

// loadOrCreateSecret 读取已持久化的会话密钥；不存在则生成随机 32 字节并写入
// data/secret_key（权限 0600）。失败一律返回错误，由调用方停机，
// 不做“退回默认密钥”的兜底（默认值在源码里公开，等于没有密钥）。
func loadOrCreateSecret(dir string) (string, error) {
	path := filepath.Join(dir, "secret_key")
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 32 { // #nosec G304 -- 会话密钥固定放在 data 目录下，文件名是常量
		return strings.TrimSpace(string(b)), nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	key := base64.RawURLEncoding.EncodeToString(buf)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(key), 0o600); err != nil {
		return "", err
	}
	return key, nil
}
