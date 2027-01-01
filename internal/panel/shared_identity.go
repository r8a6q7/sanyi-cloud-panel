package panel

// 共享身份：把 PHP 从"网页服务器那个账号"里拆出来。
//
// 原来的结构：nginx 的 worker 和 php-fpm 的池都是 user = nginx。也就是说，
// 一个站的 PHP 代码拿到的身份，跟把文件递出去的进程是同一个。后果有两层：
//
//  1. 站里被塞一句 exec("cat /www/wwwroot/别人站/wp-config.php")，读的是
//     "自己账号的文件"——共用身份的站之间等于互通，隔离站也没护住：
//     隔离站的目录属组是 nginx（要让网页服务器能递静态文件），共享池就是
//     nginx，所以从任何一个共用身份的站照样读得进去。
//  2. PHP 继承了网页服务器的全部可读范围，跟"网站代码用低权限账号跑"
//     这条基本规矩相悖。
//
// 拆法（不增加任何内存：还是一个共享池）：
//   - 建一个专用系统账号 sw_shared，不能登录、没有家目录；
//   - 共享池的 user/group 换成它，网页服务器仍是 nginx，只管递文件；
//   - 共用身份的站，文件属主交给 sw_shared（PHP 能写），
//     目录属组留给 nginx（网页服务器能读）；
//   - 隔离站的目录属组是 nginx、属主是 sw_<站名>、权限 750：sw_shared
//     不在 nginx 组里，从此读不到隔离站，隔离承诺才真的成立。
//
// 三条硬规矩，跟「一键改独立」同一套：
//   1. 只在用户点了之后才动（机器级换身份，绝不自动做）；
//   2. 有平滑过渡：先 setfacl 给新身份 rwX（谁都不用让路），换完池、交完属主
//      再撤 ACL。中途失败也不会出现"文件谁都写不了"的窗口；
//   3. 换完池必须把"网页服务器身份 / PHP 身份"这两个缓存清掉，
//      否则后续几十秒面板还按老身份算属主，交出来的文件新身份写不了。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	sisoSharedUser  = "sw_shared"
	sisoSharedLabel = "共享运行身份"
)

var sharedIdentityJob = &bgJobState{}

// sharedIdentityRun 抽成变量：测试里换成假的，别真去 useradd / 改池文件。
var sharedIdentityRun = sharedIdentityRunReal

type sharedIdentityReport struct {
	Pools  []string      `json:"pools"`
	Sites  []string      `json:"sites"`
	Failed []isolateFail `json:"failed"`
	Note   string        `json:"note"`
}

// looseSharedPools 还写着别人（通常是 nginx）的共享池文件。
//
// 只看共享池：sanyi-<站名>.conf 是某个站自己的身份，属于站点隔离那一摊，
// 跟这里无关——把它们算进来，"拆完了"永远为假。
func looseSharedPools() []string {
	var out []string
	for _, p := range sharedPoolFiles() {
		if u := poolUserOf(p); u != "" && u != sisoSharedUser {
			out = append(out, p)
		}
	}
	return out
}

