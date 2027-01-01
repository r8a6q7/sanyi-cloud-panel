// 站点文件操作的安全底座。
//
// 为什么要有这个文件：
// 面板以 root 身份跑，文件管理又是“用户直接指定路径”的功能。老写法是
// 先用 safePath 校验字符串、再按字符串调 os.ReadFile —— 校验和打开之间
// 存在时间窗（TOCTOU），且软链、边界写法都要靠人一条条想。
//
// 现在统一走 os.Root（Go 1.24 引入、1.25 补齐写操作）：先打开根目录
// 拿到一个句柄，之后所有读写都相对于这个句柄。内核在解析每一段路径时
// 就会拒绝逃出根目录的 ".." 或软链，校验和打开是同一个动作，没有窗户纸。
//
// 一个例外要说明：os.Root 不跟随“绝对路径软链”（官方文档写明
// symbolic links must not be absolute）。而站点里 ln -s /www/wwwroot/x/current
// 这种写法很常见，一刀切会把正常站点打死。所以每个封装都留了一条兜底：
// os.Root 拒绝时，把路径解析成真实路径再复核一遍，确实在根内才放行。
// 兜底只用于兼容，越界的照样拒绝。
//
// 根目录有两种来源：
//   - 管理员：整个网站根目录 NginxWebRoot（能看所有站）；
//   - 站点管理员：他自己那个站的目录（files_scope.go 负责算出来）。
//
// 所以这里的内部函数都吃一个 base 参数，老的 siteXxx(abs) 只是
// “base = NginxWebRoot”的薄壳，别的调用点一个字都不用改。
//
// 规则：凡是“路径来自前端、落在站点目录内”的 IO，全部通过这里，
// 不要再直接调 os.ReadFile / os.WriteFile / os.RemoveAll。
package panel

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// openRootAt 打开某个根目录的受限句柄，用完必须 Close。
func openRootAt(base string) (*os.Root, error) {
	if base == "" {
		return nil, os.ErrNotExist
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	return os.OpenRoot(base)
}

func openSiteRoot() (*os.Root, error) {
	return openRootAt(NginxWebRoot)
}

// relIn 把绝对路径换算成相对 base 的路径；越界一律拒绝。
func relIn(base, abs string) (string, error) {
	b, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	ap, err := filepath.Abs(abs)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(b, ap)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", os.ErrPermission
	}
	return rel, nil
}

// siteRel 见 relIn。
func siteRel(abs string) (string, error) { return relIn(NginxWebRoot, abs) }

// realPathAllowedIn 把路径解析成真实路径（跟随软链），确认仍在 base 之内。
// 只在 os.Root 拒绝时用于兼容“绝对路径软链”，本身也是一道完整校验。
func realPathAllowedIn(base, abs string) bool {
	b, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	realBase := b
	if rb, e := filepath.EvalSymlinks(b); e == nil {
		realBase = rb
	}
	var target string
	if rp, e := filepath.EvalSymlinks(abs); e == nil {
		target = rp
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(abs)); e == nil {
		// 目标还不存在（新建文件/目录）：用父目录的真实位置判断
		target = filepath.Join(rp, filepath.Base(abs))
	} else {
		return false
	}
	if !filepath.IsAbs(target) {
		return false
	}
	return withinDir(target, realBase)
}

func realPathAllowed(abs string) bool { return realPathAllowedIn(NginxWebRoot, abs) }

// withRootAt 是下面这些封装共用的骨架：开根、算相对路径、执行、收尾。
func withRootAt(base, abs string, fn func(r *os.Root, rel string) error) error {
	root, err := openRootAt(base)
	if err != nil {
		return err
	}
	defer root.Close()
	rel, err := relIn(base, abs)
	if err != nil {
		return err
	}
	return fn(root, rel)
}

func withSiteRoot(abs string, fn func(r *os.Root, rel string) error) error {
	return withRootAt(NginxWebRoot, abs, fn)
}

// ---- 读 ----

func siteReadFileIn(base, abs string) ([]byte, error) {
	var out []byte
	err := withRootAt(base, abs, func(r *os.Root, rel string) error {
		b, e := r.ReadFile(rel)
		out = b
		return e
	})
	if err != nil && realPathAllowedIn(base, abs) {
		return os.ReadFile(abs) // #nosec G304 -- 路径已在 realPathAllowedIn 里按真实路径复核过，确认在根内
	}
	return out, err
}

