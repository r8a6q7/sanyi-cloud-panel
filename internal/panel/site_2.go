package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ===== 原 site_orphan_isolation.go =====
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

// ===== 原 site_adv.go =====
var (
	// 一个响应头的名字：只认字母、数字、连字符，长度 1~64。
	reHeaderName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// 防盗链管的文件：站上的图片、音视频。别人网站直接引用这些地址会被挡。
const leechExt = `jpe?g|png|gif|webp|bmp|svg|ico|mp4|webm|mp3|m4a|wav|flac`

// 限速管的文件：压缩包、安装包、镜像这类"一个大文件能跑很久"的东西。
// 图片不在里面——给图片限速等于让页面加载变慢，不是用户想要的效果。
const downloadExt = `zip|rar|7z|tar|gz|bz2|xz|apk|exe|msi|iso|dmg|pkg`

// siteAdvConf 把站点进阶设置变成 nginx 片段。
//
// head 放在 server 块里（自定义响应头），loc 是一到两段 location（防盗链、限速）。
// 三项都没设时两者都是空字符串，调用方按原样拼装，生成的配置与以前完全一致。
func siteAdvConf(adv SiteAdv, domain string) (head, loc string, err error) {
	antiLeech := adv.AntiLeech != 0
	rateKB := adv.RateKB
	headers := strings.TrimSpace(adv.Headers)
	if !antiLeech && rateKB == 0 && headers == "" && strings.TrimSpace(adv.Rewrite) == "" {
		return "", "", nil
	}
	if adv.AntiLeech != 0 && adv.AntiLeech != 1 {
		return "", "", fmt.Errorf("防盗链只有开和关两个值")
	}

	// ---- 自定义响应头 ----
	var hb strings.Builder
	if headers != "" {
		n := 0
		for _, line := range strings.Split(headers, "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if line == "" {
				continue
			}
			n++
			if n > 20 {
				return "", "", fmt.Errorf("响应头最多 20 条")
			}
			name, val, ok := strings.Cut(line, ":")
			if !ok {
				return "", "", fmt.Errorf("响应头「%s」少了冒号，写法是「名字: 值」", line)
			}
			name = strings.TrimSpace(name)
			val = strings.TrimSpace(val)
			if !reHeaderName.MatchString(name) {
				return "", "", fmt.Errorf("响应头名字「%s」不对，只能用字母、数字和连字符", name)
			}
			if val == "" {
				return "", "", fmt.Errorf("响应头「%s」只有名字没有值", name)
			}
			if len([]rune(val)) > 256 {
				return "", "", fmt.Errorf("响应头「%s」的值太长了，最多 256 个字", name)
			}
			// 引号、分号、花括号会把这一行提前截断或把配置结构弄坏，
			// 剩下的半行就成了谁也看不懂的 nginx 报错。
			if strings.ContainsAny(val, "\";{}") || strings.ContainsAny(val, "\n\r") {
				return "", "", fmt.Errorf("响应头「%s」的值里不能有引号、分号、花括号", name)
			}
			hb.WriteString("    add_header " + name + " \"" + val + "\" always;\n")
		}
	}
	head = hb.String()

	// ---- 自定义伪静态规则 ----
	//
	// 为什么是"自己写"而不是"选模板"：PHP 站的配置本来就是
	// try_files $uri $uri/ /index.php?$args，WordPress、Laravel、现行 ThinkPHP
	// 靠这一条内页就能打开；摆一排"伪静态模板"挑着点，点完页面不会有任何变化，
	// 是典型的空转按钮。真需要动的是老链接改版（把 /a/123.html 指到 /a.php?id=123）、
	// 整站换域名 301 这类，一两条 rewrite 就说清了。
	//
	// 只认 rewrite 和 return：if、location、proxy_pass 这些会把配置结构改坏，
	// 写错不是"这个站打不开"，而是整台机器 nginx -t 失败、所有站一起起不来。
	if strings.TrimSpace(adv.Rewrite) != "" {
		rw, rerr := siteAdvRewrite(adv.Rewrite)
		if rerr != nil {
			return "", "", rerr
		}
		head += rw
	}

	// ---- 防盗链 ----
	var lb strings.Builder
	if antiLeech {
		if strings.TrimSpace(domain) == "" {
			return "", "", fmt.Errorf("这个站还没绑域名，防盗链会把你自己也挡住（用 IP 打开时 referer 是 IP，认不出来）。先绑上域名再开")
		}
		allow := ""
		seen := map[string]bool{}
		cnt := 0
		for _, raw := range strings.FieldsFunc(adv.LeechAllow, func(r rune) bool {
			return r == ',' || r == '，' || r == ' ' || r == '\n' || r == '\t'
		}) {
			d := strings.ToLower(strings.TrimSpace(raw))
			if d == "" || seen[d] {
				continue
			}
			if !validDomain(d) {
				return "", "", fmt.Errorf("额外允许的域名「%s」看着不对，只填域名本身", raw)
			}
			seen[d] = true
			cnt++
			if cnt > 10 {
				return "", "", fmt.Errorf("额外允许的域名最多 10 个")
			}
			if d == strings.ToLower(strings.TrimSpace(domain)) {
				continue // 本站域名已经在 server_names 里，不必再写一遍
			}
			allow += " " + d
			// 主域名允许，它的 www 也一起允许，不然访客从 www 打开时图片全裂。
			if !strings.HasPrefix(d, "www.") {
				allow += " www." + d
			}
		}
		lb.WriteString("    # 防盗链：只许本站页面引用图片和音视频\n")
		lb.WriteString("    location ~* \\.(" + leechExt + ")$ {\n")
		lb.WriteString("        valid_referers none blocked server_names" + allow + ";\n")
		lb.WriteString("        if ($invalid_referer) {\n")
		lb.WriteString("            return 403;\n")
		lb.WriteString("        }\n")
		lb.WriteString("    }\n")
	}

	// ---- 下载限速 ----
	if rateKB != 0 {
		if rateKB < 16 || rateKB > 102400 {
			return "", "", fmt.Errorf("限速只能在 16 KB/s 到 100 MB/s 之间，或者选不限")
		}
		lb.WriteString("    # 下载限速：压缩包、安装包这类大文件\n")
		lb.WriteString("    location ~* \\.(" + downloadExt + ")$ {\n")
		lb.WriteString("        limit_rate " + itoa(rateKB) + "k;\n")
		lb.WriteString("    }\n")
	}
	loc = lb.String()
	return head, loc, nil
}

