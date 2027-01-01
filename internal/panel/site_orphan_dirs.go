package panel

// /www/wwwroot 下不归面板管的目录
//
// 场景：面板重装、从旧机器搬过网站、手工试建过几个站后来又手工删过目录。
// 台账里没有对应站点，目录却还在：面板一个字都不认它，页面上看不见、备份也不带，
// 就那么在磁盘上占着——用户说"盘越来越满、又找不到是谁占的"，多半是它们。
//
// 为什么不自动删：那可能是用户自己放的东西（旧站源码、上传的包）。只做三件事：
// 列出来（几样、占多大、多少个文件）、点一下能清、清之前把名字和大小摆到眼前。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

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