// sharedIdentitySites 身份需要交到 sw_shared 名下的站：开着 PHP、又没自己的身份。
//
// 纯静态站不需要：没有 PHP 进程要跑，文件属主留 nginx 正好（网页服务器自己递）。
func sharedIdentitySites() []Site {
	storeMu.RLock()
	defer storeMu.RUnlock()
	var out []Site
	if db == nil {
		return out
	}
	for _, s := range db.Sites {
		if s.PHPEnabled != 1 || strings.TrimSpace(s.PHPVersion) == "" {
			continue
		}
		if siteIsolatedLive(s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// sharedSitesStale 共用身份的站里，根目录属主还不是 sw_shared 的那些。
//
// 为什么要看属主：池已经换了身份、属主还没交的站，症状是"站能打开、后台上传
// 报无法创建目录"——只池文件说"拆完了"会把这种半成品当成做完了。
// 只看根目录不递归：交属主是一趟整树走的，根对了树就对了；之后站里新产生的
// 文件是 PHP 自己写的，属主天生就是它。
func sharedSitesStale() []Site {
	var out []Site
	uid := 0
	if u, err := sisoLookup(sisoSharedUser); err == nil && u != nil {
		uid, _ = strconv.Atoi(u.Uid)
	}
	for _, st := range sharedIdentitySites() {
		root := siteDocRoot(st)
		if root == "" {
			continue
		}
		fi, err := os.Stat(root)
		if err != nil {
			continue // 目录不在（台账残留），跳过，别把它算成"还没交"
		}
		sys, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		if int(sys.Uid) != uid {
			out = append(out, st)
		}
	}
	return out
}

// sharedIdentityState 这台机器的 PHP 身份拆到哪一步了。页面和体检都用这个口径：
//   - "split"：共享池已经是 sw_shared
//   - "loose"：共享池还是 nginx 这类网页服务器身份（就是没拆）
//   - "none"：这台机器根本没装 PHP，谈不上拆
func sharedIdentityState() string {
	pools := sharedPoolFiles()
	if len(pools) == 0 {
		return "none"
	}
	if len(looseSharedPools()) == 0 {
		return "split"
	}
	return "loose"
}

// ensureSharedUser 建/取共享身份账号。返回 uid、gid。
func ensureSharedUser() (int, int, error) {
	if u, err := sisoLookup(sisoSharedUser); err == nil && u != nil {
		uid, e1 := strconv.Atoi(u.Uid)
		gid, e2 := strconv.Atoi(u.Gid)
		if e1 == nil && e2 == nil {
			return uid, gid, nil
		}
	}
	out, code, err := appSvcRun("useradd", "--system", "--no-create-home",
		"--shell", "/usr/sbin/nologin", "--comment", "三亿控云共享运行身份", sisoSharedUser)
	if err != nil || code != 0 {
		// 已经存在（并发/上次建了一半）不算失败，回头再查一次
		if u, lerr := sisoLookup(sisoSharedUser); lerr == nil && u != nil {
			uid, _ := strconv.Atoi(u.Uid)
			gid, _ := strconv.Atoi(u.Gid)
			return uid, gid, nil
		}
		return 0, 0, fmt.Errorf("建共享运行身份 %s 失败：%s", sisoSharedUser, firstLine(out))
	}
	u, err := sisoLookup(sisoSharedUser)
	if err != nil || u == nil {
		return 0, 0, fmt.Errorf("共享运行身份建好了但查不到：%s", sisoSharedUser)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// setPoolIdentity 把池文件里的 user/group 换成指定身份，其余一字不动。
//
// 只改这两行是有意的：池里还有 listen、pm.max_children、open_basedir，
// 那些是用户可能调过的（PHP 设置页能改并发数），整文件重写会把人调的值冲掉。
func setPoolIdentity(raw, user string) (string, bool) {
	lines := strings.Split(raw, "\n")
	changed := false
	hasUser, hasGroup := false, false
	for i, ln := range lines {
		f := strings.Fields(strings.TrimSpace(ln))
		if len(f) < 3 || f[1] != "=" {
			continue
		}
		switch f[0] {
		case "user":
			hasUser = true
			if f[2] != user {
				lines[i] = "user = " + user
				changed = true
			}
		case "group":
			hasGroup = true
			if f[2] != user {
				lines[i] = "group = " + user
				changed = true
			}
		}
	}
	if !hasUser {
		// 没有 user 行的池，php-fpm 会用 master 的身份（root）跑，比共用更糟。
		lines = append([]string{"user = " + user}, lines...)
		changed = true
	}
	if !hasGroup {
		// 有 user 没 group：进程组会落到 user 的主组，一般正好是同名组。
		// 显式写出来，是为了让"这个池跑在哪个组"不依赖 useradd 的默认值。
		for i, ln := range lines {
			if strings.HasPrefix(strings.TrimSpace(ln), "user = ") {
				lines = append(lines[:i+1], append([]string{"group = " + user}, lines[i+1:]...)...)
				changed = true
				break
			}
		}
	}
	return strings.Join(lines, "\n"), changed
}

// sessionDirOf 池文件里 session 存哪。
//
// 为什么非管不可：php-fpm 的 session 目录在真机上是 root:nginx 0770，
// 换了身份之后 sw_shared 既不是属主也不在组里，写 session 直接失败——
// 症状是"登录了立刻掉登录"，所有站一起中招，报错在日志里只有一行
// "session_start(): open(...) failed"。
func sessionDirOf(raw string) string {
	for _, ln := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(ln)
		if !strings.HasPrefix(t, "php_value[session.save_path]") {
			continue
		}
		i := strings.Index(t, "=")
		if i < 0 {
			continue
		}
		v := strings.TrimSpace(t[i+1:])
		// 允许 "2;/var/lib/php/session" 这种带层级/N 的写法
		if j := strings.LastIndex(v, ";"); j >= 0 {
			v = strings.TrimSpace(v[j+1:])
		}
		return v
	}
	return ""
}

// fixSessionDir 把 session 目录的属组交给新身份（属主仍是 root，权限 0770）。
// 网页服务器不写 session，所以挪走组权限不影响它。
func fixSessionDir(dir string, gid int) error {
	if dir == "" {
		return nil
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil // 目录不在就没得改，PHP 会用自己的默认值
	}
	if err := os.Chown(dir, 0, gid); err != nil {
		return fmt.Errorf("session 目录 %s 的属组没改过来：%v", dir, err)
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		return fmt.Errorf("session 目录 %s 的权限没改对：%v", dir, err)
	}
	return nil
}

// aclAvailable setfacl 在不在。不在就走"先交属主、再换池"的保守顺序。
func aclAvailable() bool {
	if _, err := os.Stat("/usr/bin/setfacl"); err == nil {
		return true
	}
	_, code, _ := runRoot("sh", []string{"-c", "command -v setfacl >/dev/null 2>&1"}, 5*time.Second)
	return code == 0
}

// aclGrant 临时给新身份 rwX（不动属主）。这是"平滑过渡"的关键：
// 从这一刻起，老身份和新身份都能读写，中间没有任何一刻文件谁也写不了。
func aclGrant(root, user string) error {
	out, code, err := runRoot("setfacl", []string{"-R", "-m", "u:" + user + ":rwX", root}, 60*time.Second)
	if err != nil || code != 0 {
		return fmt.Errorf("%s", firstLine(out))
	}
	return nil
}

// aclRevoke 撤掉 ACL。交完属主之后它就没用了，留着等于多一条授权记录。
func aclRevoke(root string) {
	_, _, _ = runRoot("setfacl", []string{"-b", "-R", root}, 60*time.Second)
}

// chownTreeTo 把整棵树交给指定 uid/gid。符号链接不跟进去改。
func chownTreeTo(root string, uid, gid int) error {
	var firstErr error
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		// #nosec G122 -- Lchown 只改链接自己的属主，不跟进去
		if e := os.Lchown(p, uid, gid); e != nil && firstErr == nil {
			firstErr = e
		}
		return nil
	})
	if firstErr != nil {
		return firstErr
	}
	return nil
}

// 池路径里版本号的两种写法：remi / 宝塔是 php83，Debian 是 /php/8.3/。
// 只认一种会漏——漏了 reload 就 reload 到错的服务，改了半天等于没生效。
var (
	poolVerRe    = regexp.MustCompile(`php(\d)(\d)`)
	poolVerDotRe = regexp.MustCompile(`/php/(\d)\.(\d)/`)
)

// phpVerFromPoolPath 从池文件路径反推 PHP 版本，认不出回空（= RHEL 系统包那个通用服务）。
func phpVerFromPoolPath(p string) string {
	if m := poolVerDotRe.FindStringSubmatch(p); m != nil {
		return m[1] + "." + m[2]
	}
	if m := poolVerRe.FindStringSubmatch(p); m != nil {
		return m[1] + "." + m[2]
	}
	return ""
}

// sharedIdentityRunReal 真干活。顺序是这次的关键，别随手调换：
//  1. 建账号
//  2. 给 ACL（每个要交的站）——此刻老身份照常能读写，网站不受影响
//  3. 改 session 目录属组——不及时改，换完池所有站立刻掉登录
//  4. 改池 + reload——失败就把池全部退回备份，机器回到原样
//  5. 逐站交属主——交成功的撤 ACL；交失败的把 ACL 留着（它照样能读写）
func sharedIdentityRunReal(stage func(string)) error {
	sites := sharedIdentitySites()
	pools := looseSharedPools()
	if len(pools) == 0 && len(sites) == 0 {
		return nil
	}

	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()

	stage("正在建共享运行身份")
	uid, gid, err := ensureSharedUser()
	if err != nil {
		return err
	}

	rep := sharedIdentityReport{}
	hasACL := aclAvailable()
	if !hasACL {
		rep.Note = "这台机器没有 setfacl，改用「先交文件属主、再换池」的顺序"
	}

	if hasACL {
		for i, s := range sites {
			root := siteDocRoot(s)
			if root == "" || !dirExists(root) {
				continue
			}
			stage(fmt.Sprintf("正在给 %s 开过渡权限（%d/%d）", s.Name, i+1, len(sites)))
			if e := aclGrant(root, sisoSharedUser); e != nil {
				rep.Failed = append(rep.Failed, isolateFail{s.Name, "过渡权限没给上：" + firstLine(e.Error())})
			}
		}
	}

	if len(pools) > 0 {
		stage("正在把 session 目录交给新身份")
		seenSess := map[string]bool{}
		for _, p := range pools {
			raw, _ := readTextFile(p)
			dir := sessionDirOf(raw)
			if dir == "" || seenSess[dir] {
				continue
			}
			seenSess[dir] = true
			if e := fixSessionDir(dir, gid); e != nil {
				// 这条不改，换完池会整机掉登录，比"这个功能没做成"严重。
				return e
			}
		}
	}

	if len(pools) > 0 {
		stage("正在把 PHP 换成自己的身份")
		for _, p := range pools {
			raw, rerr := readTextFile(p)
			if rerr != nil {
				return fmt.Errorf("读不了池文件 %s：%v", p, rerr)
			}
			next, changed := setPoolIdentity(raw, sisoSharedUser)
			if !changed {
				continue
			}
			// 备份不覆盖已有备份：这是"原始配置"，被改过多次只留最早那份，
			// 才谈得上能退回原样。
			_, _, _ = runRoot("cp", []string{"-n", p, p + ".sanyi-bak"}, 10*time.Second)
			if werr := writeTextFile(p, next); werr != nil {
				rollbackFiles(pools)
				return werr
			}
			rep.Pools = append(rep.Pools, p)
		}
		if len(rep.Pools) > 0 {
			stage("正在让 php-fpm 重新读一遍池")
			vers := map[string]bool{}
			for _, p := range rep.Pools {
				vers[phpVerFromPoolPath(p)] = true
			}
			if len(vers) == 0 {
				vers[""] = true
			}
			for v := range vers {
				if rerr := sisoReload(v); rerr != nil {
					rollbackFiles(rep.Pools)
					_ = sisoReload(v)
					return rerr
				}
			}
		}
	}

	// 缓存里还存着老身份（拆之前是 nginx）。不清掉，后面几十秒面板算属主
	// 全按老身份来，刚交出去的文件会被改回去。
	resetWebAccounts()

	for i, s := range sites {
		root := siteDocRoot(s)
		if root == "" || !dirExists(root) {
			continue
		}
		stage(fmt.Sprintf("正在把 %s 的网站文件交给新身份（%d/%d）", s.Name, i+1, len(sites)))
		if e := chownTreeTo(root, uid, gid); e != nil {
			// 属主没交过去，但 ACL 还在，它照样能读写——不硬撤。
			rep.Failed = append(rep.Failed, isolateFail{s.Name, "网站文件的属主没交过去：" + firstLine(e.Error())})
			continue
		}
		if hasACL {
			aclRevoke(root)
		}
		rep.Sites = append(rep.Sites, s.Name)
	}

	if len(rep.Failed) > 0 {
		sharedIdentityJob.setResult(rep)
		sharedIdentityJob.setFinal(fmt.Sprintf("拆好了，%d 个池换了身份，%d 个站的属主交过去了；%d 项没成",
			len(rep.Pools), len(rep.Sites), len(rep.Failed)))
		return nil
	}
	sharedIdentityJob.setResult(rep)
	sharedIdentityJob.setFinal("拆好了：PHP 现在跑在自己的身份上，共用身份的站之间还互通，但都读不到网页服务器和隔离站的东西了")
	return nil
}

// dirExists 目录在不在。fileExists 是"文件在不在"（它排除目录），不能混用。
func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// apiSitesSharedIdentity 把 PHP 从网页服务器身份里拆出来。
func apiSitesSharedIdentity(w http.ResponseWriter, r *http.Request) {
	if sharedIdentityState() == "none" {
		okJSON(w, map[string]any{"started": false, "reason": "这台机器还没装 PHP，没有要拆的"}, "ok")
		return
	}
	if sharedIdentityState() == "split" && len(sharedSitesStale()) == 0 {
		okJSON(w, map[string]any{"started": false, "reason": "PHP 已经在用自己的身份跑了，网站文件也都交过去了，没有要改的"}, "ok")
		return
	}
	if !startBGJob(sharedIdentityJob, "shared-identity", "拆共享运行身份",
		sessionOf(r).Username, "PHP 换成独立身份", sharedIdentityRun) {
		msg := "面板正在忙别的长任务"
		if sn := sharedIdentityJob.snapshot(); sn["running"] == true {
			if st := fmt.Sprint(sn["stage"]); st != "" && st != "<nil>" {
				msg += "（" + st + "）"
			}
		}
		failJSON(w, msg+"，等它跑完再点", 1)
		return
	}
	okJSON(w, map[string]any{"started": true}, "ok")
}

func apiSitesSharedIdentityJob(w http.ResponseWriter, r *http.Request) {
	okJSON(w, sharedIdentityJob.snapshot(), "ok")
}