// 自定义伪静态规则的边界。行数和长度卡死，是为了让"配置有多大"这件事始终有上限：
// 这个框的内容会被塞进每个 server 块，写一篇小作文进来，reload 一次就够呛。
const (
	maxAdvRuleLines = 20
	maxAdvRuleBytes = 512
)

var rewriteFlags = map[string]bool{
	"last": true, "break": true, "redirect": true, "permanent": true,
}

// return 的状态码只认三位数。
var reRewriteStatus = regexp.MustCompile(`^[2-5][0-9][0-9]$`)

// siteAdvRewrite 把用户自己写的伪静态规则变成 server 块里的几行。
//
// 一行一条，必须以分号结尾。花括号、引号、井号一律不收：它们能把 server 块
// 的结构改坏，坏掉之后不是"这个站打不开"，而是整台机器 nginx -t 失败、
// 所有站一起起不来——这跟"只在生成配置这一层校验"是同一条理由。
func siteAdvRewrite(s string) (string, error) {
	var b strings.Builder
	b.WriteString("    # 自定义伪静态规则（自己填的）\n")
	n := 0
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		n++
		if n > maxAdvRuleLines {
			return "", fmt.Errorf("伪静态规则最多 %d 行", maxAdvRuleLines)
		}
		if len(line) > maxAdvRuleBytes {
			return "", fmt.Errorf("第 %d 行太长了，一行最多 %d 个字符", n, maxAdvRuleBytes)
		}
		if strings.ContainsAny(line, "{}") {
			return "", fmt.Errorf("第 %d 行带花括号。花括号等于自己另开一块，会把整台机器的配置弄坏，这里不收；规则本来带 if 或 location 块的，这个框放不下", n)
		}
		if strings.ContainsAny(line, "\"'#`") {
			return "", fmt.Errorf("第 %d 行带引号、井号或反引号，这里不收", n)
		}
		if !strings.HasSuffix(line, ";") {
			return "", fmt.Errorf("第 %d 行结尾少了分号", n)
		}
		body := strings.TrimSpace(strings.TrimSuffix(line, ";"))
		f := strings.Fields(body)
		if len(f) == 0 {
			return "", fmt.Errorf("第 %d 行是空的", n)
		}
		switch f[0] {
		case "rewrite":
			if len(f) < 3 {
				return "", fmt.Errorf("第 %d 行的 rewrite 不完整，写法是「rewrite 旧地址 新地址 permanent;」", n)
			}
			// 四段以上，最后一段必须是允许的标志。
			if len(f) >= 4 && !rewriteFlags[f[len(f)-1]] {
				return "", fmt.Errorf("第 %d 行的 rewrite 结尾「%s」不对，只能是 last、break、redirect、permanent", n, f[len(f)-1])
			}
			// 只写了「rewrite 旧 新」，没带标志：nginx 会一路重写到报
			// 「rewrite or internal redirection cycle」，页面直接 500。
			// 这里替用户补一个 last——补的是默认该有的行为，不是改他写的规则。
			if len(f) == 3 {
				body += " last"
			}
		case "return":
			if len(f) < 2 || !reRewriteStatus.MatchString(f[1]) {
				return "", fmt.Errorf("第 %d 行的 return 要写三位状态码，比如「return 301 https://新域名$request_uri;」", n)
			}
		default:
			return "", fmt.Errorf("第 %d 行以「%s」开头，这个框只认 rewrite 和 return 两种写法", n, f[0])
		}
		b.WriteString("    " + body + ";\n")
	}
	return b.String(), nil
}

