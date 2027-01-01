package panel

// 台账里有这个站，磁盘上那个目录却不见了。
//
// 怎么来的：从别家搬机器只搬了台账没搬文件、有人手删了目录、早前版本删站删了目录
// 却没落台账（测试机上就有一例）。后果不是"打不开"这么简单——站是启用的、
// nginx 配置还指着那个路径，访客进来是 404/403；而用户点「网站文件」「备份」
// 只会看到一个说不清的报错，还以为是面板坏了。
//
// 两条路都必须是用户按的，面板不自作主张：
//   - 补一个空目录：立刻能打开（403 是"没文件"，但至少路径在、能往里传）；
//   - 把这个站删掉：目录本来就没有，删除只剩摘配置和台账。
// 文件是找不回来的——补目录只是补个壳，页面上必须写明白，不能让人以为"修好了文件也回来了"。

import (
	"fmt"
	"net/http"
	"os"
)

// siteDirMissing 台账有、目录没有。根目录没填的站也算（那是另一个毛病）。
func siteDirMissing(s Site) bool {
	root := siteDocRoot(s)
	if root == "" {
		return true
	}
	return !dirExists(root)
}

// missingDirSites 目录不在的那些站。给页面提示条和体检用同一本账。
func missingDirSites() []Site {
	storeMu.RLock()
	var sites []Site
	if db != nil {
		sites = append([]Site(nil), db.Sites...)
	}
	storeMu.RUnlock()
	var out []Site
	for _, s := range sites {
		if siteDirMissing(s) {
			out = append(out, s)
		}
	}
	return out
}

// repairDirOwn 按这个站的身份把目录交出去。
// 隔离站按隔离的规矩（属主是它、属组是网页服务器、750 + setgid）；
// 共用身份的站交给 PHP 身份，权限留 755 让网页服务器能读。
// 包级变量：真机上要真改属主，测试里跑不起 chown。
var repairDirOwn = func(site Site, root string) error {
	if siteIsolatedLive(site) {
		return sisoOwnTree(root, site.Name)
	}
	_ = os.Chmod(root, 0o755)
	return chownWebTree(root)
}

// apiSiteRepairDir 给这个站补一个空目录。
//
// 只建壳，不动已有文件：目录在的时候直接说"不用修"，绝不覆盖。
// 属主/属组按这个站的身份来，跟建站时一致，否则补完目录还是打不开、也传不进文件。
func apiSiteRepairDir(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	storeMu.RLock()
	var site Site
	found := false
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			site, found = db.Sites[i], true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		failJSON(w, "站点不存在", 1)
		return
	}
	if !canTouchSite(r, &site) {
		failJSON(w, "这个站点不属于你，不能操作", 1)
		return
	}
	root := siteDocRoot(site)
	if root == "" {
		failJSON(w, "这个站没记根目录，先去「设置」把根目录填上再来修", 1)
		return
	}
	if dirExists(root) {
		okJSON(w, map[string]any{"repaired": false, "root": root,
			"reason": "这个目录在的，不用修"}, "ok")
		return
	}
	// 跟建站、删站排同一队：正在往这个站放东西的时候建目录，会踩在同一个路径上。
	siteCreateMu.Lock()
	defer siteCreateMu.Unlock()
	if err := os.MkdirAll(root, 0o755); err != nil {
		failJSON(w, "建目录没成功："+err.Error(), 1)
		return
	}
	if err := repairDirOwn(site, root); err != nil {
		failJSON(w, "目录建好了，但归属没设对："+firstLine(err.Error()), 1)
		return
	}
	storeMu.Lock()
	db.logOp(sessionOf(r).Username, "补站点目录", site.Name+" "+root)
	db.save()
	storeMu.Unlock()
	okJSON(w, map[string]any{"repaired": true, "root": root}, fmt.Sprintf(
		"%s 的目录补回来了（%s，现在是空的）。文件面板找不回来，把网页传上去就恢复", site.Name, root))
}
