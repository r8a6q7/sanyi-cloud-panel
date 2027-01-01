package panel

// 应用托管：台账里没有、机器上还留着的服务
//
// 一条应用让面板管着时会在系统里留下两样东西：`/etc/systemd/system/sanyi-app-<名字>.service`
// 单元文件，和 `sanyi-app-<名字>` 这个专用账号。删应用、把应用改回"自己跑"的时候面板会一起收走，
// 但收不干净的时候是有的：
//   - 进程当时停不掉（端口占着、卡在 D 状态），`systemctl stop` 失败 → 单元和账号都留下
//   - 从旧机器把 /etc/systemd/system 整个搬过来
//   - 手工删过台账（改了 store.json、回滚过一次备份）
//
// 留下的后果不算"炸"，但很讨厌：单元是 enable 过的，**每次开机 systemd 都会把那个程序拉起来**，
// 端口被它占着，用户再建同名应用就绑不上端口，报错只有"端口被占"，查不出谁占的；
// 页面上又找不到这条应用（台账没了），等于没人认领。专用账号也一直挂在系统里。
//
// 所以这里做两件事：列出来（名字、跑没跑、开机自启没、账号在不在），点一下清掉。
// 清掉 = 停 + 取消自启 + 删单元 + daemon-reload + 删专用账号；**程序文件一个字不动**
// （那是用户的代码，可能还要接着用，只是不再由面板管）。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const appSvcSuffix = ".service"

type orphanAppSvc struct {
	Name string `json:"name"`
	Unit string `json:"unit"`
	// Active 是 systemd 的 ActiveState（active / inactive / failed）；问不到就是 unknown。
	Active  string `json:"active"`
	Running bool   `json:"running"`
	Enabled bool   `json:"enabled"`
	// InLedger 这个应用在台账里还在，只是设置成了"自己跑"。这种也不算正常：
	// 单元还在开机就会被拉起来，跟"面板不管它"是两回事。
	InLedger bool `json:"in_ledger"`
	// Dangling 单元文件已经不在了、只剩开机自启的那条软链。
	// 这种 systemd 在开机时会按软链去加载，找不到文件就报一条失败；页面上从来没人管。
	Dangling   bool   `json:"dangling"`
	Link       string `json:"link,omitempty"`
	User       string `json:"user"`
	UserExists bool   `json:"user_exists"`
}

// appOrphanScope 谁是"应该有一个单元"的。
//
// 只有 Run 是"让面板管着"的应用才该有单元。其余两种情况都算要清的：
//   - 台账里压根没这个名字（删了应用没删干净、搬机器搬过来的）
//   - 台账里有，但改成了"自己跑"（改的时候面板会去卸载单元，卸载失败就留下了）
//
// 分开记 all 是为了在页面上把第二种说清楚——不然用户看见"孤儿"里有自己认识的名字会以为见鬼了。
type appOrphanScope struct {
	svc map[string]bool
	all map[string]bool
}

// orphanAppScope 抄一份台账。调用方要持着 storeMu。
func orphanAppScope() appOrphanScope {
	sc := appOrphanScope{svc: map[string]bool{}, all: map[string]bool{}}
	for _, a := range db.Apps {
		sc.all[a.Name] = true
		if a.Run == appSvcRunService {
			sc.svc[a.Name] = true
		}
	}
	return sc
}

// appSvcUnitDir 单元文件所在目录。跟着 appSvcUnitPathFn 走，测试把路径指到临时目录时这里自动跟上。
func appSvcUnitDir() string { return filepath.Dir(appSvcUnitPathFn("probe")) }

// appSvcUserExists 专用账号还在不在。
func appSvcUserExists(name string) bool {
	out, code, err := appSvcRun("id", "-u", appSvcUserName(name))
	return err == nil && code == 0 && strings.TrimSpace(out) != ""
}