// siteAdvSummary 把人能看懂的一句"这个站设了什么"给页面用。
// 全默认返回空串，页面上就不显示那一行。
func siteAdvSummary(adv SiteAdv) string {
	var parts []string
	if adv.AntiLeech == 1 {
		s := "防盗链开着"
		if strings.TrimSpace(adv.LeechAllow) != "" {
			s += "（另外允许 " + adv.LeechAllow + "）"
		}
		parts = append(parts, s)
	}
	if adv.RateKB > 0 {
		if adv.RateKB >= 1024 {
			parts = append(parts, fmt.Sprintf("大文件限速 %g MB/s", float64(adv.RateKB)/1024))
		} else {
			parts = append(parts, "大文件限速 "+itoa(adv.RateKB)+" KB/s")
		}
	}
	if n := countHeaderLines(adv.Headers); n > 0 {
		parts = append(parts, "自定义响应头 "+itoa(n)+" 条")
	}
	if n := countHeaderLines(adv.Rewrite); n > 0 {
		parts = append(parts, "伪静态规则 "+itoa(n)+" 条")
	}
	// 自动备份：列表上一眼能看出哪些站有兜底、哪些上次没成。
	// 具体原因（磁盘满、打包失败）放在编辑弹窗里，列表这行只给结论。
	if adv.AutoBackup == 1 {
		switch {
		case adv.AutoBackupLastErr != "":
			parts = append(parts, "自动备份上次没成")
		case adv.AutoBackupLastOK != "":
			parts = append(parts, "自动备份开着")
		default:
			parts = append(parts, "自动备份开着（还没跑过）")
		}
	}
	return strings.Join(parts, "，")
}

// countHeaderLines 数一下自定义响应头有几条（空行不算）。
func countHeaderLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// ===== 原 site_cert_state.go =====
var (
	reSSLListen = regexp.MustCompile(`(?m)^\s*listen\s+[^;\n]*\b443\b`)
	reSSLCert   = regexp.MustCompile(`(?m)^\s*ssl_certificate\s+([^;]+);`)
	reConfRoot  = regexp.MustCompile(`(?m)^\s*root\s+([^;]+);`)
)

// confCertPath 站点配置里写的证书文件路径（去掉引号）。没有就返回空。
func confCertPath(name string) (certPath string, has443 bool) {
	for _, p := range []string{
		systemNginxConf(name),                       // 面板发布的正式位置
		filepath.Join(nginxConfDir(), name+".conf"), // 面板数据目录里的原件
	} {
		b, err := os.ReadFile(p) // #nosec G304 -- 路径由受校验的站点名拼出
		if err != nil {
			continue
		}
		s := string(b)
		if !reSSLListen.MatchString(s) {
			continue
		}
		has443 = true
		if m := reSSLCert.FindStringSubmatch(s); len(m) == 2 {
			certPath = strings.Trim(strings.TrimSpace(m[1]), `"'`)
			if certPath != "" {
				return certPath, true
			}
		}
	}
	return "", has443
}

