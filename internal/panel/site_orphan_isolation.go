package panel

// 站点隔离留下、台账已经不认的三样东西：独立运行的池文件、专用账号、私有目录。
//
// 一条站开了「独立运行身份」时，面板在系统里留三样：
//   1. `/etc/php-fpm.d/sanyi-<站名>.conf`（有的装法在 `/etc/php/<版本>/fpm/pool.d`）
//   2. 专用系统账号 `sw_<站名>`，不能登录、没有家目录
//   3. `/var/lib/sanyi-sites-tmp/<站名>`、`/var/lib/sanyi-sites-log/<站名>` 两个私有目录
//
// 删站、关掉隔离时面板会一起收（sisoUninstall），但收不干净的情形有：池文件被占着删不掉、
// 从旧机器整目录搬过 /etc/php-fpm.d、手工改过 store.json、建站走到一半失败。
//
// 后果比"占点地方"重：**池文件留着，php-fpm 就会按它起进程**——它是一个真在跑的池，
// 按 pm.max_children 份预留，站都没了还在吃内存；账号留着是个多余的身份；
// 目录留着是没人认也进不去的空壳。所以：列出来、点一下清掉，网站文件一个字不动。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// orphanIso 一样没主的东西。Name 是"站名变成系统名之后"的那个键
// （点换成下划线、截到 29 位），跟池名 sanyi-<键>、账号 sw_<键>、目录名同名。
type orphanIso struct {
	Kind string `json:"kind"` // pool / user / tmpdir / logdir
	Name string `json:"name"`
	Path string `json:"path,omitempty"`
	Ver  string `json:"ver,omitempty"` // 池属于哪个 PHP 版本，认不出为空（RHEL 系就是这样）
}

// sisoSockRe 站点配置里指到隔离池 socket 的那句（fastcgi_pass unix:/run/php-fpm/sanyi/sanyi-<键>.sock）。
var sisoSockRe = regexp.MustCompile(`sanyi-([a-z0-9_-]+)\.sock`)

// etcPasswdPath 查系统账号读这个文件。用读文件而不是 `getent`/`id`：一次读全，
// 比每个账号 fork 一次进程便宜得多（列表要扫一遍，不是查一个）。
var etcPasswdPath = "/etc/passwd"

// sisoSharedKey 共享身份账号对应的那个键。它不是"某个站"，一个站都不该认领它，
// 但也绝不能当孤儿删掉——机器上所有没隔离的 PHP 站都跑在它名下。
func sisoSharedKey() string { return strings.TrimPrefix(sisoSharedUser, sisoUserPrefix) }

// sisoKnownKeys 台账里所有站点的键。调用方要持着 storeMu。
//
// 用"所有站"，不用"所有隔离站"：站还开着隔离，它那套池账号当然有人用；
// 站关掉了隔离，面板在关的那一步会去卸载，卸载失败就留下了——这种也算"有人认领"，
// 因为站本身还在，清不清该由站点自己那个开关说了算，不该从这儿偷偷删。
// 结论：只有**台账里压根没有这个站**才动手，宁可少报，也不能把在用的身份删掉。
func sisoKnownKeys() map[string]bool {
	known := map[string]bool{}
	for _, s := range db.Sites {
		known[sisoKey(s.Name)] = true
	}
	return known
}

