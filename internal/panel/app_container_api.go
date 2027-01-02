// 容器型应用的建与改。
//
// 放在单独文件里是因为 app_host.go 已经一千多行了，而这两条路跟原生程序
// 只有"校验什么、谁来起进程"不一样，写在一起会互相干扰。
//
// 共同点：反代、域名查重、路径规范化、台账结构全部复用；
// 不同点：起进程的是 docker，拉镜像可能几分钟。
package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// appCtrNumVal 读一个"应该是数字"的字段。前端传的是输入框的字符串，
// 但直接调接口的人（脚本、别的程序）常常就传个数字——两种都收，
// 否则会得到一句"要填容器里的端口"而实际填了。
func appCtrNumVal(m map[string]any, key string) string {
	switch v := m[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	case json.Number:
		return v.String()
	}
	return ""
}

// appCtrVolumesCheck 多条卷，一行一个。
func appCtrVolumesCheck(raw string) ([]string, error) {
	out := make([]string, 0, 2)
	for _, ln := range strings.Split(raw, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		v, err := appCtrVolumeCheck(ln)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		if len(out) > appCtrMaxVolumes {
			return nil, fmt.Errorf("数据目录最多 %d 条", appCtrMaxVolumes)
		}
	}
	return out, nil
}

// appCtrFields 把请求里的容器参数一次校验完。建和改都走它，免得两边规则不一样。
type appCtrFields struct {
	Image    string
	CtrPort  int
	HostPort int
	Volumes  []string
	Env      []string
	MemMB    int
}

func appCtrParseFields(m map[string]any) (appCtrFields, error) {
	var f appCtrFields
	var err error
	if f.Image, err = appCtrImageCheck(strVal(m, "image")); err != nil {
		return f, err
	}
	if f.CtrPort, err = appCtrPortCheck(appCtrNumVal(m, "ctr_port")); err != nil {
		return f, err
	}
	if f.HostPort, err = appCtrHostPortCheck(appCtrNumVal(m, "target")); err != nil {
		return f, err
	}
	if f.Volumes, err = appCtrVolumesCheck(strVal(m, "volumes")); err != nil {
		return f, err
	}
	if f.Env, err = appCtrEnvCheck(strVal(m, "env")); err != nil {
		return f, err
	}
	if f.MemMB, err = appCtrMemCheck(appCtrNumVal(m, "mem_mb")); err != nil {
		return f, err
	}
	// 容器型不写连接参数文件：参数文件是放在宿主目录里给原生程序 source 的，
	// 容器里怎么读、挂到哪、属主是谁全都不一定。与其写一份读不到的，
	// 不如让用户自己在环境变量里填——那是容器最标准的做法。
	if strings.TrimSpace(strVal(m, "db")) != "" {
		return f, fmt.Errorf("容器型应用不自动写连库参数文件（容器里读不到）。库的地址、账号、密码在「数据库」页能看，填到下面的环境变量里，比如 DB_HOST=127.0.0.1")
	}
	return f, nil
}