// ---- nginx -T 视角：配置写在哪儿都能认出来 ----
//
// 面板自己建的站，配置一定在 sanyi-<名字>.conf 里，上面那个函数就够了。
// 但从旧面板搬来的、别人手工加上 https 的站，配置可能叫别的名字、放在别的目录——
// 这时候只认文件名就会说"没加锁"，可浏览器明明有小锁。
// 所以再加一层：把 nginx 当前生效的完整配置读出来，按 server 块切，
// 谁的 server_name 对上这个站，它有没有 443、用的是哪张证书，一目了然。
// 结果缓存 60 秒：列表页一刷新就跑一次 nginx -T 太重，一分钟内复用。

type tlsBlock struct {
	file   string
	names  []string
	root   string
	has443 bool
	cert   string
}

var (
	tlsCacheMu   sync.Mutex
	tlsCacheAt   time.Time
	tlsCacheData []tlsBlock
)

func nginxTLSBlocks() []tlsBlock {
	tlsCacheMu.Lock()
	defer tlsCacheMu.Unlock()
	if !tlsCacheAt.IsZero() && time.Since(tlsCacheAt) < 60*time.Second {
		return tlsCacheData
	}
	out, code, err := runRoot("nginx", []string{"-T"}, nginxOpTimeout)
	if err != nil || code != 0 {
		// 读不到就返回空，调用方会回落到按文件名查，不会因此误报"没锁"
		return tlsCacheData
	}
	blocks := parseNginxTLSBlocks(out)
	tlsCacheData, tlsCacheAt = blocks, time.Now()
	return blocks
}

// parseNginxTLSBlocks 把 nginx -T 的输出切成 server 块。
// 只关心三件事：这个块从哪个文件来、它管哪些名字、它有没有开 443 用什么证书。
func parseNginxTLSBlocks(out string) []tlsBlock {
	var res []tlsBlock
	file := ""
	var cur *tlsBlock
	depth := 0
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# configuration file ") {
			p := strings.TrimSuffix(strings.TrimPrefix(t, "# configuration file "), ":")
			file = filepath.Base(p)
			continue
		}
		if t == "server {" || strings.HasPrefix(t, "server{") {
			cur = &tlsBlock{file: file}
			depth = 0
		}
		if cur == nil {
			continue
		}
		depth += strings.Count(t, "{") - strings.Count(t, "}")
		if m := btServerNameRe.FindStringSubmatch(t); len(m) >= 2 {
			cur.names = append(cur.names, strings.Fields(m[1])...)
		}
		if reSSLListen.MatchString(t) {
			cur.has443 = true
		}
		if m := reSSLCert.FindStringSubmatch(t); len(m) == 2 {
			cur.cert = strings.Trim(strings.TrimSpace(m[1]), `"'`)
		}
		if m := reConfRoot.FindStringSubmatch(t); len(m) == 2 {
			cur.root = strings.TrimSuffix(strings.Trim(strings.TrimSpace(m[1]), `"'`), "/")
		}
		if depth <= 0 && strings.Contains(t, "}") {
			res = append(res, *cur)
			cur = nil
		}
	}
	return res
}

// tlsForSite 在 nginx 当前配置里找这个站的 server 块。
// 三种认法，从准到松：面板自己的文件名 → 网站根目录对得上 → 台账域名对得上。
// 加"根目录"这一条是因为：没绑域名的站，配置里就是 server_name _，
// 光看名字永远对不上；可它的 root 一定是自己那个目录，一比对就出来了。
func tlsForSite(name, domain, rootPath string) (tlsBlock, bool) {
	want := strings.ToLower(strings.TrimSpace(domain))
	if ascii, err := domainToASCII(want); err == nil && ascii != "" {
		want = strings.ToLower(ascii)
	}
	own := systemNginxPrefix + name + ".conf"
	blocks := nginxTLSBlocks()
	root := strings.TrimSuffix(strings.TrimSpace(rootPath), "/")
	var byDomain, byRoot *tlsBlock
	for i := range blocks {
		b := blocks[i]
		if b.file == own && b.has443 {
			return b, true
		}
		if byRoot == nil && b.has443 && root != "" && b.root == root {
			bb := b
			byRoot = &bb
		}
		if want == "" || byDomain != nil {
			continue
		}
		for _, n := range b.names {
			if strings.EqualFold(strings.TrimSpace(n), want) {
				bb := b
				byDomain = &bb
				break
			}
		}
	}
	if byDomain != nil {
		return *byDomain, true
	}
	if byRoot != nil {
		return *byRoot, true
	}
	return tlsBlock{}, false
}

