package panel

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// aiSiteParent 站点目录的父目录。临时区必须跟它在同一个文件系统上。
func aiSiteParent(site Site) string { return filepath.Dir(site.RootPath) }

func aiRandDirName(prefix string) string { return prefix + randHex(8) }

// aiCopyTree 把 src 整个复制到 dst（dst 必须不存在），保留权限位。
func aiCopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		if !info.Mode().IsRegular() {
			// 站点里原有的软链接不复制：发布后的站点只该有普通文件
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		// 遍历的是站点目录自己，且上面刚跳过软链接，树里不会指到别处去。
		in, oerr := os.Open(p) // #nosec G304,G122 -- 路径来自站点自身的遍历，软链接已跳过
		if oerr != nil {
			return oerr
		}
		out, cerr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()) // #nosec G304 -- 目标在同盘临时区
		if cerr != nil {
			_ = in.Close()
			return cerr
		}
		_, cpErr := io.Copy(out, in)
		clErr := out.Close()
		_ = in.Close()
		if cpErr != nil {
			return cpErr
		}
		if clErr != nil {
			return clErr
		}
		inheritOwner(target)
		return nil
	})
}

// aiPurgeSiteArtifacts 站点被删掉时，把 AI 发布留下的东西一起收走：
// 回滚备份目录（.sanyi-rb-*）和它们的记录。
// 不清的后果很实在：站点父目录里堆着一串看不见的备份目录，磁盘只涨不降，
// 用户在面板上也找不到任何入口去删它们。
func aiPurgeSiteArtifacts(site Site) int {
	if site.RootPath == "" {
		return 0
	}
	parent := aiSiteParent(site)
	dropped := aiRollbacks.dropSite(site.ID)
	for _, e := range dropped {
		if strings.TrimSpace(e.Dir) == "" {
			continue
		}
		_ = os.RemoveAll(parent2(parent, e.Dir))
	}
	return len(dropped)
}

// aiNormalizeTree 把整棵树的权限和属主改成「网站目录该有的样子」：
// 目录 0755、文件 0644（原来带执行位的保留 0755），属主跟着参照目录走。
//
// 为什么非要有这一步：新树是从解包目录复制过来的，而解包目录是 0700
// （临时区必须隔离，否则别的站、别的用户能顺着它翻文件）。复制时把 0700
// 带到了站点根目录上，root 看着能读，可 nginx 是另一个用户，进目录就被
// 拦住了 —— 真机上线那一刻的表现就是「换上去打不开」，本机验证报 404。
//
// 本机测不出来：本机 nginx 面板是同一个用户，0700 照样进得去。
// 所以这里不靠模式推断，直接把权限归一，谁都别猜。
func aiNormalizeTree(root, ref string) error {
	// 属主参照：优先照老站点目录来，老站不在（第一次发布、空站）就照父目录。
	uid, gid := -1, -1
	for _, cand := range []string{ref, filepath.Dir(ref)} {
		fi, err := os.Stat(cand)
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
			break
		}
	}
	// 非 root 跑面板时改不了属主，也不该改：此时面板和 nginx 通常是同一个用户。
	canChown := uid >= 0 && os.Geteuid() == 0

	var firstErr error
	keep := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			keep(err)
			return nil
		}
		// 这里遍历的是我们自己刚在临时区建出来的新树（还没上线），
		// WalkDir 不跟软链接，树里也没有链接——不存在借链接跳到别处的问题。
		if canChown {
			keep(os.Lchown(p, uid, gid)) // #nosec G122 -- 新树是自己的，且不含软链接
		}
		mode := os.FileMode(0o644)
		if d.IsDir() {
			mode = 0o755
		} else if fi, ierr := d.Info(); ierr == nil && fi.Mode().Perm()&0o111 != 0 {
			mode = 0o755
		}
		keep(os.Chmod(p, mode)) // #nosec G122 -- 同上：改的是自己刚建出来的新树
		return nil
	})
	return firstErr
}

func aiDirStats(root string) (int, int64) {
	var files int
	var bytes int64
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			files++
			bytes += info.Size()
		}
		return nil
	})
	return files, bytes
}

// aiVerifyHook 测试里可以替换。默认真的去连本机 nginx。
var aiVerifyHook = aiVerifySiteLocal

// aiVerifySiteLocal 只访问本机，不解析域名、不跟跳转。
// HTTPS 站必须带正确 SNI，否则 nginx 会回落到默认站，把正常发布判成失败。
func aiVerifySiteLocal(site Site, indexPath string) error {
	want, err := aiSHA256File(indexPath)
	if err != nil {
		return fmt.Errorf("读不了新首页：%v", err)
	}
	port := sitePortOf(site)
	host := strings.TrimSpace(site.Domain)
	if host == "" {
		host = "localhost"
	}
	scheme := "http"
	if port == 443 {
		scheme = "https"
	}
	addr := net.JoinHostPort("127.0.0.1", itoa(port))

	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // 不跟跳转
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				// 只做“本机页面是否换成功”的判定，证书是否有效是 SSL 那边的事，
				// 不该让部署因为证书过期而回滚。
				InsecureSkipVerify: true, // #nosec G402 -- 仅本机回环验证，不承载用户流量
				ServerName:         host,
			},
			DisableKeepAlives: true,
		},
	}
	get := func(path string) (*http.Response, []byte, error) {
		req, rerr := http.NewRequest(http.MethodGet, scheme+"://"+addr+path, nil)
		if rerr != nil {
			return nil, nil, rerr
		}
		req.Host = host
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Cache-Control", "no-cache")
		resp, derr := client.Do(req)
		if derr != nil {
			return nil, nil, derr
		}
		body, berr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if berr != nil {
			return nil, nil, berr
		}
		return resp, body, nil
	}

	resp, body, err := get("/index.html")
	if err != nil {
		return fmt.Errorf("换上去之后这个站打不开（%s 连不上）：%v", addr, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("打开这个站的首页返回 %d，不是正常页面", resp.StatusCode)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("打开首页看到的不是刚传上去那份（可能被缓存了，或者落到别的站去了）")
	}
	resp2, _, err := get("/")
	if err != nil {
		return fmt.Errorf("这个站的根地址打不开：%v", err)
	}
	if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
		return fmt.Errorf("从根地址打开这个站返回 %d，不是正常页面", resp2.StatusCode)
	}
	return nil
}
