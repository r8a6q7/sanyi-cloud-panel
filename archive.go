// 打包/解包工具：标准库 tar.gz，解包带路径穿越防护。
package main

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

// createTarGz 把条目打成 tar.gz 写到 dst
func createTarGz(dst string, entries []archiveEntry) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	for _, e := range entries {
		if err := addToTar(tw, e); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return nil
}

func addToTar(tw *tar.Writer, e archiveEntry) error {
	info, err := os.Lstat(e.src)
	if err != nil {
		// 条目不存在就跳过，不因为一个文件失败整包作废
		return nil
	}
	// 软链接：只存链接本身，不顺着指出去
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(e.src)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = e.name
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		return nil
	}
	if !info.IsDir() {
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = e.name
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		in, err := os.Open(e.src)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, in)
		in.Close()
		return err
	}
	return filepath.WalkDir(e.src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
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
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, in)
		in.Close()
		return err
	})
}

// extractTarGz 解包到 destRoot，任何条目想指出去都拒绝（tar slip）
func extractTarGz(archive, destRoot string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("备份包格式不对")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	rootAbs, err := filepath.Abs(destRoot)
	if err != nil {
		return err
	}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("备份包读不完整")
		}
		// 名字清洗：不许绝对路径、不许 ..
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "../") {
			return fmt.Errorf("备份包里有越界路径，已停止")
		}
		target := filepath.Join(rootAbs, name)
		targetAbs, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		if !isWithin(rootAbs, targetAbs) {
			return fmt.Errorf("备份包里有越界路径，已停止")
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
		case tar.TypeSymlink:
			link := hdr.Linkname
			if filepath.IsAbs(link) || strings.Contains(link, "..") {
				return fmt.Errorf("备份包里有越界链接，已停止")
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Remove(target)
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		default:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC,
				os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		}
	}
	return nil
}

func isWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}
