package panel

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// ===== 原 files_unzip.go 的文件头注释 =====
// 在线解压：把传上来的 zip / tar.gz 在网站目录里解开。
//
// 为什么不直接 extractZip(包, 目标目录) 就完事：
//  1. 用户传的包经常是"整站源码"，直接解到网站根会跟现有文件撞，
//     撞了就是覆盖——版本一换，wp-config.php 里的数据库密码就被旧包盖回去了。
//     所以先算一遍会撞哪些，让用户看一眼再决定。
//  2. 解到一半失败会把目标目录搞成半新半旧。先解到临时目录，
//     全解开了再整体并进去，中途失败就删临时目录，目标目录一个字节没动。
//  3. tar.gz 里的软链接对网站没用，还可能指到站外，一律跳过。

// ===== 原 files_unzip.go =====
// archiveKind 认后缀。认不出来就返回空，不猜。
// 只认这两种：整站打包的人用它俩，别的（rar/7z）装上也没人会用。
func archiveKind(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".zip"):
		return "zip"
	case strings.HasSuffix(n, ".tar.gz"), strings.HasSuffix(n, ".tgz"):
		return "targz"
	}
	return ""
}

// archiveStem 去掉后缀，拿"同名文件夹"的名字：site.zip → site
func archiveStem(name string) string {
	base := filepath.Base(name)
	n := strings.ToLower(base)
	for _, suf := range []string{".tar.gz", ".tgz", ".zip"} {
		if len(base) > len(suf) && strings.HasSuffix(n, suf) {
			return base[:len(base)-len(suf)]
		}
	}
	if base == "" {
		return "unzip"
	}
	return base
}

// topNameOf 取归档内条目的第一段名字：wordpress/wp-admin/x.php → wordpress
func topNameOf(entry string) string {
	e := filepath.ToSlash(entry)
	for strings.HasPrefix(e, "./") { // ././a 这种也拆成 a
		e = e[2:]
	}
	if i := strings.IndexByte(e, '/'); i > 0 {
		return e[:i]
	}
	return e
}

// 第一层的名字必须扫全。
//
// 起初这里只扫前 8000 条图省事，结果整站包里第一层的东西排在很后面时
// （A 目录 9000 个文件、B 目录跟在后面），B 根本不会进名单——
// 冲突检测就漏判了，用户看到"没有冲突"点了解压，文件被悄悄盖掉。
// 冲突是这条路上唯一一道人工闸门，闸门上漏个洞，比慢几百毫秒严重得多。
// 上限沿用 maxArchiveEntries（20 万条），再大的包本来也不让解。
// 它是个 var（测试要能临时调小造现场），所以这里只能用函数取值。
func archiveTopScan() int { return maxArchiveEntries }

// 第一层名字最多记这么多。打平的包（所有文件都在根上）会有几百上千个，
// 记少了名单不全，记多了没意义——反正也只给用户看前几个。
const archiveTopKeep = 5000