// orphanAppRef 纯扫盘扫到的一条"不该有的服务"。还没问 systemd、没查账号。
//
// 为什么分两层：告警扫描（定时 + 首页）只需要知道"有几条"，它跑得勤，
// 不能每条都去 systemctl show 一次、id 一次；页面要细节时才补状态。
type orphanAppRef struct {
	Name     string
	Unit     string
	Link     string
	Dangling bool
	InLedger bool
}

// scanOrphanAppRefs 只读目录，不问 systemd、不查账号。调用方要持着 storeMu 备好 scope。
//
// 两支都要扫：
//   - 目录里的单元文件本体（删应用没卸干净、搬机器搬过来的）
//   - *.wants / *.requires 里的开机自启软链（`systemctl enable` 建的就是它）。
//     单元文件被手工删掉、disable 又没跑成的时候，软链会留在那儿——开机时 systemd
//     按它去加载、找不到文件就报一条失败，页面上什么也看不见。
func scanOrphanAppRefs(scope appOrphanScope) []orphanAppRef {
	dir := appSvcUnitDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := []orphanAppRef{}
	seen := map[string]bool{}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, appSvcPrefix) || !strings.HasSuffix(n, appSvcSuffix) {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(n, appSvcPrefix), appSvcSuffix)
		if name == "" || scope.svc[name] {
			continue
		}
		seen[name] = true
		out = append(out, orphanAppRef{Name: name, Unit: n, InLedger: scope.all[name]})
	}
	out = append(out, scanAppSvcLooseLinks(dir, scope, seen)...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// scanAppSvcLooseLinks 找"单元文件已经不在、开机自启的软链还在"的那些。
// seen 是本层已经列过的名字：本体在的走上面那条路（disable 会顺手删软链），这里不重复。
func scanAppSvcLooseLinks(dir string, scope appOrphanScope, seen map[string]bool) []orphanAppRef {
	var out []orphanAppRef
	dirs, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dn := d.Name()
		if !strings.HasSuffix(dn, ".wants") && !strings.HasSuffix(dn, ".requires") {
			continue
		}
		wd := filepath.Join(dir, dn)
		links, lerr := os.ReadDir(wd)
		if lerr != nil {
			continue
		}
		for _, le := range links {
			n := le.Name()
			if !strings.HasPrefix(n, appSvcPrefix) || !strings.HasSuffix(n, appSvcSuffix) {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(n, appSvcPrefix), appSvcSuffix)
			if name == "" || scope.svc[name] || seen[name] {
				continue
			}
			// 本体还在的话上面已经列了，这里别再报一遍
			if _, serr := os.Stat(appSvcUnitPathFn(name)); serr == nil {
				continue
			}
			seen[name] = true
			out = append(out, orphanAppRef{
				Name: name, Unit: n, Link: filepath.Join(wd, n),
				Dangling: true, InLedger: scope.all[name],
			})
		}
	}
	return out
}

// findOrphanAppSvcs 在扫盘结果上补状态（问 systemd、查账号），给页面用。
func findOrphanAppSvcs(scope appOrphanScope) []orphanAppSvc {
	refs := scanOrphanAppRefs(scope)
	out := make([]orphanAppSvc, 0, len(refs))
	for _, ref := range refs {
		it := orphanAppSvc{
			Name: ref.Name, Unit: ref.Unit, Link: ref.Link, Dangling: ref.Dangling,
			InLedger: ref.InLedger, User: appSvcUserName(ref.Name),
			// 单元文件不在、或这台机器没跑 systemd：状态都问不到，就写 unknown。
			// 不能顺手写成"没在跑"——那是在编。
			Active: "unknown",
		}
		if !ref.Dangling {
			st := appSvcReadState(ref.Name)
			if st.Active != "" {
				it.Active = st.Active
			}
			it.Running = st.Sub == "running"
			it.Enabled = st.Enabled
		}
		it.UserExists = appSvcUserExists(ref.Name)
		out = append(out, it)
	}
	return out
}

