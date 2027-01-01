package panel

// 系统 nginx 目录里那些"改名停用"的旧配置（xxx.conf.off-20261217-091832、xxx.conf.disabled）。
//
// 面板自己不加载它们，但用户打开这个目录一看，一堆看不懂的文件躺在里面，
// 又不敢删——删错一个站就没了。这里给一个"收拾一下"的入口：整批挪到子目录里存着，
// conf.d 根目录清清爽爽，真要找回还能在原机器上找到。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// nginxOldConfItem 一条旧配置备份。
type nginxOldConfItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	When string `json:"when"`
}

// isOldNginxConf 判断是不是"已经被改名停用"的配置。
// 一定要和真正加载的 *.conf 区分开：能匹配上 include 的文件，一个都不能动。
func isOldNginxConf(name string) bool {
	switch {
	case strings.Contains(name, ".conf.off-"):
		return true
	case strings.HasSuffix(name, ".conf.disabled"):
		return true
	case strings.HasSuffix(name, ".conf.sanyi-prev"):
		return true
	}
	return false
}

// scanNginxOldConfs 列出 conf.d 里停用的旧配置。读不到目录就当没有，不报错。
func scanNginxOldConfs() []nginxOldConfItem {
	dir := systemNginxConfDirFn()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := []nginxOldConfItem{}
	for _, e := range entries {
		if e.IsDir() || !isOldNginxConf(e.Name()) {
			continue
		}
		it := nginxOldConfItem{Name: e.Name()}
		if fi, ierr := e.Info(); ierr == nil {
			it.Size = fi.Size()
			it.When = fi.ModTime().Format("2006-01-02 15:04")
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// cleanNginxOldConfs 把停用的旧配置整批挪进 conf.d/.sanyi-old-confs/<时间>/。
// 挪而不是删：万一哪天要找回某个站的老配置，还能在这台机器上翻到。
func cleanNginxOldConfs() (moved int, kept string, err error) {
	items := scanNginxOldConfs()
	if len(items) == 0 {
		return 0, "", nil
	}
	kept = ".sanyi-old-confs/" + time.Now().Format("20060102-150405")
	dstDir := filepath.Join(systemNginxConfDirFn(), kept)
	if _, code, cerr := runRoot("mkdir", []string{"-p", dstDir}, nginxOpTimeout); cerr != nil || code != 0 {
		return 0, "", fmt.Errorf("备份目录建不出来，检查一下面板有没有 root 权限")
	}
	for _, it := range items {
		src := filepath.Join(systemNginxConfDirFn(), it.Name)
		dst := filepath.Join(dstDir, it.Name)
		if _, code, merr := runRoot("mv", []string{"-f", src, dst}, nginxOpTimeout); merr != nil || code != 0 {
			continue
		}
		moved++
	}
	if moved == 0 {
		return 0, "", fmt.Errorf("一个都没挪动，看看面板有没有 root 权限")
	}
	return moved, kept, nil
}

// apiNginxOldConfsList 看看 conf.d 里攒了多少停用的旧配置。
func apiNginxOldConfsList(w http.ResponseWriter, r *http.Request) {
	items := scanNginxOldConfs()
	var total int64
	for _, it := range items {
		total += it.Size
	}
	okJSON(w, map[string]any{"items": items, "count": len(items), "total_size": total}, "ok")
}

// apiNginxOldConfsClean 整批挪进 conf.d/.sanyi-old-confs/<时间>/。
func apiNginxOldConfsClean(w http.ResponseWriter, r *http.Request) {
	moved, kept, err := cleanNginxOldConfs()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	if moved == 0 {
		okJSON(w, nil, "现在没有要收拾的旧配置")
		return
	}
	db.logOp(sessionOf(r).Username, "整理nginx旧配置", kept)
	okJSON(w, nil, fmt.Sprintf("收好了 %d 个旧配置，挪到了 conf.d/%s 里。站点配置一个都没动，想找回来在那目录里。", moved, kept))
}