func siteReadFile(abs string) ([]byte, error) { return siteReadFileIn(NginxWebRoot, abs) }

func siteOpenIn(base, abs string) (*os.File, error) {
	root, err := openRootAt(base)
	if err != nil {
		return nil, err
	}
	rel, relErr := relIn(base, abs)
	if relErr != nil {
		root.Close()
		return nil, relErr
	}
	f, err := root.Open(rel)
	if err == nil {
		root.Close() // 已经拿到文件 fd，根句柄可以关
		return f, nil
	}
	root.Close()
	if realPathAllowedIn(base, abs) {
		return os.Open(abs) // #nosec G304,G703 -- 同上：绝对软链兼容分支，真实路径已确认在根内
	}
	return nil, err
}

func siteOpen(abs string) (*os.File, error) { return siteOpenIn(NginxWebRoot, abs) }

func siteStatIn(base, abs string) (fs.FileInfo, error) {
	var fi fs.FileInfo
	err := withRootAt(base, abs, func(r *os.Root, rel string) error {
		var e error
		fi, e = r.Stat(rel)
		return e
	})
	if err != nil && realPathAllowedIn(base, abs) {
		return os.Stat(abs)
	}
	return fi, err
}

func siteStat(abs string) (fs.FileInfo, error) { return siteStatIn(NginxWebRoot, abs) }

