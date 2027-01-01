package panel

import (
	"os"
	"path/filepath"
	"strings"
)

// trimQuotes 去掉 nginx 配置里可能存在的引号：root "/www/x"; 是合法写法。
func trimQuotes(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

// copyNoSymlink 拷一棵目录树，软链接一律跳过。
//
// 为什么不能保留：备份包是外人给的。里面塞一个 foo -> /etc/shadow，
// 导入后 nginx 的 disable_symlinks 默认是 off，访问 /foo 就把系统密码文件
// 吐到公网上了。正常的网站备份几乎不用软链接，跳过对用户没影响。
// 设备文件、管道、socket 同理，一个都不拷。
func copyNoSymlink(src, dst string) (skipped int, err error) {
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(src, path)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode()&os.ModeSymlink != 0:
			skipped++
			return nil
		case !info.Mode().IsRegular():
			return nil
		default:
			return copyFile(path, target, info.Mode().Perm())
		}
	})
	return
}

// parseWpConfig 从 wp-config.php 里抠出库名、账号、密码。
// 抠不出来就当没有，不猜——猜错了写进台账，用户以后排错会更难。
func parseWpConfig(raw []byte) (name, user, pass string) {
	for _, m := range wpDBRe.FindAllSubmatch(raw, -1) {
		k := strings.ToUpper(string(m[1]))
		v := string(m[2])
		switch k {
		case "NAME":
			name = v
		case "USER":
			user = v
		case "PASSWORD":
			pass = v
		}
	}
	return name, user, pass
}

// fileHasPHP 目录里有没有 .php 文件（只看一层，够判断了）。
func fileHasPHP(root string) bool {
	if dirHasPHP(root) {
		return true
	}
	// 框架站（Laravel、ThinkPHP）入口全在 public 里，根上只有目录。
	// 只看根这一层会把 PHP 站判成静态站，配置里就不接 fastcgi，
	// 结果 index.php 被当普通文件下载。这里再往下一层看一眼。
	ents, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	seen := 0
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		seen++
		if seen > 200 {
			break
		}
		if dirHasPHP(filepath.Join(root, e.Name())) {
			return true
		}
	}
	return false
}

func dirHasPHP(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".php") {
			return true
		}
	}
	return false
}

// uniqList 去重并保序：用户在页面上点两下同一个站，不能导两遍。
func uniqList(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func indentText(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			lines[i] = ""
			continue
		}
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