// archiveTopNames 只读地扫一遍包，列出第一层有哪些名字。
func archiveTopNames(kind, pkg string) ([]string, error) {
	seen := map[string]bool{}
	add := func(name string) bool {
		n := topNameOf(name)
		if n != "" {
			seen[n] = true
		}
		return len(seen) < archiveTopKeep
	}
	switch kind {
	case "zip":
		zr, err := zip.OpenReader(pkg)
		if err != nil {
			return nil, fmt.Errorf("这个 zip 打不开，可能传坏了，重新传一次")
		}
		defer zr.Close()
		for i, f := range zr.File {
			if i >= archiveTopScan() {
				break
			}
			if !add(f.Name) {
				break
			}
		}
	case "targz":
		f, err := os.Open(pkg) // #nosec G304 -- 包路径已过 safePath，落在网站目录内
		if err != nil {
			return nil, err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("这个包不是 tar.gz 格式，或者传坏了，重新传一次")
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for i := 0; ; i++ {
			hdr, err := tr.Next()
			if err == io.EOF || i >= archiveTopScan() {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("这个包读不完整，可能传坏了，重新传一次")
			}
			if !add(hdr.Name) {
				break
			}
		}
	default:
		return nil, fmt.Errorf("只认 .zip 和 .tar.gz")
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// mergeTree 把 src 里的东西并进 dst，同名覆盖。返回处理了多少个顶层条目。
//
// 走站点根句柄（os.Root），内核逐段解析路径时就会拦下 ".." 和软链逃逸；
// 单靠字符串拼路径，TOCTOU 那一段始终是个口子。
func mergeTree(srcAbs, dstAbs string) (int, error) {
	root, err := openSiteRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	srcRel, err := siteRel(srcAbs)
	if err != nil {
		return 0, err
	}
	dstRel, err := siteRel(dstAbs)
	if err != nil {
		return 0, err
	}
	return mergeRel(root, srcRel, dstRel)
}

func mergeRel(root *os.Root, srcRel, dstRel string) (int, error) {
	f, err := root.Open(srcRel)
	if err != nil {
		return 0, err
	}
	ents, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		s := filepath.Join(srcRel, e.Name())
		d := filepath.Join(dstRel, e.Name())
		fi, statErr := root.Lstat(d)
		if statErr != nil {
			// 目标没有这个东西：直接改名过去，同盘瞬间完成，不复制
			if err := root.Rename(s, d); err != nil {
				return n, err
			}
			n++
			continue
		}
		if fi.IsDir() && e.IsDir() {
			// 两边都是文件夹：往下并，不覆盖整个文件夹
			m, err := mergeRel(root, s, d)
			n += m
			if err != nil {
				return n, err
			}
			continue
		}
		// 一边文件一边文件夹，或者同名文件：先清掉再改名
		if err := root.RemoveAll(d); err != nil {
			return n, err
		}
		if err := root.Rename(s, d); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// alignOwnerTree 把「这一次新落下来的东西」的属主和权限对齐好。
//
// 为什么必须做：面板是 root 跑的，落下来全是 root:root。站点是 PHP 以 web 用户
// （php-fpm 的用户）跑的，写缓存、传图片全得失败——而且当场看不出来，等用户
// 发图变白图、装插件提示"没有写入权限"才发现，那时候他根本想不到是属主问题。
//
// root 只传"这次新写出来的那棵树"（解压传临时目录，上传传那个文件），
// 不碰目标目录里原有的文件。上一版把整个目标目录递归改了一遍，
// 站点里别人特意设过的属主、权限全被抹平——修一个问题先制造两个问题，不能这么干。
//
// like 是用来取"该归谁"的参照物（一般是目标目录）。规则：
//   - 参照目录有明确主人（不是 root）→ 跟着它
//   - 参照目录自己就是 root:root（云镜像里很常见）→ 交给 web 用户
//   - 两者都拿不到（纯静态站、没装 PHP）→ 只收紧权限，不碰属主
//
// tighten 为 true 时顺手把"任何人都能写"这位收掉（0777 之类）。压缩包里写多少
// 解出来就是多少，有些 Windows 打包工具一律给 0777，网站文件谁都能改，
// 等于给挂马留了个门。属主已经在 web 用户手里，不需要"所有人可写"。
func alignOwnerTree(root, like string, tighten bool) {
	uid, gid := -1, -1
	if fi, err := os.Stat(like); err == nil { // #nosec G703 -- 路径是解压根目录/站点目录 + 写死的文件名，目录由面板传入
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	if uid <= 0 {
		uid, gid = -1, -1
		if a := webUserInfo(); a != nil {
			uid, gid = a.UID, a.GID
		}
	}
	if uid < 0 && !tighten {
		return
	}
	// #nosec G122 -- 用 Lchown：只改链接/文件自己的属主，不跟进去改目标
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error { // #nosec G703 -- 路径是解压根目录/站点目录 + 写死的文件名，目录由面板传入
		if err != nil {
			return nil
		}
		if uid >= 0 {
			_ = os.Lchown(p, uid, gid)
		}
		if tighten && (d.Type().IsRegular() || d.IsDir()) {
			if info, e := d.Info(); e == nil {
				if m := info.Mode().Perm(); m&0o002 != 0 {
					_ = os.Chmod(p, m&^0o002)
				}
			}
		}
		return nil
	})
}

// alignOwnerSelf 只给这一个路径本身改属主，不往里递归。
// 用在"这次新建的那个文件夹"上：里面的东西已经对齐过了，
// 唯独这个壳子是面板（root）建的，不修它，站里就会出现一层 root 的根目录。
func alignOwnerSelf(p, like string) {
	uid, gid := -1, -1
	if fi, err := os.Stat(like); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	if uid <= 0 {
		uid, gid = -1, -1
		if a := webUserInfo(); a != nil {
			uid, gid = a.UID, a.GID
		}
	}
	if uid >= 0 {
		_ = os.Lchown(p, uid, gid)
	}
}

// alignOwner 单个文件（上传用）：属主跟着它所在的目录走。
func alignOwner(p string) {
	alignOwnerTree(p, filepath.Dir(p), false)
}

// countFiles 数一下这棵树里到底有多少个文件（目录不算）。
// 用户关心的"解出来多少东西"就是这个数；按顶层条目数报，一个整站包会说成"1 项"。
func countFiles(root string) int {
	n := 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	return n
}

// siteHasHome 这个目录里有没有"网站首页"这一号文件。
func siteHasHome(dir string) bool {
	for _, n := range []string{"index.php", "index.html", "index.htm", "default.html"} {
		if fi, err := os.Stat(filepath.Join(dir, n)); err == nil && !fi.IsDir() { // #nosec G703 -- 路径是解压根目录/站点目录 + 写死的文件名，目录由面板传入
			return true
		}
	}
	return false
}

// siteHomeSub 认出"首页被多套了一层文件夹"，返回那层文件夹的名字；不是这种形状就返回空。
//
// 判据：这一层没有首页，除了唯一一个子目录再没别的东西（压缩包自己不算，
// 它刚上传完就躺在旁边，算进去的话这个条件永远不成立），
// 而且那个子目录里确实有首页。别的形状一律不猜。
func siteHomeSub(dstAbs string) string {
	if siteHasHome(dstAbs) {
		return ""
	}
	ents, err := siteReadDir(dstAbs)
	if err != nil {
		return ""
	}
	var dirs []string
	fileOnly := 0
	for _, e := range ents {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		} else if archiveKind(e.Name()) == "" {
			fileOnly++
		}
	}
	if fileOnly == 0 && len(dirs) == 1 && siteHasHome(filepath.Join(dstAbs, dirs[0])) {
		return dirs[0]
	}
	return ""
}

// siteHomeHint 解完之后看一眼：解到的目录里是不是真有首页。
// 没有的话，多半是包里套了一层文件夹（官网/index.html），
// 网站打开只会是 403——提前说一句，并告诉人面板里点哪个按钮能救。
//
// 只提醒、不替人做主挪：万一他就是要放成子目录，点"就这样"就完了，
// 不再追着问。
func siteHomeHint(dstAbs string) string {
	return homeHintText(siteHomeSub(dstAbs))
}

func homeHintText(sub string) string {
	if sub == "" {
		return ""
	}
	return "包里的首页在「" + sub + "/」这层文件夹里，这一层没有首页，网页打开会是 403。点「帮我提上来」，我把「" + sub + "/」里的东西挪到这一层，首页就能打开。"
}

// topBrief 名单只回前 50 个：打平的包（所有文件都在第一层）能有上千个名字，
// 全塞进响应里浏览器也只是显示前面几个。
func topBrief(list []string) []string {
	if len(list) > 50 {
		return list[:50]
	}
	return list
}

// POST /api/files/unzip  {path, to, mode, overwrite}
//
//	path      要解的压缩包（网站目录里的相对路径）
//	to        解到哪儿（相对网站目录，默认就是压缩包所在的目录）
//	mode      "folder" 时解到和包同名的文件夹里
//	overwrite 为 false 且会撞到已有文件时，只回报"会撞几个"，一个字节都不动
func apiFilesUnzip(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	pkgRel := strings.TrimSpace(strVal(m, "path"))
	mode := strings.TrimSpace(strVal(m, "mode"))
	toRel := strings.TrimSpace(strVal(m, "to"))
	overwrite := m["overwrite"] == true

	kind := archiveKind(pkgRel)
	if kind == "" {
		failJSON(w, "只认 .zip 和 .tar.gz 两种压缩包。.rar、.7z 请先在电脑上转成 zip 再传", 1)
		return
	}
	pkgAbs, err := sc.pathIn(pkgRel)
	if err != nil {
		failJSON(w, "无权访问", 1)
		return
	}
	if fi, err := os.Stat(pkgAbs); err != nil || fi.IsDir() {
		failJSON(w, "这个压缩包不在了，刷新页面看看", 1)
		return
	}

	// 解到哪儿
	var dstAbs string
	if mode == "folder" {
		dstAbs = filepath.Join(filepath.Dir(pkgAbs), archiveStem(pkgRel))
	} else {
		if toRel == "" {
			dstAbs = filepath.Dir(pkgAbs)
		} else {
			if dstAbs, err = sc.pathIn(toRel); err != nil {
				failJSON(w, "无权访问", 1)
				return
			}
		}
	}
	if !sc.within(dstAbs) {
		failJSON(w, "无权访问", 1)
		return
	}
	if _, busy := aiBusySiteOfPath(dstAbs); busy {
		failJSON(w, "这个站正在发布新版本，等它跑完再解压，不然改动会丢", codeConflict)
		return
	}

	// 空间额度：先按包解开后的大小估一遍。估不出来（包坏了）就跳过，
	// 后面真正的解压会自己报错，不该在这里把它当成"超额度"。
	if size := archiveUncompressedSize(kind, pkgAbs); size > 0 {
		// 解压不占全局锁（见 pathSelfLocked），读台账自己拿读锁
		storeMu.RLock()
		why := quotaDiskRefusal(dstAbs, size)
		storeMu.RUnlock()
		if why != "" {
			failJSON(w, why+"。这个包解开要 "+humanSize(size)+"，这次没解，目标文件夹一个文件都没动", 1)
			return
		}
	}

	// 先看包里第一层有什么，跟目标目录比一比会撞多少
	tops, err := archiveTopNames(kind, pkgAbs)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	var conflicts []string
	if ents, e := siteReadDirIn(sc.Base, dstAbs); e == nil {
		exists := map[string]bool{}
		for _, en := range ents {
			exists[en.Name()] = true
		}
		for _, t := range tops {
			if exists[t] {
				conflicts = append(conflicts, t)
			}
		}
	}
	dstRelShown := ""
	if baseAbs, e := filepath.Abs(sc.Base); e == nil {
		if rel, e2 := filepath.Rel(baseAbs, dstAbs); e2 == nil {
			dstRelShown = filepath.ToSlash(rel)
		}
	}
	if dstRelShown == "." {
		dstRelShown = ""
	}

	if len(conflicts) > 0 && !overwrite {
		// 一个字节都不动，先把话说清楚
		sample := conflicts
		if len(sample) > 6 {
			sample = sample[:6]
		}
		okJSON(w, map[string]any{
			"need_confirm": true,
			"conflicts":    topBrief(conflicts),
			"sample":       sample,
			"count":        len(conflicts),
			"dir":          dstRelShown,
			"tops":         topBrief(tops),
		}, "会覆盖已有文件，先确认一下")
		return
	}

	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()

	dstExisted := true
	if fi, e := os.Stat(dstAbs); e != nil || !fi.IsDir() {
		dstExisted = false
	}
	if err := siteMkdirAllIn(sc.Base, dstAbs, 0o755); err != nil {
		failJSON(w, "解压的目标文件夹建不出来，多半是磁盘满了", 1)
		return
	}

	// 先解到目标目录下的临时文件夹：整包解开了再并进去。
	// 中途失败（包坏了、盘满了）就把临时文件夹删掉，目标目录保持原样。
	tmpAbs := filepath.Join(dstAbs, ".sanyi-unzip-"+randHex(6))
	if err := os.MkdirAll(tmpAbs, 0o755); err != nil {
		failJSON(w, "临时文件夹建不出来，多半是磁盘满了", 1)
		return
	}
	cleanup := func() { _ = os.RemoveAll(tmpAbs) }
	defer cleanup()

	var skipped int
	switch kind {
	case "zip":
		skipped, err = extractZip(pkgAbs, tmpAbs)
	default:
		// 第二参数 true：包里的软链接一个都不落盘，免得指到站外去
		skipped, err = extractTarGz(pkgAbs, tmpAbs, true)
	}
	if err != nil {
		cleanup()
		// 目标文件夹是这次刚建出来的空壳，失败后也得一起删掉。
		// 留着它，用户会看到站里多出个空目录，还以为解了一半。
		if !dstExisted {
			_ = os.RemoveAll(dstAbs)
		}
		msg := err.Error()
		if strings.Contains(msg, "空间") || strings.Contains(msg, "越界") || strings.Contains(msg, "炸弹") || strings.Contains(msg, "个文件") {
			// 这几句本来就是给人看的，原样给
			failJSON(w, msg+"。这次没解，目标文件夹一个文件都没动", 1)
			return
		}
		failJSON(w, "解压没成功（"+msg+"）。这次没解，目标文件夹一个文件都没动", 1)
		return
	}

	files := countFiles(tmpAbs)
	if files == 0 {
		cleanup()
		if !dstExisted {
			_ = os.RemoveAll(dstAbs) // 只删这次自己刚建出来的那个空壳
		}
		failJSON(w, "这个包解开以后是空的（只有文件夹，或者压根没东西）。要么传错了包，要么打包时选错了目录", 1)
		return
	}

	// 属主、权限先在临时目录里收拾干净，再整体并进去。
	// 走的都是 rename，属主和权限跟着 inode 一起过来，不会被打回 root。
	alignOwnerTree(tmpAbs, dstAbs, true)
	if !dstExisted {
		// 这个文件夹是刚才自己建的，会一直留在站里，属主也得跟站里一致
		alignOwnerSelf(dstAbs, filepath.Dir(dstAbs))
	}
	n, err := mergeTree(tmpAbs, dstAbs)
	cleanup()
	if err != nil {
		failJSON(w, "解开了，但往目标文件夹里搬的时候出错了（"+err.Error()+"）。临时文件已清掉，已搬进去的部分可能不完整，建议重新传包再解一次", 1)
		return
	}

	if owner := ownerOfPath(dstAbs); owner > 0 {
		quotaDiskInvalidate(owner)
	}
	// 这条请求豁免全局锁（解压可能要几十秒），记日志这一段自己拿锁。
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "解压", pkgRel+" → "+dstRelShown)
	storeMu.Unlock()
	res := map[string]any{
		"moved":   n,     // 并进去的顶层条目数
		"files":   files, // 一共多少个文件，给用户看的
		"skipped": skipped,
		"dir":     dstRelShown,
		"tops":    topBrief(tops),
	}
	if sub := siteHomeSub(dstAbs); sub != "" {
		// lift_sub 给前端按钮用：光有文案，前端拿不到该提哪一层
		res["hint"] = homeHintText(sub)
		res["lift_sub"] = sub
	}
	msg := "解好了"
	if dstRelShown != "" {
		msg = "解好了，在「" + dstRelShown + "/」里"
	}
	if skipped > 0 {
		msg += "（包里的 " + itoa(skipped) + " 个快捷方式没放进来，网站用不着）"
	}
	okJSON(w, res, msg)
}

// POST /api/files/lift  {path, sub}
//
// 把 path/sub 里的东西提到 path 这一层来，空掉的 sub 就删掉。
//
// 为什么单列一条：客户发来的包常常多套一层文件夹（官网/index.html），
// 而文件管理页没有剪切粘贴——光给一句"把里面的提上来"，人在面板里根本做不到，
// 提示就成了空话，最后还是 403。
func apiFilesLift(w http.ResponseWriter, r *http.Request) {
	sc, ok := scopeOrFail(w, r)
	if !ok {
		return
	}
	m := jsonBody(r)
	dirRel := strings.TrimSpace(strVal(m, "path"))
	sub := strings.TrimSpace(strVal(m, "sub"))
	if sub == "" || sub == "." || sub == ".." || strings.HasPrefix(sub, ".") || strings.ContainsAny(sub, `/\`) {
		failJSON(w, "要提上来的文件夹名不对，刷新页面重新解一次", 1)
		return
	}

	var dstAbs string
	if dirRel == "" || dirRel == "." {
		dstAbs = sc.Base
	} else {
		var err error
		if dstAbs, err = sc.pathIn(dirRel); err != nil {
			failJSON(w, "无权访问", 1)
			return
		}
	}
	if !sc.within(dstAbs) {
		failJSON(w, "无权访问", 1)
		return
	}

	srcAbs := filepath.Join(dstAbs, sub)
	if fi, err := os.Lstat(srcAbs); err != nil || !fi.IsDir() {
		failJSON(w, "「"+sub+"」这个文件夹不在了，刷新页面看看", 1)
		return
	}
	// 里面没有首页就别动：搬上来也还是打不开，先让人看清楚包里是什么
	if !siteHasHome(srcAbs) {
		failJSON(w, "「"+sub+"」里面没找到首页（index.php / index.html），提上来网站照样打不开，先看清楚这个包里到底是什么", 1)
		return
	}
	if _, busy := aiBusySiteOfPath(dstAbs); busy {
		failJSON(w, "这个站正在发布新版本，等它跑完再动，不然改动会丢", codeConflict)
		return
	}
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()

	// mergeTree 走的是 rename（同盘瞬间完成），属主权限跟着 inode 过来，不会被打回 root。
	// 中途出错也不会丢文件：搬上去的在上面，没搬的还在原处。
	n, err := mergeTree(srcAbs, dstAbs)
	if err != nil {
		failJSON(w, "提到一半出错了（"+err.Error()+"）。已经搬上来的在上一层，剩下的还在「"+sub+"/」里，再点一次接着搬", 1)
		return
	}
	left := 0
	if ents, e := os.ReadDir(srcAbs); e == nil {
		left = len(ents)
	}
	if left == 0 {
		_ = os.Remove(srcAbs) // 壳搬空了就撤掉，留着只会让人以为里面还有东西
	}
	if owner := ownerOfPath(dstAbs); owner > 0 {
		quotaDiskInvalidate(owner)
	}

	dstRelShown := ""
	if baseAbs, e := filepath.Abs(sc.Base); e == nil {
		if rel, e2 := filepath.Rel(baseAbs, dstAbs); e2 == nil {
			dstRelShown = filepath.ToSlash(rel)
		}
	}
	if dstRelShown == "." {
		dstRelShown = ""
	}
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "提到上一层", dstRelShown+"/"+sub)
	storeMu.Unlock()

	msg := "提上来了，" + itoa(n) + " 项挪到了这一层"
	if left > 0 {
		msg += "（「" + sub + "/」里还剩 " + itoa(left) + " 项，看一眼是不是撞了同名的东西）"
	}
	okJSON(w, map[string]any{"moved": n, "dir": dstRelShown, "sub": sub}, msg)
}

// ===== 原 files_scope.go 的文件头注释 =====
// 文件管理的“管辖范围”。
//
// 以前文件管理只有管理员能进，看到的是整个网站根目录（/www/wwwroot 下所有站）。
// 现在要放开给站点管理员，麻烦就来了：同一套接口、同一个进程、同一份 root 权限，
// 稍有一条路径没卡住，他就能翻别人家的站、甚至读 /etc。
//
// 所以这里把“这个请求能碰哪一块”算成一个值（filesScope），
// 所有文件接口都只认它给出来的 base；safePath/withinBase 那套字符串校验
// 全部换成“相对 base 解析 + os.Root 句柄”（见 safefs.go）。
//
// 谁能碰哪：
//   - 管理员：整个网站根目录 NginxWebRoot（跟以前一样）
//   - 站点管理员：只能是 OwnerID 等于自己的那些站，一次锁一个站（?site=ID）
//   - 客户（只读身份）：一点不给，接口直接拒
//   - API 令牌：绑了单站的令牌只能碰那一个站；全局令牌按管理员算

// ===== 原 files_scope.go =====
// filesScope 一次请求能碰的目录范围。
type filesScope struct {
	// Base 这个请求所有路径的根。空串表示没法用（没分到站之类）。
	Base string
	// SiteID/SiteName 站点管理员当前锁定的站；管理员为 0。
	SiteID   int
	SiteName string
	// Locked 是不是“只能在站内活动”（站点管理员、单站令牌）。
	Locked bool
	// Choices 站点管理员可供切换的站（前端下拉用）。
	Choices []Site
}

var errFilesNoSite = errors.New("no site for files")
var errFilesNeedPick = errors.New("need pick site")
var errFilesNotMine = errors.New("site not mine")

// filesSiteParam 前端把当前操作的站放在 ?site= 上，所有文件接口都带。
//
// 只认查询串，绝不碰 r.FormValue：传文件、解压这两条路是按流读 multipart 的，
// FormValue 会先把整个请求体解析一遍（超过 32MB 还要落 /tmp），
// 之后 MultipartReader 直接报"called twice"，传文件就成了
// 「没收到文件内容（浏览器可能太旧）」——这句错话会把人带偏。
func filesSiteParam(r *http.Request) int {
	v := strings.TrimSpace(r.URL.Query().Get("site"))
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// filesScopeOf 算出这次请求的管辖范围。返回错误时调用方必须直接拒掉。
func filesScopeOf(r *http.Request) (filesScope, error) {
	// 单站点令牌：只能碰它绑定的那一个站，别的站连名字都不给看
	if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
		for i := range db.Sites {
			s := db.Sites[i]
			if s.ID == tok.SiteID {
				return filesScope{Base: siteRoot(s), SiteID: s.ID, SiteName: s.Name, Locked: true}, nil
			}
		}
		return filesScope{}, errFilesNoSite
	}

	// 只认台账里的活人：会话里那份角色不作数（账号被删、降级后旧 Cookie 还在）。
	u := currentUser(r)
	if u == nil {
		return filesScope{}, errFilesNoSite
	}
	if u.Role == RoleAdmin {
		return filesScope{Base: NginxWebRoot}, nil
	}
	if u.Role != RoleSite {
		// 客户是只读身份，文件管理一点不给
		return filesScope{}, errFilesNoSite
	}

	mine := visibleSites(r)
	if len(mine) == 0 {
		return filesScope{}, errFilesNoSite
	}
	if id := filesSiteParam(r); id > 0 {
		for i := range mine {
			if mine[i].ID == id {
				s := mine[i]
				return filesScope{Base: siteRoot(s), SiteID: s.ID, SiteName: s.Name,
					Locked: true, Choices: mine}, nil
			}
		}
		// 点了别人的站：不告诉他是谁，只说没有
		return filesScope{}, errFilesNotMine
	}
	if len(mine) > 1 {
		return filesScope{Choices: mine}, errFilesNeedPick
	}
	s := mine[0]
	return filesScope{Base: siteRoot(s), SiteID: s.ID, SiteName: s.Name,
		Locked: true, Choices: mine}, nil
}

// pathIn 把前端给的相对（或站内绝对）路径换算成绝对路径，越界就报权限错。
// 逻辑跟老的 safePath 一致，只是根目录由 scope 决定。
func (sc filesScope) pathIn(rel string) (string, error) {
	if sc.Base == "" {
		return "", os.ErrPermission
	}
	if rel == "" {
		rel = "."
	}
	base, err := filepath.Abs(sc.Base)
	if err != nil {
		return "", err
	}
	// 用户从别处复制来一个完整路径时，别把它当相对路径又拼一层：
	// /www/wwwroot/site 会被拼成 /www/wwwroot/www/wwwroot/site，看着"创建成功"，
	// 目录却不在他看的地方。落在根内的绝对路径直接认，根外的照旧拒绝。
	if filepath.IsAbs(rel) {
		clean := filepath.Clean(rel)
		switch {
		case clean == string(filepath.Separator):
			// 有人习惯把根写成 "/"。这本来就是根，不是"跑到外面"。
			rel = "."
		case withinDir(clean, base):
			if r, e := filepath.Rel(base, clean); e == nil {
				rel = r
			}
		default:
			return "", os.ErrPermission
		}
	}
	p, err := filepath.Abs(filepath.Join(base, rel))
	if err != nil {
		return "", err
	}
	if !withinDir(p, base) {
		return "", os.ErrPermission
	}
	// 软链二次校验：目录里可能本来就放着符号链接（如 current -> releases/x），
	// 只看字面路径会被软链带出根，进而以 root 身份读写 /etc 等目录。
	realBase := base
	if rb, e := filepath.EvalSymlinks(base); e == nil {
		realBase = rb
	}
	if rp, e := filepath.EvalSymlinks(p); e == nil {
		if !withinDir(rp, realBase) {
			return "", os.ErrPermission
		}
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(p)); e == nil && !withinDir(rp, realBase) {
		return "", os.ErrPermission
	}
	return p, nil
}

// within 二次确认最终路径没越界（防符号链接/边界写法）。
func (sc filesScope) within(p string) bool {
	if sc.Base == "" {
		return false
	}
	base, err := filepath.Abs(sc.Base)
	if err != nil {
		return false
	}
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	if !withinDir(ap, base) {
		return false
	}
	realBase := base
	if rb, e := filepath.EvalSymlinks(base); e == nil {
		realBase = rb
	}
	if rp, e := filepath.EvalSymlinks(ap); e == nil {
		if !withinDir(rp, realBase) {
			return false
		}
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(ap)); e == nil && !withinDir(rp, realBase) {
		return false
	}
	return true
}

// outsideMsg 路径越界时给用户的话。管理员看到的是"整个网站目录"，
// 站点管理员只该听到"你自己网站目录"，别把别人的范围说漏嘴。
func (sc filesScope) outsideMsg(rel string) string {
	if sc.Locked {
		return "只能看你自己网站目录里的东西，像 " + rel + " 这种不在范围内的，面板不给看"
	}
	return "只能看网站目录里的东西。像 " + rel + " 这种服务器系统路径，面板不碰；要看请用命令行上去看"
}

// isBase 判断 p 是不是这个范围的根（根不能删、不能改名）。
func (sc filesScope) isBase(p string) bool {
	base, err := filepath.Abs(sc.Base)
	if err != nil {
		return false
	}
	ap, e := filepath.Abs(p)
	return e == nil && ap == base
}

// scopeOrFail 拿范围；拿不到就按“没权限/没分到站”给人话。
func scopeOrFail(w http.ResponseWriter, r *http.Request) (filesScope, bool) {
	sc, err := filesScopeOf(r)
	switch {
	case err == nil:
		return sc, true
	case errors.Is(err, errFilesNeedPick):
		names := make([]string, 0, len(sc.Choices))
		for _, s := range sc.Choices {
			names = append(names, s.Name)
		}
		failJSON(w, "你名下有好几个站（"+strings.Join(names, "、")+"），先在页面上选一个再操作", 1)
	case errors.Is(err, errFilesNotMine):
		// 他名下有站，但点了别人的站号：只说"不是你的"，不点出是谁的
		failJSON(w, "只能管你自己名下的网站，别人的站这里不显示", 1)
	case errors.Is(err, errFilesNoSite):
		failJSON(w, "这个账号没有分配到站点，文件管理用不了。让管理员把站分给你再来", 1)
	default:
		failJSON(w, "无权访问", 1)
	}
	return filesScope{}, false
}

// filesGate 文件接口的闸门：管理员、站点管理员都放，客户不行。
// 具体能碰哪由 filesScopeOf 决定，这里只挡身份。
func filesGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if u == nil {
			errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
			return
		}
		if u.Role == RoleAdmin || u.Role == RoleSite {
			next(w, r)
			return
		}
		errJSON(w, http.StatusForbidden, codeForbidden, "这个账号是只读的，不能改文件")
	}
}

// pageAuthFiles 文件页面：管理员和站点管理员能进，客户跳到他自己的页面。
func pageAuthFiles(next http.HandlerFunc) http.HandlerFunc {
	return pageAuth(func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if u == nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if u.Role == RoleAdmin || u.Role == RoleSite {
			next(w, r)
			return
		}
		http.Redirect(w, r, "/client/sites", http.StatusFound)
	})
}
