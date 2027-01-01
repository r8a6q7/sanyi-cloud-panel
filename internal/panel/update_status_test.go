package panel

// 「上次升级结果」这条提示，只在它说的版本就是现在跑的这个版本时才成立。
// 之后手动换过程序、或者数据目录是从别的机器搬来的，那条记录就跟现实对不上了；
// 再拿它跟用户说"已经升到 2.1.0 了"，页面上方的版本号却是 2.2.0，看着就是自相矛盾。

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeResultFile(t *testing.T, body string) {
	t.Helper()
	dir := filepath.Join(DataDir, updateDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, updateResultName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func callUpdateStatus(t *testing.T) string {
	t.Helper()
	w := httptest.NewRecorder()
	apiUpdateStatus(w, httptest.NewRequest("GET", "/api/update/status", nil))
	return w.Body.String()
}

func TestUpdateStatusIgnoresStaleResult(t *testing.T) {
	withTestStore(t)
	withTempDataDir(t)

	// 没有记录：什么都没有
	if body := callUpdateStatus(t); strings.Contains(body, `"result":{`) {
		t.Fatalf("没有记录不该返回结果：%s", body)
	}

	// 记录里的版本是旧版：不返回（不然会跟当前版本号打架）
	writeResultFile(t, "OK|1.0.0|假装是上次升的")
	if body := callUpdateStatus(t); strings.Contains(body, `"result":{`) {
		t.Fatalf("版本对不上时不该返回结果：%s", body)
	}

	// 记录里的版本正好是现在这个：正常返回
	writeResultFile(t, "OK|"+PanelVersion+"|已经升到 "+PanelVersion)
	body := callUpdateStatus(t)
	if !strings.Contains(body, `"result":{`) || !strings.Contains(body, `"phase":"OK"`) {
		t.Fatalf("版本一致时该返回结果：%s", body)
	}

	// PENDING 照旧返回（它本来就在半路上，前端另有说法，不按版本判）
	writeResultFile(t, "PENDING|0.0.9|正在换")
	if body := callUpdateStatus(t); !strings.Contains(body, `"phase":"PENDING"`) {
		t.Fatalf("PENDING 该照旧返回：%s", body)
	}
}
