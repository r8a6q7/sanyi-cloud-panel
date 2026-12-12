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
	PanelName        = "三亿控云"
	PanelVersion     = "1.0.5"
	DefaultAdminUser = "admin"
	DefaultAdminPass = "sanyi@2026"

	// 服务
	Port = 8888
	Host = "0.0.0.0"

	// 安全
	SecretKey        = "sanyi-cloud-panel-s3cret-key-change-me-in-production"
	LoginFailLimit   = 5
	LoginLockSeconds = 300

	// 外部服务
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
		// 未显式指定时，为本部署自动生成并持久化一个随机密钥，
		// 避免所有部署共用内置默认密钥（否则知道默认值者可伪造会话）。
		SecretKey = loadOrCreateSecret(DataDir)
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
// data/secret_key（权限 0600）。文件写入失败时回退到内置默认值（仅作最后兜底）。
func loadOrCreateSecret(dir string) string {
	path := filepath.Join(dir, "secret_key")
	if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
		return strings.TrimSpace(string(b))
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "sanyi-cloud-panel-s3cret-key-change-me-in-production"
	}
	key := base64.RawURLEncoding.EncodeToString(buf)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(path, []byte(key), 0o600)
	return key
}
