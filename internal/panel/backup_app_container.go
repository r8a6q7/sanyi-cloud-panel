// 容器型应用的备份恢复：包里记的是"怎么把容器重新跑起来"，恢复时照着跑一遍。
//
// 为什么不跟原生程序共用一条路：原生程序恢复是「建目录、拷文件、装守护单元」，
// 容器型没有程序目录、没有 systemd 单元，硬套只会得到一条反代还在、后面没人听的空应用。
// 那比不恢复更坏——页面显示"恢复成功"，打开却是一片 502。

package panel

import (
	"net"
	"os"
	"strconv"
	"strings"
)

// appManifestContainer 清单里这条应用是不是容器型。
func appManifestContainer(m manifestApp) bool {
	return strings.EqualFold(strings.TrimSpace(m.Kind), appCtrKind)
}

// appCtrManifestVolumes 清单里的卷逐条过白名单。返回能用的，和不能用的说明。
//
// 一条不合格不让整条应用作废：丢一个卷比整条应用恢复不了损失小，
// 但必须在恢复结果里说清楚，不然用户以为数据目录还在，一进页面是个空库。
func appCtrManifestVolumes(list []string) ([]string, []string) {
	out := make([]string, 0, len(list))
	bad := []string{}
	for _, v := range list {
		clean, err := appCtrVolumeCheck(v)
		if err != nil {
			bad = append(bad, v+"（"+err.Error()+"）")
			continue
		}
		out = append(out, clean)
	}
	return out, bad
}

// appCtrManifestEnv 清单里的环境变量（存的是 KEY=VALUE 数组）走同一套校验。
func appCtrManifestEnv(list []string) ([]string, error) {
	return appCtrEnvCheck(strings.Join(list, "\n"))
}

// appHostPortReserved 这个本机端口还能不能用给容器：台账占着、系统保留、
// 系统上已经有人听着，都算不能用。
func appHostPortReserved(p int) bool {
	if p < 1024 || p > 65535 || p == 80 || p == 443 || (Port > 0 && p == Port) {
		return true
	}
	for _, a := range db.Apps {
		if _, ps, err := net.SplitHostPort(a.Target); err == nil {
			if n, e := strconv.Atoi(strings.TrimSpace(ps)); e == nil && n == p {
				return true
			}
		}
	}
	for _, s := range db.Sites {
		sp := s.Port
		if sp == 0 {
			sp = 80
		}
		if sp == p {
			return true
		}
	}
	return portListeningFn(p)
}

// appCtrManifestHostPort 恢复时定"容器在宿主机上听哪个端口"。
//
// 优先用清单里的（地址不变，域名解析和证书都还对着它）；被占或者这台机器不认这个端口，
// 才另挑一个，并把话说清楚——不然用户按老习惯连不上，只会觉得恢复坏了。
func appCtrManifestHostPort(m manifestApp) (int, string) {
	if t, err := parseAppTarget(m.Target); err == nil {
		if _, ps, e := net.SplitHostPort(t); e == nil {
			if p, e2 := strconv.Atoi(strings.TrimSpace(ps)); e2 == nil && !appHostPortReserved(p) {
				return p, ""
			}
		}
	}
	p := pickFreeAppPort()
	if p == 0 {
		return 0, "这台机器上一个空闲端口都挑不出来，容器没起；先看看是不是建了太多应用"
	}
	return p, "原来那条应用的本机端口在这台机器上用不了（被占或不允许），面板另挑了一个：" + strconv.Itoa(p)
}

// appCtrManifestPlan 把清单里一条容器应用变成"要落台账的那条应用"。
// 纯校验 + 组数据，不碰磁盘、不起容器，测试直接喂清单比结果。
//
// 返回：App（ID 还没给）、本机端口、要告诉用户的话、以及不可恢复时的原因。
func appCtrManifestPlan(m manifestApp) (App, int, []string, string) {
	var a App
	notes := []string{}
	name := strings.ToLower(strings.TrimSpace(m.Name))
	if !appNameRe.MatchString(name) {
		return a, 0, nil, "应用名不合法，跳过"
	}
	for _, x := range db.Apps {
		if x.Name == name {
			return a, 0, nil, "这台机器上已经有同名应用「" + name + "」，跳过"
		}
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return a, 0, nil, "这台机器上有同名网站「" + name + "」，跳过（两者共用一套配置目录）"
		}
	}
	if strings.TrimSpace(m.Domain) == "" {
		return a, 0, nil, "清单里没有域名，跳过"
	}
	if why := appDomainConflict(m.Domain, 0); why != "" {
		return a, 0, nil, why
	}
	path, perr := normalizeAppPath(m.Path)
	if perr != nil {
		return a, 0, nil, perr.Error()
	}
	image, ierr := appCtrImageCheck(m.Image)
	if ierr != nil {
		return a, 0, nil, "清单里的镜像名用不了：" + ierr.Error()
	}
	ctrPort, cerr := appCtrPortCheck(strconv.Itoa(m.CtrPort))
	if cerr != nil {
		return a, 0, nil, "清单里「容器里的端口」用不了：" + cerr.Error()
	}
	// 清单里 0 = 当时就没设上限，不是"填了个 0"；别拿校验函数把 0 当非法拒掉。
	memMB := 0
	if m.MemMB > 0 {
		var merr error
		memMB, merr = appCtrMemCheck(strconv.Itoa(m.MemMB))
		if merr != nil {
			return a, 0, nil, "清单里的内存上限用不了：" + merr.Error()
		}
	}
	envs, eerr := appCtrManifestEnv(m.Env)
	if eerr != nil {
		return a, 0, nil, "清单里的环境变量用不了：" + eerr.Error()
	}
	vols, badVols := appCtrManifestVolumes(m.Volumes)
	if len(badVols) > 0 {
		notes = append(notes, "这些数据目录在这台机器上不认，没挂上："+strings.Join(badVols, "、"))
	}
	hostPort, portNote := appCtrManifestHostPort(m)
	if hostPort == 0 {
		return a, 0, nil, portNote
	}
	if portNote != "" {
		notes = append(notes, portNote)
	}
	a = App{
		Name: name, Kind: appCtrKind, Domain: m.Domain, Path: path,
		Target: "127.0.0.1:" + strconv.Itoa(hostPort), Status: 1, CreatedAt: now(),
		Image: image, CtrPort: ctrPort, Volumes: vols, Env: envs, MemMB: memMB,
	}
	return a, hostPort, notes, ""
}

