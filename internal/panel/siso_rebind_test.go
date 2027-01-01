package panel

// 站点换 PHP 版本：它那套独立身份得跟着搬到新版本上。
//
// 多版本的机器上，池文件是按版本分目录放的（8.3 在 /etc/php/8.3/fpm/pool.d，
// 8.4 在 /etc/php/8.4/fpm/pool.d）。只改台账里的版本号不动池，配置里的 socket
// 会指向新版本目录下一个没人听的 sock——站点当场 502，页面还写着"独立运行"。
//
// 这条路径在测试机上验不了（那台只有 8.3 一个版本），所以用替身把两个版本的
// 池目录都摆出来，钉住两件事：**先建新的再删旧的**（中间不能有空窗），
// **新版本建不起来时旧池必须原样留着**。

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// rebindEnv 两个版本的池目录、socket 目录、临时目录全挪到 t.TempDir 下。
func rebindEnv(t *testing.T) (base, d83, d84, s83, s84 string) {
	t.Helper()
	base = t.TempDir()
	d83 = filepath.Join(base, "pool83")
	d84 = filepath.Join(base, "pool84")
	s83 = filepath.Join(base, "sock83")
	s84 = filepath.Join(base, "sock84")
	for _, d := range []string{d83, d84, s83, s84} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldPool, oldSock, oldBases := sisoPoolDirFn, sisoSockDirFn, sisoPoolBasesFn
	oldTmp, oldLog := sisoTmpRoot, sisoLogRoot
	oldLook, oldRun, oldCtl, oldReady := sisoLookup, appSvcRun, appSvcSystemctl, appSvcSystemdReady

	sisoPoolDirFn = func(v string) string {
		switch v {
		case "8.3":
			return d83
		case "8.4":
			return d84
		}
		return ""
	}
	sisoSockDirFn = func(v string) string {
		switch v {
		case "8.3":
			return s83
		case "8.4":
			return s84
		}
		return ""
	}
	sisoPoolBasesFn = func() []string { return []string{d83, d84} }
	sisoTmpRoot = filepath.Join(base, "tmp")
	sisoLogRoot = filepath.Join(base, "log")
	sisoLookup = func(name string) (*user.User, error) {
		// 桩给的属主必须是当前进程自己的 uid/gid：chown 改成自己已有的属主是允许的，
		// 改成别人的要 root。以前这里写死 1234，本地跑（进程就是 1234）能过，
		// CI 上换成 runner 用户就 EPERM 挂掉——测试本来就只验"搬池的顺序"，
		// 不该顺带验跑它的人是谁。
		uid := strconv.Itoa(os.Geteuid())
		gid := strconv.Itoa(os.Getegid())
		return &user.User{Username: name, Uid: uid, Gid: gid, HomeDir: "/nonexistent"}, nil
	}
	appSvcRun = func(bin string, args ...string) (string, int, error) { return "", 0, nil }
	appSvcSystemctl = func(args ...string) (string, int, error) { return "", 0, nil }
	appSvcSystemdReady = func() bool { return true }

	t.Cleanup(func() {
		sisoPoolDirFn, sisoSockDirFn, sisoPoolBasesFn = oldPool, oldSock, oldBases
		sisoTmpRoot, sisoLogRoot = oldTmp, oldLog
		sisoLookup, appSvcRun, appSvcSystemctl, appSvcSystemdReady = oldLook, oldRun, oldCtl, oldReady
	})
	return base, d83, d84, s83, s84
}

