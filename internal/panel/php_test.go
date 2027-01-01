// PHP 版本管理的测试。重点守三件事：
//  1. 版本号格式不能乱写
//  2. 站点要 PHP 却没给版本、或版本在本机不存在，必须拒绝，而不是生成一个必定 502 的配置
//  3. 不要 PHP 的站，配置里一根 fastcgi 都不该出现
package panel

import (
	"strings"
	"testing"
)

func TestIsPHPVersion(t *testing.T) {
	good := []string{"7.4", "8.0", "8.3", "5.6"}
	bad := []string{"", "8", "8.3.1", "abc", "8.x", "88.99", ".", "8."}
	for _, v := range good {
		if !isPHPVersion(v) {
			t.Errorf("%q 应该算合法版本号", v)
		}
	}
	for _, v := range bad {
		if isPHPVersion(v) {
			t.Errorf("%q 不该算合法版本号", v)
		}
	}
}

func TestVersionLess(t *testing.T) {
	if !versionLess("7.4", "8.3") {
		t.Error("7.4 应该小于 8.3")
	}
	if versionLess("8.3", "7.4") {
		t.Error("8.3 不该小于 7.4")
	}
	if versionLess("8.10", "8.9") {
		t.Error("8.10 不该小于 8.9（按数字比，不按字符串比）")
	}
	if !versionLess("8.9", "8.10") {
		t.Error("8.9 应该小于 8.10")
	}
}

// 要 PHP 却没给版本：必须拒绝
func TestCheckPHPVersionEmptyRejected(t *testing.T) {
	if why := checkPHPVersionUsable(""); why == "" {
		t.Fatal("空版本号应该被拒绝")
	}
}

// 版本号乱写：必须拒绝
func TestCheckPHPVersionMalformedRejected(t *testing.T) {
	for _, v := range []string{"php8", "8.3.1", "latest"} {
		if why := checkPHPVersionUsable(v); why == "" {
			t.Errorf("版本号 %q 应该被拒绝", v)
		}
	}
}

// 本机没有的版本：必须拒绝，不能回退到 9000 端口
func TestCheckPHPVersionMissingRejected(t *testing.T) {
	if why := checkPHPVersionUsable("5.2"); why == "" {
		t.Fatal("本机不存在的版本应该被拒绝")
	} else if !strings.Contains(why, "5.2") {
		t.Errorf("拒绝理由里应该带上是哪个版本：%s", why)
	}
}

// 不要 PHP 的站：配置里不能有 fastcgi，也不能有 index.php 兜底
func TestRenderNginxConfWithoutPHP(t *testing.T) {
	conf, err := renderNginxConf("demo", "demo.example.com", "/www/wwwroot/demo", 80, 0, "", false)
	if err != nil {
		t.Fatalf("普通静态站不该报错：%v", err)
	}
	if strings.Contains(conf, "fastcgi") {
		t.Error("不要 PHP 的站不该出现 fastcgi")
	}
	if strings.Contains(conf, "/index.php") {
		t.Error("不要 PHP 的站不该把 404 兜给 index.php")
	}
	if !strings.Contains(conf, "try_files $uri $uri/ =404;") {
		t.Error("静态站找不到文件应该老实 404")
	}
}

// 要 PHP 但版本不存在：必须报错，绝不能返回一份「语法正确但一定 502」的配置
func TestRenderNginxConfRejectsMissingPHP(t *testing.T) {
	if _, err := renderNginxConf("demo", "demo.example.com", "/www/wwwroot/demo", 80, 1, "5.2", false); err == nil {
		t.Fatal("本机没有 PHP 5.2，却生成出了配置")
	}
	if _, err := renderNginxConf("demo", "demo.example.com", "/www/wwwroot/demo", 80, 1, "", false); err == nil {
		t.Fatal("要 PHP 却没给版本，却生成出了配置")
	}
}

// 本机真有的版本：配置里的 fastcgi_pass 必须是那个版本的 socket
func TestRenderNginxConfUsesRequestedSocket(t *testing.T) {
	ver := firstRunningPHPVersion()
	if ver == "" {
		t.Skip("这台机器没有在跑的 PHP-FPM，跳过")
	}
	conf, err := renderNginxConf("demo", "demo.example.com", "/www/wwwroot/demo", 80, 1, ver, false)
	if err != nil {
		t.Fatalf("本机有 PHP %s 却报错：%v", ver, err)
	}
	sock := phpSocketFor(ver)
	if !strings.Contains(conf, "fastcgi_pass unix:"+sock+";") {
		t.Errorf("配置里的 fastcgi_pass 不是 PHP %s 的 socket：\n%s", ver, conf)
	}
	if strings.Contains(conf, "127.0.0.1:9000") {
		t.Error("不该再有回退到 9000 端口这种写法")
	}
	if !strings.Contains(conf, "try_files $uri $uri/ /index.php?$args;") {
		t.Error("PHP 站找不到文件要兜给 index.php，不然 WordPress 伪静态不工作")
	}
}