func siteReadDirIn(base, abs string) ([]os.DirEntry, error) {
	f, err := siteOpenIn(base, abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func siteReadDir(abs string) ([]os.DirEntry, error) { return siteReadDirIn(NginxWebRoot, abs) }

// ---- 写 ----

func siteWriteFileIn(base, abs string, data []byte, perm fs.FileMode) error {
	err := withRootAt(base, abs, func(r *os.Root, rel string) error {
		return r.WriteFile(rel, data, perm)
	})
	if err != nil && realPathAllowedIn(base, abs) {
		err = os.WriteFile(abs, data, perm)
	}
	if err == nil {
		inheritOwner(abs) // 写出来的文件要跟着目录走，不然 PHP 改不了
	}
	return err
}

func siteWriteFile(abs string, data []byte, perm fs.FileMode) error {
	return siteWriteFileIn(NginxWebRoot, abs, data, perm)
}

// missingChain 列出 abs 往上一路里"现在还不存在"的那几层，从浅到深。
// 只用来判断哪些目录是这次真建出来的：早就存在的目录不能再动属主。
func missingChain(abs string) []string {
	var out []string
	for p := filepath.Clean(abs); ; p = filepath.Dir(p) {
		if _, err := os.Lstat(p); err == nil {
			break
		}
		out = append(out, p)
		if parent := filepath.Dir(p); parent == p {
			break
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func siteMkdirAllIn(base, abs string, perm fs.FileMode) error {
	// 先记下哪几层是这次要新建的。以前不管三七二十一都对 abs 做 inheritOwner，
	// 结果"目标目录早就存在"时也会被刷成父目录的属主：站点根的爹 /www/wwwroot
	// 是 root，于是解压到已有站点、往已有文件夹里传文件，都会把站点根刷成
	// root:root——PHP 从此写不进站点根，装插件、改主题一起哑火。
	fresh := missingChain(abs)
	err := withRootAt(base, abs, func(r *os.Root, rel string) error {
		return r.MkdirAll(rel, perm)
	})
	if err != nil && realPathAllowedIn(base, abs) {
		err = os.MkdirAll(abs, perm)
	}
	if err == nil {
		// 只把这次新长出来的层交给父层属主，一层一层来，父层先对齐
		for _, p := range fresh {
			inheritOwner(p)
		}
	}
	return err
}

func siteMkdirAll(abs string, perm fs.FileMode) error {
	return siteMkdirAllIn(NginxWebRoot, abs, perm)
}

func siteRenameIn(base, oldAbs, newAbs string) error {
	root, err := openRootAt(base)
	if err == nil {
		from, e1 := relIn(base, oldAbs)
		to, e2 := relIn(base, newAbs)
		switch {
		case e1 != nil:
			err = e1
		case e2 != nil:
			err = e2
		default:
			err = root.Rename(from, to)
		}
		root.Close()
	}
	if err != nil && realPathAllowedIn(base, oldAbs) && realPathAllowedIn(base, newAbs) {
		return os.Rename(oldAbs, newAbs)
	}
	return err
}

func siteRename(oldAbs, newAbs string) error {
	return siteRenameIn(NginxWebRoot, oldAbs, newAbs)
}

// siteWriteFileAtomicIn 先写同目录临时文件、再改名顶上去。
// 中途失败（磁盘满最常见）不会把原来那个文件毁成半截。
func siteWriteFileAtomicIn(base, abs string, data []byte, perm fs.FileMode) error {
	root, err := openRootAt(base)
	if err != nil {
		if realPathAllowedIn(base, abs) {
			return atomicWritePlain(abs, data, perm)
		}
		return err
	}
	defer root.Close()
	rel, err := relIn(base, abs)
	if err != nil {
		return err
	}
	dir := filepath.Dir(rel)

	// 覆盖已有文件时沿用原权限，别把只读文件顶成谁都能读
	if fi, e := root.Stat(rel); e == nil {
		perm = fi.Mode().Perm()
	}

	tmp, out, err := rootCreateTemp(root, dir)
	if err != nil {
		if realPathAllowedIn(base, abs) {
			return atomicWritePlain(abs, data, perm)
		}
		return err
	}
	_, werr := out.Write(data)
	cerr := out.Close()
	if werr != nil || cerr != nil {
		_ = root.Remove(tmp)
		if werr != nil {
			return werr
		}
		return cerr
	}
	_ = root.Chmod(tmp, perm)
	if err := root.Rename(tmp, rel); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	inheritOwner(abs)
	return nil
}

func siteWriteFileAtomic(abs string, data []byte, perm fs.FileMode) error {
	return siteWriteFileAtomicIn(NginxWebRoot, abs, data, perm)
}

// siteCopyIn 把外部 reader 落到站点内的绝对路径（同样是临时文件 + 改名）。
func siteCopyIn(abs string, src io.Reader, perm fs.FileMode) error {
	return siteCopyInIn(NginxWebRoot, abs, src, perm)
}

func siteCopyInIn(base, abs string, src io.Reader, perm fs.FileMode) error {
	root, err := openRootAt(base)
	if err != nil {
		if realPathAllowedIn(base, abs) {
			return copyInPlain(abs, src, perm)
		}
		return err
	}
	defer root.Close()
	rel, err := relIn(base, abs)
	if err != nil {
		return err
	}
	dir := filepath.Dir(rel)
	if fi, e := root.Stat(rel); e == nil {
		perm = fi.Mode().Perm()
	}

	tmp, out, err := rootCreateTemp(root, dir)
	if err != nil {
		if realPathAllowedIn(base, abs) {
			return copyInPlain(abs, src, perm)
		}
		return err
	}
	_, copyErr := fileCopy(out, src)
	closeErr := out.Close() // 磁盘满时往往 Close 才吐错，必须查
	if copyErr != nil || closeErr != nil {
		_ = root.Remove(tmp)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	_ = root.Chmod(tmp, perm)
	if err := root.Rename(tmp, rel); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	inheritOwner(abs)
	return nil
}

// ---- 兼容兜底：真实路径复核通过后，走普通 os 调用 ----

func atomicWritePlain(abs string, data []byte, perm fs.FileMode) error {
	if fi, e := os.Stat(abs); e == nil {
		perm = fi.Mode().Perm()
	}
	out, err := os.CreateTemp(filepath.Dir(abs), ".sanyi-tmp-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	_, werr := out.Write(data)
	cerr := out.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		if werr != nil {
			return werr
		}
		return cerr
	}
	_ = os.Chmod(tmp, perm)
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	inheritOwner(abs)
	return nil
}

func copyInPlain(abs string, src io.Reader, perm fs.FileMode) error {
	if fi, e := os.Stat(abs); e == nil {
		perm = fi.Mode().Perm()
	}
	out, err := os.CreateTemp(filepath.Dir(abs), ".sanyi-upload-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	_, copyErr := fileCopy(out, src)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	_ = os.Chmod(tmp, perm)
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	inheritOwner(abs)
	return nil
}

// rootCreateTemp 在 root 内的 dir 下建一个随机名临时文件。
func rootCreateTemp(root *os.Root, dir string) (string, *os.File, error) {
	var lastErr error
	for i := 0; i < 5; i++ {
		name := filepath.Join(dir, ".sanyi-tmp-"+randHex(8))
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return name, f, nil
		}
		lastErr = err
	}
	return "", nil, lastErr
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "fallback"
	}
	return hex.EncodeToString(b)
}