// scanSwUsers 读 /etc/passwd，挑出 sw_ 开头的账号名。读不了就返回空（当作没有，不报错——
// 列表页不该因为一个统计项把整页拖红）。
func scanSwUsers() []string {
	b, err := os.ReadFile(etcPasswdPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, ln := range strings.Split(string(b), "\n") {
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		name, _, ok := strings.Cut(ln, ":")
		if !ok || !strings.HasPrefix(name, sisoUserPrefix) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// sisoPoolInUse 机器上还有没有站点配置连着 `sanyi-<键>.sock`。
//
// 这是防"台账丢了、站还在跑"的那道保险：台账是单个 json，被手工改坏、从旧机器搬过来
// 只搬了一半、恢复备份只恢复了库，都可能出现"台账里没有这个站，但它的配置还在跑"。
// 那种情况下一刀切下去就是整站 502，报错只说上游不可用，谁都看不出是清理干的。
// 所以：只要还有配置指着这个池的 socket，就当它有人用，不报、更不删。
// 两处都要看：面板自己的配置副本（DataDir/nginx）、系统 nginx 真正加载的那份。
// 只看一处会漏——副本丢了但系统里还在跑，或者反过来。
func sisoPoolInUse() map[string]bool {
	inUse := map[string]bool{}
	for _, dir := range []string{nginxConfDir(), systemNginxConfDir} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 -- 文件名取自 os.ReadDir 的真实目录项
			if err != nil {
				continue
			}
			for _, m := range sisoSockRe.FindAllStringSubmatch(string(b), -1) {
				inUse[m[1]] = true
			}
		}
	}
	return inUse
}

// findOrphanIsolation 扫池目录、系统账号、两个私有目录，挑出台账不认的那些。
// 纯扫盘 + 读 /etc/passwd，不问 systemd，所以可以在锁外慢慢走。
func findOrphanIsolation(known map[string]bool) []orphanIso {
	var out []orphanIso
	shared := sisoSharedKey()
	inUse := sisoPoolInUse()
	skip := func(key string) bool {
		return key == "" || key == shared || known[key] || inUse[key]
	}
	// 1. 池文件：所有装法的池目录都扫一遍（有的机器 RHEL 系 + Remi 多版本并存）
	for _, base := range sisoPoolBases() {
		ents, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasPrefix(n, sisoPoolPrefix) || !strings.HasSuffix(n, ".conf") {
				continue
			}
			key := strings.TrimSuffix(strings.TrimPrefix(n, sisoPoolPrefix), ".conf")
			if skip(key) {
				continue
			}
			p := filepath.Join(base, n)
			out = append(out, orphanIso{Kind: "pool", Name: key, Path: p, Ver: phpVerFromPoolPath(p)})
		}
	}
	// 2. 专用账号
	seenUser := map[string]bool{}
	for _, u := range scanSwUsers() {
		key := strings.TrimPrefix(u, sisoUserPrefix)
		if skip(key) || seenUser[key] {
			continue
		}
		seenUser[key] = true
		out = append(out, orphanIso{Kind: "user", Name: key})
	}
	// 3. 私有临时目录、日志目录
	for _, d := range []struct{ kind, dir string }{
		{"tmpdir", sisoTmpRoot},
		{"logdir", sisoLogRoot},
	} {
		ents, err := os.ReadDir(d.dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			key := e.Name()
			if skip(key) {
				continue
			}
			out = append(out, orphanIso{Kind: d.kind, Name: key, Path: filepath.Join(d.dir, key)})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// 上次清理时"池文件删了、php-fpm 没重新加载"的那些版本，记一行字下来。
//
// 不记的话就有个死结：文件已经删了，页面下次扫也扫不到它，用户再点清理时
// 没有池可删 → 不会触发 reload → 那份池一直在 php-fpm 内存里跑到下次重启。
// 用户看到的是"内存一直下不来"，页面上却写着"已清理"。
var sisoPendingPath = func() string { return filepath.Join(DataDir, "siso-reload-pending") }

// 记号文件是"读—重载—写回"，不是原子操作：两个标签页同时打开、或者启动补做撞上
// 用户点清理，两边各读一次、各写一次，后写的会把先写的覆盖掉——该留的记号被抹掉，
// 那份池就又跑到下次重启。一把互斥锁，这两个入口本来就很闲，等着不亏。
var sisoPendingMu sync.Mutex

// sisoPendingEmpty 空版本（RHEL 系统包那种不分版本的 php-fpm）在文件里写成 "-"，
// 用空格分隔读回来时空白会被吃掉，得有个占位符。
const sisoPendingEmpty = "-"

func sisoPendingLoad() map[string]bool {
	m := map[string]bool{}
	b, err := os.ReadFile(sisoPendingPath())
	if err != nil {
		return m
	}
	for _, v := range strings.Fields(string(b)) {
		if v == sisoPendingEmpty {
			v = ""
		}
		m[v] = true
	}
	return m
}

func sisoPendingSave(m map[string]bool) {
	if len(m) == 0 {
		_ = os.Remove(sisoPendingPath())
		return
	}
	var vs []string
	for v := range m {
		if v == "" {
			vs = append(vs, sisoPendingEmpty)
			continue
		}
		vs = append(vs, v)
	}
	sort.Strings(vs)
	_ = os.WriteFile(sisoPendingPath(), []byte(strings.Join(vs, " ")+"\n"), 0o600)
}

// sisoReloadPending 把上次没 reload 成的补一次。启动时、打开网站页时各给一次机会，
// 这样用户什么都不用做，下次进来就是对的。
func sisoReloadPending() int {
	sisoPendingMu.Lock()
	defer sisoPendingMu.Unlock()
	pending := sisoPendingLoad()
	if len(pending) == 0 {
		return 0
	}
	failed := map[string]bool{}
	ok := 0
	for ver := range pending {
		if err := sisoReload(ver); err != nil {
			failed[ver] = true
			continue
		}
		ok++
	}
	sisoPendingSave(failed)
	return ok
}

// purgeOrphanIsolation 清掉扫出来的这些。顺序是刻意的：
// 先删池并让 php-fpm 重新加载（池没了那份 worker 才会真的退），再删目录，最后删账号。
// 反过来先删账号，池还在跑、进程属主还挂着那个 uid，userdel 会说"正在使用"。
func purgeOrphanIsolation(items []orphanIso) (removed int, kept []string) {
	// 整段跟「补做 reload」互斥：两边都会读记号、写记号，交叉起来会互相覆盖。
	sisoPendingMu.Lock()
	defer sisoPendingMu.Unlock()
	// 上次没 reload 成的版本先记进来：这次一起补，成功了就从记号里划掉。
	vers := sisoPendingLoad()
	users := []string{}
	for _, it := range items {
		switch it.Kind {
		case "pool":
			if err := os.Remove(it.Path); err != nil && !os.IsNotExist(err) {
				kept = append(kept, "池 "+filepath.Base(it.Path))
				continue
			}
			vers[it.Ver] = true
			removed++
		case "tmpdir", "logdir":
			if err := os.RemoveAll(it.Path); err != nil {
				kept = append(kept, filepath.Base(it.Path))
				continue
			}
			removed++
		case "user":
			users = append(users, it.Name)
		}
	}
	// 池删完之后每个受影响版本 reload 一次（不是每删一个 reload 一次）。
	// 没 reload 成的记下来，下次（或启动时）补——否则池文件都没了，再点清理也不会触发 reload。
	failed := map[string]bool{}
	for ver := range vers {
		if err := sisoReload(ver); err != nil {
			kept = append(kept, "php-fpm 没重新加载："+err.Error())
			failed[ver] = true
		}
	}
	sisoPendingSave(failed)
	for _, key := range users {
		if out, code, err := appSvcRun("userdel", sisoUserName(key)); err != nil || code != 0 {
			kept = append(kept, "账号 "+sisoUserName(key)+"（"+firstLine(out)+"）")
			continue
		}
		removed++
	}
	return removed, kept
}

// apiSiteOrphanIsolation 列出站点隔离留下的没主东西（只读）。
func apiSiteOrphanIsolation(w http.ResponseWriter, r *http.Request) {
	// 不在全局锁里（见 pathSelfLocked）：要扫几个池目录、读一遍 /etc/passwd，
	// 占着锁就是"打开网站页、全站写请求跟着排队"。
	// 上次有池删了却没 reload 成的，趁打开页面这一下补一次：
	// 平时这里是零成本（没记号就直接返回），有事的时候用户什么都不用做就好了。
	sisoReloadPending()
	storeMu.RLock()
	known := sisoKnownKeys()
	storeMu.RUnlock()
	items := findOrphanIsolation(known)
	okJSON(w, map[string]any{"items": items}, "")
}

// apiSiteOrphanIsolationPurge 清掉它们。
func apiSiteOrphanIsolationPurge(w http.ResponseWriter, r *http.Request) {
	storeMu.RLock()
	known := sisoKnownKeys()
	storeMu.RUnlock()
	items := findOrphanIsolation(known)
	if len(items) == 0 {
		okJSON(w, nil, "没有要清的，隔离相关的每一样台账都认")
		return
	}
	// 清之前再确认一次台账：上面扫盘那几秒里可能刚好有人建了同名站。
	storeMu.RLock()
	nowKnown := sisoKnownKeys()
	storeMu.RUnlock()
	fresh := items[:0]
	for _, it := range items {
		if nowKnown[it.Name] {
			continue
		}
		fresh = append(fresh, it)
	}
	removed, kept := purgeOrphanIsolation(fresh)
	if removed > 0 {
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "清理站点隔离的残留", itoa(removed)+" 样")
		db.save()
		storeMu.Unlock()
	}
	if len(kept) > 0 {
		failJSON(w, fmt.Sprintf("清掉了 %d 样，还有 %d 样没清干净（%s），过一会儿再点一次",
			removed, len(kept), strings.Join(kept, "、")), 1)
		return
	}
	okJSON(w, map[string]any{"removed": removed},
		"清掉 "+itoa(removed)+" 样。网站文件一个没动，还在各自目录里")
}