// apiAppCreateContainer 建一个容器型应用。
//
// 走后台任务：拉镜像可能几分钟，面板的写超时是 120 秒，同步等一定断。
// 所以这里只做校验和占坑，页面轮询 /api/docker/job 看进度。
func apiAppCreateContainer(w http.ResponseWriter, r *http.Request, name, domain string, m map[string]any) {
	path, err := normalizeAppPath(strVal(m, "path"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	f, err := appCtrParseFields(m)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	hostPort := f.HostPort
	autoPort := false
	if hostPort == 0 {
		hostPort = pickFreeAppPort()
		if hostPort == 0 {
			failJSON(w, "这台机器上暂时挑不出空闲端口，本机端口那一栏手动填一个（1024 以上）", 1)
			return
		}
		autoPort = true
	}
	target := "127.0.0.1:" + strconv.Itoa(hostPort)
	if _, err := parseAppTarget(target); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	a := App{
		Name: name, Kind: appCtrKind, Domain: domain, Path: path, Target: target,
		Status: 1, CreatedAt: now(),
		Image: f.Image, CtrPort: f.CtrPort, Volumes: f.Volumes, Env: f.Env, MemMB: f.MemMB,
	}
	a.ID = db.next("apps")

	key := "app:" + name
	user := sessionOf(r).Username
	started := startBGJob(dockerJob, key, "部署容器 "+name, user, "新建容器应用", func(stage func(string)) error {
		warn, derr := appCtrDeploy(a, hostPort, stage)
		if derr != nil {
			appCtrRemoveQuiet(a.Name)
			return derr
		}
		stage("发反代配置")
		if perr := publishApp(a); perr != nil {
			appCtrRemoveQuiet(a.Name)
			return fmt.Errorf("反代配置没发出去，容器已经撤掉了：%s", perr.Error())
		}
		storeMu.Lock()
		db.Apps = append(db.Apps, a)
		db.save()
		storeMu.Unlock()

		msg := "建好了：访客走 " + a.Domain + strings.TrimSuffix(a.Path, "/") + " → 本机 " +
			strconv.Itoa(hostPort) + " → 容器里的 " + strconv.Itoa(a.CtrPort)
		if autoPort {
			msg += "。本机端口是面板挑的（" + strconv.Itoa(hostPort) + "），不用记，反代已经对上了"
		}
		if a.MemMB == 0 {
			msg += "。没设内存上限，容器跑飞了会把整台机器拖慢——在「改」里填一个更稳"
		}
		if warn != "" {
			msg += "。" + warn
		}
		dockerJob.setFinal(msg)
		return nil
	})
	if !started {
		snap := dockerJob.snapshot()
		stage, _ := snap["stage"].(string)
		if stage == "" {
			stage = "另一件事"
		}
		failJSON(w, "面板正在干"+stage+"，等它完了再点（拉镜像和装 Docker 不能同时干）", 1)
		return
	}
	okJSON(w, map[string]any{"job": true, "key": key, "name": name}, "开始拉镜像、起容器了，进度在这条应用的位置上显示，别关页面")
}

// apiAppUpdateContainer 改容器型应用：域名、路径、镜像、端口、卷、环境变量、内存。
//
// 改了跟容器有关的东西就是重建（rm -f 再 run）：容器跑起来之后镜像、
// 端口、卷、环境变量都改不了，这是 docker 自己的规矩，不是面板偷懒。
// 重建失败会拿旧参数再起一次，尽量不让服务断在那儿。
func apiAppUpdateContainer(w http.ResponseWriter, r *http.Request, idx int, old App, m map[string]any) {
	domain := strings.TrimSpace(strVal(m, "domain"))
	if domain == "" {
		failJSON(w, "域名不能空着，访客得知道从哪个地址进这个应用", 1)
		return
	}
	if why := appDomainConflict(domain, old.ID); why != "" {
		failJSON(w, why, 1)
		return
	}
	path, err := normalizeAppPath(strVal(m, "path"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	f, err := appCtrParseFields(m)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 页面不回显环境变量的值（里面常有机密码），所以"这一栏空着"必须是"不动"。
	// 否则用户只是改个内存上限，密码就被当成空值删掉了。
	if strings.TrimSpace(strVal(m, "env")) == "" && len(f.Env) == 0 {
		f.Env = old.Env
	}
	hostPort := f.HostPort
	if hostPort == 0 {
		// 没填就沿用原来那个：改个镜像不该顺手换端口，换端口等于所有
		// 写死了地址的调用方一起坏掉。
		hostPort = appCtrHostPortOf(old)
	}
	if hostPort == 0 {
		failJSON(w, "本机端口那一栏填一个（1024 以上），或者留空让面板挑", 1)
		return
	}
	target := "127.0.0.1:" + strconv.Itoa(hostPort)
	if _, err := parseAppTarget(target); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	next := old
	next.Domain, next.Path, next.Target = domain, path, target
	next.Image, next.CtrPort, next.Volumes, next.Env, next.MemMB = f.Image, f.CtrPort, f.Volumes, f.Env, f.MemMB

	key := "app:" + old.Name
	user := sessionOf(r).Username
	started := startBGJob(dockerJob, key, "重建容器 "+old.Name, user, "改容器应用", func(stage func(string)) error {
		warn, derr := appCtrDeploy(next, hostPort, stage)
		if derr != nil {
			// 退回去：拉镜像失败的阶段旧容器还活着，run 失败时已经被删了。
			// 两种都拿旧参数再起一次，能起来就不算把服务弄断。
			stage("按原来的配置把容器起回来")
			if _, rerr := appCtrDeploy(old, appCtrHostPortOf(old), func(string) {}); rerr == nil {
				return fmt.Errorf("%s。已经按原来的配置把容器起回来了，服务没断，改对参数再存一次", derr.Error())
			}
			return fmt.Errorf("%s。按原配置也没能起回来，这条应用现在是断的：把参数改对了再保存一次", derr.Error())
		}
		stage("发反代配置")
		if perr := publishApp(next); perr != nil {
			// 反代没发出去等于新容器白起：退回旧配置，连容器一起
			_, _ = appCtrDeploy(old, appCtrHostPortOf(old), func(string) {})
			return fmt.Errorf("反代配置没换成功，已经退回原来的容器：%s", perr.Error())
		}
		storeMu.Lock()
		db.Apps[idx] = next
		db.save()
		storeMu.Unlock()

		msg := "改好了，容器按新参数重建了一次：" + next.Domain + strings.TrimSuffix(next.Path, "/") +
			" → 本机 " + strconv.Itoa(hostPort) + " → 容器里的 " + strconv.Itoa(next.CtrPort)
		if warn != "" {
			msg += "。" + warn
		}
		dockerJob.setFinal(msg)
		return nil
	})
	if !started {
		snap := dockerJob.snapshot()
		stage, _ := snap["stage"].(string)
		if stage == "" {
			stage = "另一件事"
		}
		failJSON(w, "面板正在干"+stage+"，等它完了再存", 1)
		return
	}
	okJSON(w, map[string]any{"job": true, "key": key, "name": old.Name}, "在重建容器，进度在这条应用的位置上显示")
}

// appCtrUptime 容器起来多久了，给页面显示"刚重启过"这种信息。
func appCtrUptime(name string) time.Duration {
	out, code, err := appCtrDocker([]string{"inspect", "--format", "{{.State.StartedAt}}", appCtrName(name)}, appCtrOpTimeout)
	if err != nil || code != 0 {
		return 0
	}
	s := strings.TrimSpace(out)
	if s == "" {
		return 0
	}
	if t, perr := time.Parse(time.RFC3339Nano, s); perr == nil {
		return time.Since(t)
	}
	return 0
}
