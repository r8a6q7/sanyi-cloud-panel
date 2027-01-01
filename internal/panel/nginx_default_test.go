package panel

import (
	"path/filepath"
	"strings"
	"testing"
)

// 兜底页和"无域名 80 站"只能有一个占 80 的默认位，谁占谁的写法必须对得上。
// 两边都占，nginx -t 当场失败；两边都不占，80 的默认请求会丢给排在最前面
// 的 server 块（通常是兜底页），用户拿 IP 打开自己的站变成 404。
func TestRenderDefaultConfHandsOverPort80(t *testing.T) {
	old := db
	db = &Store{}
	defer func() { db = old }()

	hold := renderDefaultConf(true)
	if !confHasDefaultServer(hold) {
		t.Fatalf("占位版里没有 default_server：\n%s", hold)
	}
	yield := renderDefaultConf(false)
	if confHasDefaultServer(yield) {
		t.Fatalf("让位版里不该有 default_server：\n%s", yield)
	}
}

// 无域名 + 80 的站，生成的配置必须是 server_name _ 加 default_server。
// 早先几处"启动自愈/补建配置"拿站点名顶替空域名，生成出来的是
// server_name demo1 www.demo1; listen 80;——默认位没了，IP 访问 404。
func TestRenderNginxConfUnboundSiteTakes80Default(t *testing.T) {
	oldData, oldDB := DataDir, db
	DataDir = t.TempDir()
	db = &Store{}
	defer func() { DataDir, db = oldData, oldDB }()

	conf, err := renderNginxConf("demo1", "", filepath.Join(DataDir, "www", "demo1"), 80, 0, "", false, nginxOpts{})
	if err != nil {
		t.Fatalf("生成配置报错：%v", err)
	}
	if !confHasDefaultServer(conf) {
		t.Fatalf("无域名 80 站没占住默认位：\n%s", conf)
	}
	if !strings.Contains(conf, "server_name _;") {
		t.Fatalf("无域名站的 server_name 应该是 _，不能编个站点名：\n%s", conf)
	}
	if strings.Contains(conf, "server_name demo1") {
		t.Fatalf("配置里不该出现拿站点名当域名：\n%s", conf)
	}
}

// 台账没读进来时不许硬猜：读不到站点就该报错，让调用方退回去自己占位，
// 而不是假装"已经补好了"。
func TestEnsureSiteHolds80DefaultNeedsStore(t *testing.T) {
	old := db
	db = nil
	defer func() { db = old }()

	if err := ensureSiteHolds80Default("没有这个站_none"); err == nil {
		t.Fatal("台账为空时应该报错")
	}
}
