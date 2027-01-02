// 打包/解包工具：标准库 tar.gz，解包带路径穿越防护。
package panel

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// archiveEntry 一个待打包条目：磁盘路径 src，归档内名字 name
type archiveEntry struct {
	src  string
	name string
}

// createTarGz 把条目打成 tar.gz 写到 dst（明文，诊断包这类不敏感的东西用它）
func createTarGz(dst string, entries []archiveEntry) error {
	return createTarGzOpt(dst, entries, false)
}

// createTarGzOpt 同上，但可以选择加密。
//
// 先打成临时文件、再整包加密写进 dst：中途断电最多留一个 .part 垃圾，
// 不会出现"目标文件在那儿、解开却是半截"的情况——那种包最难查，也最容易被当成好包。
func createTarGzOpt(dst string, entries []archiveEntry, encrypt bool) error {
	tmp := dst + ".part"
	f, err := os.Create(tmp) // #nosec G304,G703 -- 归档目标由调用方的站点路径 + 固定后缀拼出
	if err != nil {
		return err
	}
	cleanup := func() { f.Close(); _ = os.Remove(tmp) } // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	total := 0
	for _, e := range entries {
		n, err := addToTar(tw, e)
		if err != nil {
			cleanup()
			return err
		}
		total += n
	}
	// 清单上写了东西、实际一个都没打进去：包里啥也没有，却会被记成"备份成功"。
	// 恢复的时候才发现是空包，那时候已经晚了。
	if total == 0 && len(entries) > 0 {
		cleanup()
		return fmt.Errorf("清单上的东西一个都不在服务器上了（%d 项全缺），这个包会是空的", len(entries))
	}
	if err := tw.Close(); err != nil {
		cleanup()
		return err
	}
	if err := gz.Close(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return err
	}
	if !encrypt {
		return os.Rename(tmp, dst) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
	}
	key, kerr := backupKeyEnsure()
	if kerr != nil {
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return kerr
	}
	in, err := os.Open(tmp) // #nosec G304,G703 -- 刚生成的临时包
	if err != nil {
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304,G703 -- 备份目录 + 本程序生成的文件名
	if err != nil {
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return err
	}
	enc, err := newBackupEncWriter(out, key)
	if err != nil {
		out.Close()
		_ = os.Remove(dst) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return err
	}
	if _, err := io.Copy(enc, in); err != nil {
		out.Close()
		_ = os.Remove(dst) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return fmt.Errorf("加密写盘失败（磁盘满了？）：%w", err)
	}
	if err := enc.Close(); err != nil {
		out.Close()
		_ = os.Remove(dst) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		_ = os.Remove(tmp) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
		return err
	}
	_ = os.Chmod(dst, 0o600) // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
	return os.Remove(tmp)    // #nosec G703 -- dst/tmp 是备份目录 + 面板自己生成的文件名，名字来自站点台账
}

// addToTar 把一个条目写进包里；返回 1 表示这条真在磁盘上、0 表示它本来就不在。
//
// 两种错要分开：条目不存在是"本来就没有"（自选备份会点名一些可选路径，跳过是原意）；
// 读不了（权限、IO 错）不是"没有"——照旧跳过，包照样生成、包里少东西，
// 页面还写着备份成功，等真要恢复才发现缺的还是缺。
func addToTar(tw *tar.Writer, e archiveEntry) (int, error) {
	info, err := os.Lstat(e.src)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("读不了 %s：%w", e.src, err)
	}
	// 软链接：只存链接本身，不顺着指出去
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(e.src)
		if err != nil {
			return 0, err
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return 0, err
		}
		hdr.Name = e.name
		if err := tw.WriteHeader(hdr); err != nil {
			return 0, err
		}
		return 1, nil
	}
	if !info.IsDir() {
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return 0, err
		}
		hdr.Name = e.name
		if err := tw.WriteHeader(hdr); err != nil {
			return 0, err
		}
		in, err := os.Open(e.src) // #nosec G304 -- 归档条目由调用方的站点路径拼出，已过 safePath
		if err != nil {
			return 0, err
		}
		_, err = io.Copy(tw, in)
		in.Close()
		return 1, err
	}
	err = filepath.WalkDir(e.src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// 遍历到一半文件被删了：不算错；读不了才是错
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		// rel 相对目录自身：根条目是 "."，拼回 e.name 不重复
		rel, err := filepath.Rel(e.src, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(filepath.Join(e.name, rel))
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if d.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		// #nosec G122,G304 -- 遍历根由调用方给出，条目名来自 ReadDir，拿到的绝对路径已过 safePath 校验
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, in)
		in.Close()
		return err
	})
	if err != nil {
		return 0, err
	}
	return 1, nil
}

// 超过这个数多半是异常包（或压缩炸弹），先拦下来再说。
// 抽成变量是为了测试能把阈值临时调小，造出"文件太多"的现场。
var maxArchiveEntries = 200000

// archiveFootprint 只读地过一遍包，算出"解开后总共多大、有多少个条目"。
// 不写盘，纯粹为了在动手前知道这一包要占多大地方——
// 拿自己的大备份往小磁盘上恢复，是会把盘写满、连面板一起带死的。
func archiveFootprint(archive string) (int64, int, error) {
	// 加密过的备份包要先解开再数；明文包原样放过。
	f, err := openBackupPlain(archive)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, fmt.Errorf("备份包格式不对")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	count := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, fmt.Errorf("备份包读不完整")
		}
		count++
		if count > maxArchiveEntries {
			return total, count, fmt.Errorf("这个包里有超过 %d 个文件，不像是正常备份，已停止", maxArchiveEntries)
		}
		if hdr.Size > 0 {
			total += hdr.Size
			if total < 0 { // 溢出兜底：算不准就当作无限大
				total = 1 << 62
			}
		}
	}
	return total, count, nil
}