// appSvcPurgeOrphan 收掉一个不该有的服务：停、取消自启、删单元、reload、删专用账号。
//
// 和 appSvcUninstall 的区别只在没 systemd 的那条路：uninstall 看到没有 systemd 就直接返回成功，
// 单元文件留在盘上——那这里的"清掉了"就成了假话。没有 systemd 时单元不会生效，
// 所以此时只删文件 + 账号，照样算清干净。
func appSvcPurgeOrphan(name string) error {
	if appSvcSystemdReady() {
		return appSvcUninstall(name)
	}
	if err := os.Remove(appSvcUnitPathFn(name)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("单元文件没删掉")
	}
	appSvcRemoveUser(name)
	return nil
}

// appSvcDropDangling 单元文件已经不在了，只剩开机自启的那条软链。
// stop / disable 对不存在的单元没意义（disable 反而会报错说单元不存在），
// 所以只删软链、让 systemd 重新读一遍、把专用账号收走。
func appSvcDropDangling(name, link string) error {
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("开机自启的链接没删掉")
	}
	if appSvcSystemdReady() {
		_, _, _ = appSvcSystemctl("daemon-reload")
		// 单元没加载过，reset-failed 多半什么也不做；留着是因为它万一在失败列表里挂着，
		// 不清就会一直在 `systemctl --failed` 上闪。
		_, _, _ = appSvcSystemctl("reset-failed", appSvcUnitName(name))
	}
	appSvcRemoveUser(name)
	return nil
}

// apiAppOrphans 列出不归面板管的应用服务（只读）。
func apiAppOrphans(w http.ResponseWriter, r *http.Request) {
	// 这条路径不在全局锁里（见 pathSelfLocked）：每个单元都要问一次 systemd、查一次账号，
	// 单元多的时候要几秒。占着锁就是"打开应用页、全站跟着排队"。
	storeMu.RLock()
	scope := orphanAppScope()
	storeMu.RUnlock()
	items := findOrphanAppSvcs(scope)
	okJSON(w, map[string]any{"items": items, "dir": appSvcUnitDir()}, "")
}

// apiAppOrphansPurge 清掉它们。
func apiAppOrphansPurge(w http.ResponseWriter, r *http.Request) {
	storeMu.RLock()
	scope := orphanAppScope()
	storeMu.RUnlock()
	items := findOrphanAppSvcs(scope)
	if len(items) == 0 {
		okJSON(w, nil, "没有要清的，机器上每个服务台账都认")
		return
	}
	removed := 0
	var kept []string
	for _, it := range items {
		// 清之前再确认一次台账：上面那几秒里可能刚好有人把这条应用改回"让面板管着"。
		storeMu.RLock()
		nowWanted := orphanAppScope().svc[it.Name]
		storeMu.RUnlock()
		if nowWanted {
			continue
		}
		var err error
		if it.Dangling {
			// 单元文件已经不在，只剩开机自启的软链：停也没得停，只删链接
			err = appSvcDropDangling(it.Name, it.Link)
		} else {
			err = appSvcPurgeOrphan(it.Name)
		}
		if err != nil {
			kept = append(kept, it.Name+"（"+err.Error()+"）")
			continue
		}
		removed++
	}
	if removed > 0 {
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "清理不归面板管的应用服务", itoa(removed)+" 个")
		db.save()
		storeMu.Unlock()
	}
	if len(kept) > 0 {
		// 清不掉就如实说：进程卡着停不掉、单元文件被锁住都会这样，别让人以为清完了。
		failJSON(w, fmt.Sprintf("清掉了 %d 个，还有 %d 个没清干净（%s），过一会儿再点一次",
			removed, len(kept), strings.Join(kept, "、")), 1)
		return
	}
	okJSON(w, map[string]any{"removed": removed},
		"清掉 "+itoa(removed)+" 个。程序文件没动，还在各自目录里；想接着用就重新建一条应用")
}