// siteCertState 网站列表这一格的最终答案。site 传进来是为了拿到名字和台账域名。
func siteCertState(site *Site) (state, text string) {
	if site == nil {
		return "none", "没加锁"
	}
	certPath, has443 := confCertPath(site.Name)
	if !has443 {
		// 面板自己的配置里没开 https。可能这个站的配置压根不在面板手里
		// （旧面板搬来的、别人手工配的），再去 nginx 当前生效的配置里找一遍。
		if b, found := tlsForSite(site.Name, site.Domain, site.RootPath); found && b.has443 {
			has443, certPath = true, b.cert
		}
	}
	if !has443 {
		// 真的没开 https：有域名就提示去申请，没域名就说没域名
		return siteCertBrief(site.Domain)
	}
	if certPath == "" {
		// 开了 443 却没写证书路径，nginx 起不来，这比"没加锁"严重
		return "broken", "配置缺证书"
	}
	if st, err := os.Stat(certPath); err != nil || st.IsDir() {
		// 证书文件没了：https 会直接挂，而且整机 nginx 重载都会失败
		return "broken", "证书文件丢了"
	}
	_, _, validTo, err := readCertMeta(certPath)
	if err != nil {
		// 文件在但不是能认的 PEM：至少说明"有锁"，别硬说到底哪天到期
		return "ok", "已装好"
	}
	t := certExpiryTime(validTo)
	if t.IsZero() {
		return "ok", "已装好"
	}
	now := time.Now()
	if now.After(t) {
		return "expired", "已过期"
	}
	days := int(t.Sub(now) / (24 * time.Hour))
	if days <= 14 {
		if days <= 0 {
			return "soon", "今天到期"
		}
		return "soon", "还剩 " + itoa(days) + " 天"
	}
	return "ok", "有效至 " + t.Format("01-02")
}

// ===== 原 site_isolate_all.go =====
var isolateAllJob = &bgJobState{}

// isolateAllRun 抽成变量：测试里换成假的，免得点一下真去 useradd、reload php-fpm。
var isolateAllRun = isolateAllRunReal

type isolateFail struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// isolateAllReport 交给页面逐站说清楚，不用"成功 N 个失败 M 个"糊过去。
type isolateAllReport struct {
	Total  int           `json:"total"`
	Done   []string      `json:"done"`
	Failed []isolateFail `json:"failed"`
}

// loosePHPSites 还有几个开着 PHP 的站没跑在自己的身份上（看台账，不看机器）。
//
// 只看 PHPEnabled：纯静态站没有 PHP 进程，本来就不需要独立身份。
// 不看 Status：停用的站目录还躺在盘上、属主还是 nginx，共用身份的站一样能读进去，
// 洞不因为"停用"就关上。
func loosePHPSites() []Site {
	storeMu.RLock()
	defer storeMu.RUnlock()
	var out []Site
	for _, s := range db.Sites {
		if s.PHPEnabled == 1 && strings.TrimSpace(s.PHPVersion) != "" && s.Isolated != 1 {
			out = append(out, s)
		}
	}
	return out
}

// apiSitesIsolateAll 一键把剩下的 PHP 站改成各自独立运行。
func apiSitesIsolateAll(w http.ResponseWriter, r *http.Request) {
	loose := loosePHPSites()
	if len(loose) == 0 {
		okJSON(w, map[string]any{"started": false, "reason": "开着 PHP 的站都已经独立运行了，没有要改的"}, "ok")
		return
	}
	if !startBGJob(isolateAllJob, "isolate-all", "改成独立运行",
		sessionOf(r).Username, "站点改独立运行", isolateAllRun) {
		stage := ""
		if sn := isolateAllJob.snapshot(); sn["running"] == true {
			stage = fmt.Sprint(sn["stage"])
		}
		msg := "面板正在忙别的长任务"
		if stage != "" {
			msg += "（" + stage + "）"
		}
		failJSON(w, msg+"，等它跑完再点", 1)
		return
	}
	okJSON(w, map[string]any{"started": true, "total": len(loose)}, "ok")
}

// apiSitesIsolateAllJob 页面轮询进度用。
func apiSitesIsolateAllJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, isolateAllJob.snapshot(), "ok")
}