// importOneAppContainer 按清单重建一条容器型应用：校验 → 建数据目录 → 发反代 →
// 落台账 → 后台拉镜像起容器。
//
// 容器不能在恢复流程里当场拉：恢复整个流程跑在全局写锁里，拉镜像几分钟，
// 这期间全站所有写操作都排队。所以台账先落地（反代立刻能用），
// 拉镜像起容器交给后台任务，进度在应用页那条上显示。
func importOneAppContainer(m manifestApp, user string) (*App, string) {
	a, hostPort, notes, errMsg := appCtrManifestPlan(m)
	if errMsg != "" {
		return nil, errMsg
	}
	// 数据目录先建好：docker 会自己建，但建出来是 root 的，而且失败报错看不懂。
	for _, v := range a.Volumes {
		host := strings.SplitN(v, ":", 2)[0]
		if err := os.MkdirAll(host, 0o755); err != nil {
			return nil, "数据目录 " + host + " 建不出来：" + err.Error()
		}
	}
	a.ID = db.next("apps")
	if err := publishApp(a); err != nil {
		return nil, "反代配置没发出去：" + err.Error()
	}
	db.Apps = append(db.Apps, a)
	db.save()

	key := "app:" + a.Name
	if user == "" {
		user = "admin"
	}
	if !startBGJob(dockerJob, key, "恢复容器 "+a.Name, user, "恢复容器应用", func(stage func(string)) error {
		warn, derr := appCtrDeploy(a, hostPort, stage)
		if derr != nil {
			appCtrRemoveQuiet(a.Name)
			return derr
		}
		if warn != "" {
			dockerJob.setFinal("容器起来了，但有件事要说：" + warn)
		}
		return nil
	}) {
		notes = append(notes, "面板正忙着别的事，容器还没开始拉：到应用页点一次「改」保存，它就会起来")
	} else {
		notes = append(notes, "正在后台拉镜像起容器（第一次要几分钟），进度在这条应用的位置上，别关页面")
	}
	if a.MemMB == 0 {
		notes = append(notes, "清单里没记内存上限，容器跑飞了会拖慢整台机器；在「改」里填一个更稳")
	}

	msg := "容器应用已重建：" + a.Domain + strings.TrimSuffix(a.Path, "/") + " → 本机 " +
		strconv.Itoa(hostPort) + " → 容器里的 " + strconv.Itoa(a.CtrPort) + "（镜像 " + a.Image + "）"
	if len(notes) > 0 {
		msg += "。" + strings.Join(notes, "；")
	}
	return &a, msg
}

// restoreAppContainerInPlace 这台机器上已经有这条容器应用：重发反代，容器不动。
//
// 为什么不动容器：就地恢复的约定是「只换内容不换地址」，而容器跑起来之后
// 镜像、端口、卷、环境变量都改不了，想换只能重建——重建就是几秒的断服。
// 用户点的可能只是"把昨天的数据倒回来"，不该顺手把线上服务重启了。
// 包里镜像跟本机不一样时，明说怎么换。
func restoreAppContainerInPlace(cur App, m manifestApp) (bool, string) {
	notes := []string{}
	if err := publishApp(cur); err != nil {
		return false, "反代配置没发出去：" + err.Error()
	}
	notes = append(notes, "反代配置按现在的台账重新发布")
	notes = append(notes, "容器没动：就地恢复不重启正在跑的服务")
	want := strings.TrimSpace(m.Image)
	if want != "" && want != strings.TrimSpace(cur.Image) {
		notes = append(notes, "包里的镜像是 "+want+"，这台机器上跑的是 "+cur.Image+
			"；要换成包里的，到「改」里把镜像改成它再保存（会重建容器，会断几秒）")
	}
	if len(m.Volumes) > 0 && len(cur.Volumes) == 0 {
		notes = append(notes, "包里记着数据目录，这台机器上的这条应用没挂；要挂到「改」里填一次")
	}
	return true, strings.Join(notes, "；")
}
