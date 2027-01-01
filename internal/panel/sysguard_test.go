package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// guardStore 换一个干净的 Store，测完还原，避免污染其他用例。
func guardStore(t *testing.T, settings map[string]string) {
	t.Helper()
	old := db
	s := map[string]string{}
	for k, v := range settings {
		s[k] = v
	}
	db = &Store{Settings: s, Seq: map[string]int{}}
	t.Cleanup(func() { db = old })
}

func guardResp(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("返回不是 JSON：%s", rec.Body.String())
	}
	return m
}

func TestSysGuardModeValues(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", sysGuardFull},             // 老用户升级没设过 -> 保持原样
		{"  ", sysGuardFull},           //
		{"FULL", sysGuardFull},         // 大小写不敏感
		{" confirm ", sysGuardConfirm}, // 两边空格不影响
		{"readonly", sysGuardReadonly}, //
		{"read-only", sysGuardFull},    // 写错的值不能把面板锁死
		{"我是谁", sysGuardFull},          //
	}
	for _, c := range cases {
		guardStore(t, map[string]string{sysGuardKey: c.raw})
		if got := sysGuardMode(); got != c.want {
			t.Errorf("设成 %q 时档位应为 %q，实际 %q", c.raw, c.want, got)
		}
	}
}

func TestSysGuardGateFullPasses(t *testing.T) {
	guardStore(t, map[string]string{sysGuardKey: sysGuardFull})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/market/install", nil)
	if !sysGuardGate(rec, req, "装个东西") {
		t.Fatal("完全放开档位下不该拦")
	}
	if rec.Body.Len() != 0 {
		t.Errorf("放行时不该往响应里写东西，实际写了：%s", rec.Body.String())
	}
}

func TestSysGuardGateReadonlyBlocks(t *testing.T) {
	guardStore(t, map[string]string{sysGuardKey: sysGuardReadonly})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/market/install", nil)
	if sysGuardGate(rec, req, "装个东西") {
		t.Fatal("只看不动档位下必须拦住")
	}
	m := guardResp(t, rec)
	if m["code"].(float64) != 1 {
		t.Errorf("拒绝应该是 code=1，实际 %v", m["code"])
	}
	msg, _ := m["msg"].(string)
	if !strings.Contains(msg, "只看不动") || !strings.Contains(msg, "设置") {
		t.Errorf("拒绝文案要说清原因和去哪儿改，实际：%s", msg)
	}
}

func TestSysGuardGateConfirmTwoSteps(t *testing.T) {
	guardStore(t, map[string]string{sysGuardKey: sysGuardConfirm})

	// 第一步：没带确认头，只回 code=2，不执行
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/market/install", nil)
	if sysGuardGate(rec, req, "在系统里装 nginx") {
		t.Fatal("没确认就放行了，等于没设保护")
	}
	m := guardResp(t, rec)
	if m["code"].(float64) != 2 {
		t.Fatalf("第一次应答应该是 code=2（前端据此弹确认），实际 %v", m["code"])
	}
	if msg, _ := m["msg"].(string); !strings.Contains(msg, "在系统里装 nginx") {
		t.Errorf("确认文案要说清要动什么，实际：%s", msg)
	}
	if len(db.Ops) != 0 {
		t.Errorf("还没确认就记了日志，不该有")
	}

	// 第二步：带上确认头，放行并留痕
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/market/install", nil)
	req2.Header.Set(sysGuardHdr, "1")
	if !sysGuardGate(rec2, req2, "在系统里装 nginx") {
		t.Fatal("确认之后应该放行")
	}
	if len(db.Ops) != 1 {
		t.Fatalf("确认放行要记一条日志，实际 %d 条", len(db.Ops))
	}
	if db.Ops[0].Action != "确认系统改动" {
		t.Errorf("日志动作不对：%s", db.Ops[0].Action)
	}
	if !strings.Contains(db.Ops[0].Detail, "nginx") {
		t.Errorf("日志里要写清动了什么，实际：%s", db.Ops[0].Detail)
	}
}

// 系统自带的库不该被当成"别人的库"。
func TestSystemDBNamesAreExcluded(t *testing.T) {
	for _, n := range []string{"mysql", "information_schema", "performance_schema", "sys"} {
		if !systemDBNames[n] {
			t.Errorf("%s 是数据库自带的，应从外来清单里排除", n)
		}
	}
	if systemDBNames["wordpress"] {
		t.Error("普通库不能被误判成系统库")
	}
}

// 目录不存在时（没装 nginx 的机器）不能崩。
func TestExternalNginxConfsNoPanic(t *testing.T) {
	_ = externalNginxConfs()
}

// 只认真正的站点配置：面板自己发布的、公共片段（php-fpm.conf 这类）都不算"别人的站"。
func TestScanExternalNginx(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sanyi-myshop.conf", "# 三亿控云生成 - 站点 myshop\nserver {\n    listen 80;\n}\n")
	write("old-blog.conf", "server {\n    listen 8080;\n}\n")
	write("php-fpm.conf", "upstream php-fpm {\n    server 127.0.0.1:9000;\n}\n")
	write("notes.txt", "server {\n}\n")
	if err := os.Mkdir(filepath.Join(dir, "sub.conf"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := scanExternalNginx(dir)
	if len(got) != 1 || got[0] != "old-blog.conf" {
		t.Fatalf("应该只报 old-blog.conf，实际：%v", got)
	}
}