// isolateAllRunReal 真干活：一站一站地建池、交属主、落账、重发配置。
func isolateAllRunReal(stage func(string)) error {
	loose := loosePHPSites()
	if len(loose) == 0 {
		return nil
	}

	// 从这一行到 defer 之间，建站/改站/删站/启停全部排队等着。慢，但这批活
	// 正在改站点目录的属主，让人插进来就是两个进程同时 chown 同一棵树。
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()

	rep := isolateAllReport{Total: len(loose)}
	for i, s := range loose {
		stage(fmt.Sprintf("正在把 %s 换成它自己的运行身份（%d/%d）", s.Name, i+1, len(loose)))
		root := siteDocRoot(s)
		if err := sisoInstall(s.Name, root, s.PHPVersion); err != nil {
			rep.Failed = append(rep.Failed, isolateFail{s.Name, firstLine(err.Error())})
			continue
		}
		if err := sisoOwnTree(root, s.Name); err != nil {
			// 属主没交过去，网站文件对它自己的身份来说是不可写的，症状是 403/白屏。
			// 不硬留着：撤回池和账号，让它回到原来那个"能跑但不隔离"的状态。
			_ = sisoDropPool(s.Name, s.PHPVersion, root)
			rep.Failed = append(rep.Failed, isolateFail{s.Name,
				"专用身份建好了，但网站文件交不过去：" + firstLine(err.Error())})
			continue
		}

		// 落账：先把台账里的 1 写上，再重发配置。顺序反了的话，配置里已经指新
		// socket、台账还写共用，界面会照着台账说"没隔离"，白跑一趟。
		storeMu.Lock()
		idx := -1
		for k := range db.Sites {
			if db.Sites[k].ID == s.ID {
				idx = k
				break
			}
		}
		var next Site
		if idx >= 0 {
			db.Sites[idx].Isolated = 1
			next = db.Sites[idx]
		}
		storeMu.Unlock()
		if idx < 0 {
			// 改的过程中这个站被删了（理论上不可能，siteCreateMu 拦着，但别赌）
			_ = sisoDropPool(s.Name, s.PHPVersion, root)
			rep.Failed = append(rep.Failed, isolateFail{s.Name, "改的过程中这个站没了，已经撤回"})
			continue
		}
		if err := publishSiteEditErr(next); err != nil {
			// socket 换了但配置发不出去：站会 502。台账改回去、池撤掉，保持原样。
			storeMu.Lock()
			db.Sites[idx].Isolated = 0
			db.save()
			storeMu.Unlock()
			_ = sisoDropPool(s.Name, s.PHPVersion, root)
			rep.Failed = append(rep.Failed, isolateFail{s.Name,
				"配置没能重新发出去：" + firstLine(err.Error())})
			continue
		}
		storeMu.Lock()
		db.save()
		storeMu.Unlock()
		rep.Done = append(rep.Done, s.Name)
	}

	isolateAllJob.setResult(rep)
	if n := len(rep.Failed); n > 0 {
		isolateAllJob.setFinal(fmt.Sprintf("%d 个站改好了，%d 个没改成",
			len(rep.Done), n))
		return nil
	}
	isolateAllJob.setFinal(fmt.Sprintf("%d 个站全改好了，现在每个开 PHP 的站都跑在自己的身份上",
		len(rep.Done)))
	return nil
}

// ===== 原 site_orphan_dirs.go =====
type orphanDir struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	SizeStr string `json:"size_str"`
	Entries int    `json:"entries"` // 里面有多少个文件/目录
	Big     bool   `json:"big,omitempty"`
}

// 一个目录最多数到这么多条就收手。"大小"是给人看个大概，不值得为了精确
// 让页面转几十秒。数不完就标 big，页面上写"很大"。
const orphanDirScanLimit = 200000

// orphanKnownPaths 台账认下的绝对路径：站点根、应用目录。
//
// 为什么按绝对路径比、不按名字比：站点可以把根目录挪到别处（RootPath 写了别的路径），
// 挪走之后 wwwroot 下那个同名目录就没人管了；按名字比会把它当成"还用着"，永远清不掉。
// 调用方要持着 storeMu。
func orphanKnownPaths() map[string]bool {
	known := map[string]bool{}
	for _, s := range db.Sites {
		known[filepath.Clean(siteRoot(s))] = true
	}
	for _, a := range db.Apps {
		known[filepath.Clean(appDir(a))] = true
	}
	return known
}