// 换版本：新版本的池建起来（内容指向新版本的 socket），旧版本那份清掉。
func TestSisoRebindMovesPoolToNewVersion(t *testing.T) {
	base, d83, d84, _, s84 := rebindEnv(t)
	name := "rb"
	root := filepath.Join(base, "wwwroot", name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPool := filepath.Join(d83, sisoPoolName(name)+".conf")
	if err := os.WriteFile(oldPool, []byte("[old]\nuser = nginx\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := sisoRebind(name, root, "8.3", "8.4"); err != nil {
		t.Fatalf("换版本不该失败：%v", err)
	}
	newPool := filepath.Join(d84, sisoPoolName(name)+".conf")
	b, err := os.ReadFile(newPool)
	if err != nil {
		t.Fatalf("新版本上没有池，配置会指到一个没人听的 socket：%v", err)
	}
	want := filepath.Join(s84, sisoPoolName(name)+".sock")
	if !strings.Contains(string(b), "listen = "+want) {
		t.Fatalf("新池的 socket 不是新版本的：%s", b)
	}
	if _, err := os.Stat(oldPool); !os.IsNotExist(err) {
		t.Fatalf("旧版本的池没清掉，两个 master 会抢同一个站：%v", err)
	}
}

// 新版本建不起来：旧池必须原样留着，站点还在旧版本上正常跑。
func TestSisoRebindKeepsOldPoolWhenNewFails(t *testing.T) {
	base, d83, _, _, _ := rebindEnv(t)
	name := "rbfail"
	root := filepath.Join(base, "wwwroot", name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPool := filepath.Join(d83, sisoPoolName(name)+".conf")
	body := "[old]\nuser = nginx\n"
	if err := os.WriteFile(oldPool, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// 让新版本"认不出装在哪"：探测返回空目录
	sisoPoolDirFn = func(v string) string {
		if v == "8.4" {
			return ""
		}
		return d83
	}

	if err := sisoRebind(name, root, "8.3", "8.4"); err == nil {
		t.Fatal("新版本认不出装在哪，就该当场报错，不能假装成功")
	}
	got, err := os.ReadFile(oldPool)
	if err != nil {
		t.Fatalf("新版本没建成，旧池却被删了——站点当场 502：%v", err)
	}
	if string(got) != body {
		t.Fatalf("旧池被改了：%q", got)
	}
}

// 没有池的站（本来就不独立）：换版本什么都不做，别顺手给人建一套身份。
func TestSisoRebindNoopWhenNotIsolated(t *testing.T) {
	base, _, d84, _, _ := rebindEnv(t)
	name := "rbplain"
	root := filepath.Join(base, "wwwroot", name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sisoRebind(name, root, "8.3", "8.4"); err != nil {
		t.Fatalf("不独立的站换版本不该报错：%v", err)
	}
	if ents, _ := os.ReadDir(d84); len(ents) != 0 {
		t.Fatalf("不独立的站被顺手建了池：%v", ents)
	}
}

// 版本没变、或新版本是空的：什么都不做。
func TestSisoRebindSameVersionNoop(t *testing.T) {
	base, d83, d84, _, _ := rebindEnv(t)
	name := "rbsame"
	root := filepath.Join(base, "wwwroot", name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d83, sisoPoolName(name)+".conf"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sisoRebind(name, root, "8.3", "8.3"); err != nil {
		t.Fatal(err)
	}
	if err := sisoRebind(name, root, "8.3", ""); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(d84); len(ents) != 0 {
		t.Fatalf("版本没变却动了池目录：%v", ents)
	}
}

// 换版本的顺序是"搬池 → 发配置 → 落账"。配置那一步失败（nginx -t 不过、
// 默认位被占）时，台账和配置还在旧版本、池已经搬到新版——旧 socket 已经没了，
// 站点下一个请求就是 502。这时必须把池原路搬回去。
func TestRebindBackOnPublishFail(t *testing.T) {
	base, d83, d84, s83, _ := rebindEnv(t) // 返回值顺序是 83/84，别取错了一个
	name := "rbback"
	root := filepath.Join(base, "wwwroot", name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// 模拟"已经搬到 8.4 了"
	newPool := filepath.Join(d84, sisoPoolName(name)+".conf")
	if err := os.WriteFile(newPool, []byte("[new]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rebindBackOnPublishFail(Site{ID: 1, Name: name, RootPath: root, PHPEnabled: 1, PHPVersion: "8.4"}, "8.3", "admin")

	if _, err := os.Stat(filepath.Join(d83, sisoPoolName(name)+".conf")); err != nil {
		t.Fatalf("池没搬回旧版本，站点会 502：%v", err)
	}
	b, err := os.ReadFile(filepath.Join(d83, sisoPoolName(name)+".conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "listen = "+filepath.Join(s83, sisoPoolName(name)+".sock")) {
		t.Fatalf("搬回去的池 socket 不对：%s", b)
	}
	if _, err := os.Stat(newPool); !os.IsNotExist(err) {
		t.Fatalf("新版本那份池没清掉：%v", err)
	}

	// 没换过版本（fromVersion 为空）时什么都不该干
	rebindBackOnPublishFail(Site{ID: 2, Name: "rbnone", PHPVersion: "8.4"}, "", "admin")
	if _, err := os.Stat(filepath.Join(d84, sisoPoolName("rbnone")+".conf")); !os.IsNotExist(err) {
		t.Fatal("没换过版本却去动了池")
	}
}

// 目录不在时"交属主"必须报错，不能静默成功。
// 以前 WalkDir 对不存在的根只回调一次带错的项、回调把它吞掉，于是
// 一键改独立在缺目录的站上"成功了"，其实一个文件都没交过去。
func TestSisoOwnTreeRefusesMissingDir(t *testing.T) {
	base, _, _, _, _ := rebindEnv(t)
	if err := sisoOwnTree(filepath.Join(base, "nope"), "od"); err == nil {
		t.Fatal("目录不在却当成交好了，站点会打不开还写着独立")
	} else if !strings.Contains(err.Error(), "已经不在了") {
		t.Fatalf("要说清是目录不在：%v", err)
	}
}