// checkArchiveFits 动手前先算账：这包解开要多少地方，目标盘还剩多少。
// 宁可一句话拒绝，也不要解到一半把盘写满——那时候面板自己也写不了数据了。
func checkArchiveFits(archive, destRoot string) error {
	total, count, err := archiveFootprint(archive)
	if err != nil {
		return err
	}
	if total <= 0 {
		return nil // 只有目录条目或者空包，没什么可算的
	}
	free := freeBytesAt(destRoot)
	if free <= 0 {
		return nil // 空间查不出来就别拦着，后面写失败会报错
	}
	// 留一成余量：解压过程中系统自己也在写日志。
	if total > free*9/10 {
		return fmt.Errorf("这个包解开要占 %s，可目标盘只剩 %s（里面还有 %d 个文件）。"+
			"先腾出空间再来，这次一个文件都没动", humanSize(total), humanSize(free), count)
	}
	return nil
}

// skipLinks 为 true 时，包里的软链接一个都不落盘（搬迁用）。
//
// 为什么搬迁要跳：包是外人给的，里面塞一个 foo -> /etc/shadow，
// 落盘之后 nginx 默认会把目标内容原样吐到公网上。自己打的备份包则要保留，
// 软的链接也是站点的一部分（wp-content/cache 之类）。
//
// 跳过而不是整包拒绝：从别的面板搬来的站经常带几个无害的软链接，整包拒了用户就卡死在这，
// 而且他也不知道怎么改包。跳过了顶多少一个链接，站照样能跑。
func extractTarGz(archive, destRoot string, skipLinks bool) (skipped int, err error) {
	if err := checkArchiveFits(archive, destRoot); err != nil {
		return 0, err
	}
	// 加密过的备份包在这里自动解开；明文老包、用户上传的普通包原样放过。
	f, err := openBackupPlain(archive)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("备份包格式不对")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	rootAbs, err := filepath.Abs(destRoot)
	if err != nil {
		return 0, err
	}
	// 解压根的真实路径：目标目录自己可能就是软链接（/www 指到 /data/www），
	// 拿真实路径当基准，后面比父目录时才不会把自己判成越界。
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootReal = rootAbs
	}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return skipped, fmt.Errorf("备份包读不完整")
		}
		// 名字清洗：不许绝对路径、不许 ..
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "../") {
			return skipped, fmt.Errorf("备份包里有越界路径，已停止")
		}
		target := filepath.Join(rootAbs, name)
		targetAbs, err := filepath.Abs(target)
		if err != nil {
			return skipped, err
		}
		if !isWithin(rootAbs, targetAbs) {
			return skipped, fmt.Errorf("备份包里有越界路径，已停止")
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, safeTarMode(hdr.Mode)); err != nil {
				return skipped, err
			}
		case tar.TypeSymlink:
			if skipLinks {
				skipped++
				continue
			}
			link := hdr.Linkname
			if filepath.IsAbs(link) || strings.Contains(link, "..") {
				return skipped, fmt.Errorf("备份包里有越界链接，已停止")
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Remove(target)
			if err := os.Symlink(link, target); err != nil {
				return skipped, err
			}
			// 链接落盘后再验一次最终指向：它可能指到目标目录里另一个链接上，串到界外。
			// 悬空链接 EvalSymlinks 会报错，那种链接本身写不了东西，留给后面的父目录检查兜住。
			if resolved, e := filepath.EvalSymlinks(target); e == nil && !isWithin(rootReal, resolved) {
				_ = os.Remove(target)
				return skipped, fmt.Errorf("备份包里有越界链接，已停止")
			}
		default:
			parent := filepath.Dir(target)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return skipped, err
			}
			// 父目录可能是包里先落下的软链接，也可能是解包前就躺在目标目录里的旧链接。
			// 只按名字判 isWithin 挡不住"链接指到界外、再往链接底下写文件"，
			// 所以把父目录的真实路径也算一遍。
			realParent, err := filepath.EvalSymlinks(parent)
			if err != nil {
				return skipped, err
			}
			if !isWithin(rootReal, realParent) {
				return skipped, fmt.Errorf("备份包里有越界路径，已停止")
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, // #nosec G304 -- target 已通过 isWithin 判定在解压根内
				safeTarMode(hdr.Mode))
			if err != nil {
				return skipped, err
			}
			if _, err := io.Copy(out, tr); err != nil { // #nosec G110 -- 解压前已由 checkArchiveFits 预估并比对磁盘剩余空间，tar 头声明的长度也限制了单文件读取
				out.Close()
				return skipped, err
			}
			out.Close()
		}
	}
	return skipped, nil
}

func isWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// safeTarMode tar 头里的 mode 是包作者写的，不是我们定的：可以从八进制里塞进
// setuid/setgid/sticky 那几位（4000/2000/1000）。解包是 root 在跑，照着建出来的
// 就是一个 setuid root 的可执行文件——等于往服务器上留了个提权后门。
// 所以只取 9 位权限，其它位一律抹掉。
func safeTarMode(m int64) os.FileMode {
	return os.FileMode(m) & os.ModePerm
}