// findOrphanSiteDirs 扫网站目录顶层，挑出台账里没有对应站点/应用的条目。
// 纯扫盘，不读台账（known 由调用方备好），所以可以在锁外慢慢走。
func findOrphanSiteDirs(known map[string]bool) []orphanDir {
	ents, err := os.ReadDir(NginxWebRoot)
	if err != nil {
		return nil
	}
	out := make([]orphanDir, 0, len(ents))
	for _, e := range ents {
		name := e.Name()
		// 面板自己的东西：改名停用的旧配置、过期目录（.sanyi-expired、.sanyi-old-confs）。
		// 它们是面板自己管的，扫进来会被一键"清掉"，那是误删。
		if strings.HasPrefix(name, ".sanyi") {
			continue
		}
		full := filepath.Join(NginxWebRoot, name)
		if known[filepath.Clean(full)] {
			continue
		}
		size, n, big := orphanFootprint(full, e.IsDir())
		out = append(out, orphanDir{
			Name: name, Path: full, IsDir: e.IsDir(),
			Size: size, SizeStr: humanSize(size), Entries: n, Big: big,
		})
	}
	// 占得多的排前面：用户要的是"谁在吃我的盘"
	sort.Slice(out, func(i, j int) bool { return out[i].Size > out[j].Size })
	return out
}

func orphanFootprint(path string, isDir bool) (int64, int, bool) {
	if !isDir {
		if info, err := os.Lstat(path); err == nil {
			return info.Size(), 1, false
		}
		return 0, 0, false
	}
	var total int64
	n := 0
	big := false
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 读不了就跳过，能数多少算多少
		}
		n++
		if n > orphanDirScanLimit {
			big = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total, n, big
}

// orphanDirStillOrphan 这个路径现在还算"不归面板管"吗。删之前再问一次：
// 锁外那段时间里可能刚好有人建了同名站。调用方要持着 storeMu。
func orphanDirStillOrphan(p string) bool {
	return !orphanKnownPaths()[filepath.Clean(p)]
}

// apiSiteOrphanDirs 列出不归面板管的目录（只读）。
func apiSiteOrphanDirs(w http.ResponseWriter, r *http.Request) {
	// 这条路径不在全局锁里（见 pathSelfLocked）：数几万个文件要几秒，
	// 占着读锁就是"打开网站页，全站写请求跟着排队"。
	storeMu.RLock()
	known := orphanKnownPaths()
	storeMu.RUnlock()
	items := findOrphanSiteDirs(known)
	okJSON(w, map[string]any{"items": items, "root": NginxWebRoot}, "")
}

// apiSiteOrphanDirsPurge 把列出来的这些目录删掉。
func apiSiteOrphanDirsPurge(w http.ResponseWriter, r *http.Request) {
	storeMu.RLock()
	known := orphanKnownPaths()
	storeMu.RUnlock()
	items := findOrphanSiteDirs(known)
	if len(items) == 0 {
		okJSON(w, nil, "没有要清的，网站目录里每一样台账都认")
		return
	}
	removed, freed := 0, int64(0)
	var kept []string
	for _, it := range items {
		// 删之前再确认一次台账：上面数大小那几秒里可能刚好有人建了同名站。
		storeMu.RLock()
		still := orphanDirStillOrphan(it.Path)
		storeMu.RUnlock()
		if !still {
			continue
		}
		if err := os.RemoveAll(it.Path); err != nil {
			kept = append(kept, it.Name)
			continue
		}
		removed++
		freed += it.Size
	}
	if removed > 0 {
		storeMu.Lock()
		db.logOp(sessionOf(r).Username, "清理不归面板管的目录", itoa(removed)+" 个")
		db.save()
		storeMu.Unlock()
	}
	if len(kept) > 0 {
		// 删不掉就如实说，别让用户以为清完了：文件被程序占着、权限不对都会这样。
		failJSON(w, fmt.Sprintf("删掉了 %d 个，还有 %d 个删不掉（%s），过一会儿再点一次",
			removed, len(kept), strings.Join(kept, "、")), 1)
		return
	}
	okJSON(w, map[string]any{"removed": removed, "freed": freed, "freed_str": humanSize(freed)},
		"清掉 "+itoa(removed)+" 个，腾出 "+humanSize(freed))
}
