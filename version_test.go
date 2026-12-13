// 版本号一致性：面板自己显示的版本必须等于这个二进制编进去的版本。
// 以前版本号只在首次建台账时写一次，升级后设置页还显示老号码，
// 用户会以为升级没生效。
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 盘上台账存着旧版本号，重新加载后必须被当前二进制版本覆盖
func TestPanelVersionFollowsBinary(t *testing.T) {
	old := DataDir
	DataDir = t.TempDir()
	defer func() { DataDir = old }()

	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 手写一份「老版本留下的台账」：只带版本号，其余字段空着
	raw := map[string]any{
		"settings": map[string]string{"panel_name": PanelName, "panel_version": "1.0.6"},
	}
	b, _ := json.Marshal(raw)
	if err := os.WriteFile(filepath.Join(DataDir, "store.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	st := loadStore()
	if st == nil {
		t.Fatal("台账读不回来")
	}
	if got := st.Settings["panel_version"]; got != PanelVersion {
		t.Fatalf("升级后版本号没跟上：台账里是 %s，二进制是 %s", got, PanelVersion)
	}
}

// 面板版本号不能是空串，也不能还挂着旧号
func TestPanelVersionNotStale(t *testing.T) {
	if PanelVersion == "" || PanelVersion == "1.0.6" || PanelVersion == "1.1.0" {
		t.Fatalf("面板版本号可疑：%q", PanelVersion)
	}
}

// CHANGELOG 顶层必须能找到当前版本的段落，避免发了版却没写记录
func TestChangelogHasCurrentVersion(t *testing.T) {
	b, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		t.Skip("没有 CHANGELOG，跳过")
	}
	head := string(b)
	// 顶部会堆"未发布"的内容，越积越长，所以窗口给宽一点。
	// 真发版时版本号段落只会更靠后，不会更靠前。
	if len(head) > 15000 {
		head = head[:15000]
	}
	if !strings.Contains(head, "## v"+PanelVersion) {
		t.Fatalf("CHANGELOG 顶部 15000 字里找不到 v%s 的段落", PanelVersion)
	}
}
