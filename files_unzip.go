// 在线解压：把传上来的 zip / tar.gz 在网站目录里解开。
//
// 为什么不直接 extractZip(包, 目标目录) 就完事：
//  1. 用户传的包经常是"整站源码"，直接解到网站根会跟现有文件撞，
//     撞了就是覆盖——版本一换，wp-config.php 里的数据库密码就被旧包盖回去了。
//     所以先算一遍会撞哪些，让用户看一眼再决定。
//  2. 解到一半失败会把目标目录搞成半新半旧。先解到临时目录，
//     全解开了再整体并进去，中途失败就删临时目录，目标目录一个字节没动。
//  3. tar.gz 里的软链接对网站没用，还可能指到站外，一律跳过。
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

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
		if strings.HasSuffix(n, suf) {
			return base[:len(base)-len(suf)]
		}
	}
	return base
}

// topNameOf 取归档内条目的第一段名字：wordpress/wp-admin/x.php → wordpress
func topNameOf(entry string) string {
	e := strings.TrimPrefix(filepath.ToSlash(entry), "./")
	if i := strings.IndexByte(e, '/'); i > 0 {
		return e[:i]
	}
	return e
}

// 看顶层名字只需要前几千条，几万条的整站包也不必读完。
// 只影响"会不会撞"这个判断的精度，宁可少看一点也别让页面转一分钟。
const archiveTopScan = 8000

// archiveTopNames 只读地扫一遍包，列出第一层有哪些名字。
func archiveTopNames(kind, pkg string) ([]string, error) {
	seen := map[string]bool{}
	add := func(name string) bool {
		n := topNameOf(name)
		if n != "" {
			seen[n] = true
		}
		return len(seen) < 500
	}
	switch kind {
	case "zip":
		zr, err := zip.OpenReader(pkg)
		if err != nil {
			return nil, fmt.Errorf("这个 zip 打不开，可能传坏了，重新传一次")
		}
		defer zr.Close()
		for i, f := range zr.File {
			if i >= archiveTopScan {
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
			if err == io.EOF || i >= archiveTopScan {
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

// alignOwner 把解出来/传上来的东西的属主对齐到"这个目录该归谁"。
//
// 为什么必须做：面板是 root 跑的，落下来的文件全是 root:root。
// 站点是 PHP 以 web 用户（php-fpm 的用户）跑的，写缓存、传图片全得失败——
// 而且当场看不出来，等用户发图变成白图、装插件提示"没有写入权限"才发现，
// 那时候他根本想不到是属主问题。
//
// 规则：目标目录已经有明确的主人（不是 root），就跟着它；
// 目标目录本身就是 root:root（云镜像里很常见），就交给 web 用户。
// 两者都拿不到（纯静态站、没装 PHP）就什么都不动，保持原样。
func alignOwner(root string) {
	fi, err := os.Stat(root)
	if err != nil {
		return
	}
	var uid, gid int
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		uid, gid = int(st.Uid), int(st.Gid)
	}
	if uid == 0 {
		// 目标是 root 的：交给跑 PHP 的那个用户
		if a := webUserInfo(); a != nil {
			uid, gid = a.UID, a.GID
		}
	}
	if uid == 0 && gid == 0 {
		return
	}
	// #nosec G122 -- 用 Lchown：只改链接/文件自己的属主，不跟进去改目标
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Lchown(p, uid, gid)
		return nil
	})
}

// siteHomeHint 解完之后看一眼：解到的目录里是不是真有首页。
// 没有的话，多半是包里套了一层文件夹（site/index.html），
// 网站打开只会是一个文件列表或者 403——提前说一句，省得他自己摸。
func siteHomeHint(dstAbs string) string {
	hasHome := func(dir string) bool {
		for _, n := range []string{"index.php", "index.html", "index.htm", "default.html"} {
			if fi, err := os.Stat(filepath.Join(dir, n)); err == nil && !fi.IsDir() {
				return true
			}
		}
		return false
	}
	if hasHome(dstAbs) {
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
		} else {
			fileOnly++
		}
	}
	if fileOnly == 0 && len(dirs) == 1 {
		if hasHome(filepath.Join(dstAbs, dirs[0])) {
			return "包里的首页在「" + dirs[0] + "/」这层文件夹里。如果这个目录就是要放的网站根，网页会打不开——把「" + dirs[0] + "/」里面的东西提到这一层来"
		}
	}
	return ""
}

// POST /api/files/unzip  {path, to, mode, overwrite}
//
//	path      要解的压缩包（网站目录里的相对路径）
//	to        解到哪儿（相对网站目录，默认就是压缩包所在的目录）
//	mode      "folder" 时解到和包同名的文件夹里
//	overwrite 为 false 且会撞到已有文件时，只回报"会撞几个"，一个字节都不动
func apiFilesUnzip(w http.ResponseWriter, r *http.Request) {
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
	pkgAbs, err := safePath(pkgRel)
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
			if dstAbs, err = safePath(toRel); err != nil {
				failJSON(w, "无权访问", 1)
				return
			}
		}
	}
	if !withinBase(dstAbs) {
		failJSON(w, "无权访问", 1)
		return
	}
	if _, busy := aiBusySiteOfPath(dstAbs); busy {
		failJSON(w, "这个站正在发布新版本，等它跑完再解压，不然改动会丢", codeConflict)
		return
	}

	// 先看包里第一层有什么，跟目标目录比一比会撞多少
	tops, err := archiveTopNames(kind, pkgAbs)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	var conflicts []string
	if ents, e := siteReadDir(dstAbs); e == nil {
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
	if baseAbs, e := filepath.Abs(NginxWebRoot); e == nil {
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
			"conflicts":    conflicts,
			"sample":       sample,
			"count":        len(conflicts),
			"dir":          dstRelShown,
			"tops":         tops,
		}, "会覆盖已有文件，先确认一下")
		return
	}

	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()

	if err := siteMkdirAll(dstAbs, 0o755); err != nil {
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
		msg := err.Error()
		if strings.Contains(msg, "空间") || strings.Contains(msg, "越界") || strings.Contains(msg, "炸弹") || strings.Contains(msg, "个文件") {
			// 这几句本来就是给人看的，原样给
			failJSON(w, msg+"。这次没解，目标文件夹一个文件都没动", 1)
			return
		}
		failJSON(w, "解压没成功（"+msg+"）。这次没解，目标文件夹一个文件都没动", 1)
		return
	}

	n, err := mergeTree(tmpAbs, dstAbs)
	cleanup()
	if err != nil {
		failJSON(w, "解开了，但往目标文件夹里搬的时候出错了（"+err.Error()+"）。临时文件已清掉，已搬进去的部分可能不完整，建议重新传包再解一次", 1)
		return
	}
	alignOwner(dstAbs)

	db.logOp(sessionOf(r).Username, "解压", pkgRel+" → "+dstRelShown)
	res := map[string]any{
		"moved":   n,
		"skipped": skipped,
		"dir":     dstRelShown,
		"tops":    tops,
	}
	if hint := siteHomeHint(dstAbs); hint != "" {
		res["hint"] = hint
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
