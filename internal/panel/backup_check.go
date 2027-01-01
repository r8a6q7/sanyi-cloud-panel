// 备份包体检（页面上叫「试恢复」）：只读地过一遍包，先说清楚"这份包恢复出来是什么样"，再让人决定要不要动手。
//
// 为什么要有这一步：恢复是整站往回倒，倒错了虽然留了快照也够折腾。用户手上多半不止一份包，
// 有的来自旧版本、有的当初只勾了一个站、有的传到一半断了，光看文件名和大小分不出来。
// 点一下体检：不解压、不落盘、不动任何文件，只顺着 tar 头数一遍，把结论说成人话。
package panel

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// backupCheckResult 一次体检的结论。字段直接给前端用。
type backupCheckResult struct {
	ID          int      `json:"id"`
	Filename    string   `json:"filename"`
	Kind        string   `json:"kind"`      // full / selective / unknown
	KindText    string   `json:"kind_text"` // 人话：全量包 / 自选包 / 认不出
	Encrypted   bool     `json:"encrypted"`
	Entries     int      `json:"entries"`
	Files       int      `json:"files"`
	Dirs        int      `json:"dirs"`
	Links       int      `json:"links"`
	Bytes       int64    `json:"bytes"`
	BytesText   string   `json:"bytes_text"`
	Sites       []string `json:"sites"`
	Databases   []string `json:"databases"`
	Apps        []string `json:"apps"`
	Confs       int      `json:"confs"`
	CertKeys    int      `json:"cert_keys"`
	HasStore    bool     `json:"has_store"`
	HasManifest bool     `json:"has_manifest"`
	Free        int64    `json:"free"`
	FreeText    string   `json:"free_text"`
	Verdict     string   `json:"verdict"` // ok / warn / bad
	Text        string   `json:"text"`    // 一句话结论
	Notes       []string `json:"notes"`   // 恢复会发生什么、要注意什么

	// fileNames 包里 files/ 下那一层的目录名，还没归类（站点 or 应用）。
	fileNames []string
}

// addUnique 往名单里加，重复的不加。
func addUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// analyzeBackupPackage 只读过一遍备份包，得出结论。
// 加密包在这里自动解开（openBackupPlain 负责）；钥匙不对、包坏了都返回人话错误。
func analyzeBackupPackage(path string) (*backupCheckResult, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("备份文件读不到：%s", filepath.Base(path))
	}
	res := &backupCheckResult{
		Filename:  filepath.Base(path),
		Encrypted: backupFileEncrypted(path),
		Sites:     []string{},
		Databases: []string{},
		Apps:      []string{},
	}
	res.Free = freeBytesAt(NginxWebRoot)
	res.FreeText = humanSize(res.Free)

	f, err := openBackupPlain(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		res.Verdict = "bad"
		// 加密包和明文包要分开说：加密包走到这里打不开，基本只有一个原因——
		// 包只传了一半，第一块密文都不完整。这时候说"开头不是压缩格式"，
		// 用户会以为自己拿错了文件，跑去重新找，其实只是没传完。
		if backupFileEncrypted(path) {
			res.Text = "这份加密包解到一半就断了（文件不完整），多半是下载或拷贝的时候没传完"
		} else {
			res.Text = "这份包开头不是正常的压缩格式，多半是传坏了或者根本不是备份包，恢复不了"
		}
		return res, nil
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	broken := ""
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			broken = "包读到一半断了，这份包不完整（下载或拷贝的时候没传完）"
			break
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "../") {
			res.Verdict = "bad"
			res.Text = "包里有越界路径（想写到网站目录外面去），这种包不能恢复"
			return res, nil
		}
		res.Entries++
		if res.Entries > maxArchiveEntries {
			res.Verdict = "bad"
			res.Text = fmt.Sprintf("这个包里有超过 %d 个条目，不像是正常备份，先别恢复", maxArchiveEntries)
			return res, nil
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			res.Dirs++
		case tar.TypeSymlink:
			res.Links++
		default:
			res.Files++
			if hdr.Size > 0 {
				res.Bytes += hdr.Size
				if res.Bytes < 0 {
					res.Bytes = 1 << 62
				}
			}
		}

		// 认结构：files/<站名>/…、sql/<库名>.sql、nginx/<站名>.conf、ssl/<域名>.key、store/store.json
		switch {
		case strings.HasPrefix(name, "files/"):
			rest := strings.TrimPrefix(name, "files/")
			if i := strings.IndexByte(rest, '/'); i > 0 {
				// 先都记下来，到底是站点还是应用要等清单说话——
				// 站点名也可以叫 app-xxx，光看前缀分不出来。
				res.fileNames = addUnique(res.fileNames, rest[:i])
			}
		case strings.HasPrefix(name, "sql/") && strings.HasSuffix(name, ".sql"):
			dbName := strings.TrimSuffix(strings.TrimPrefix(name, "sql/"), ".sql")
			if dbName != "" {
				res.Databases = addUnique(res.Databases, dbName)
			}
		case strings.HasPrefix(name, "nginx/") && strings.HasSuffix(name, ".conf"):
			res.Confs++
		case strings.HasPrefix(name, "ssl/") && strings.HasSuffix(name, ".key"):
			res.CertKeys++
		case name == "store/store.json":
			res.HasStore = true
		case name == "manifest.json":
			res.HasManifest = true
		}
	}
	sort.Strings(res.Databases)
	res.BytesText = humanSize(res.Bytes)

	// files/ 下那一层到底是站点还是应用，有清单就以清单为准；没清单（老包）一律当站点。
	if sites, apps, ok := manifestNamesFromPackage(path); ok {
		// 应用目录在包里叫 app-<名字>，先从"可能是站点"的名单里摘出去
		appDirs := map[string]bool{}
		for _, a := range apps {
			appDirs[appPackDir(a)] = true
			res.Apps = addUnique(res.Apps, a)
		}
		if len(sites) == 0 {
			// 清单里没有站点段（老包，或者只写了 kind 的包）：退回按目录名数，
			// 这是加应用之前的数法，老包不能因为新逻辑变成"0 个站点"
			for _, n := range res.fileNames {
				if !appDirs[n] {
					res.Sites = addUnique(res.Sites, n)
				}
			}
		} else {
			siteSet := map[string]bool{}
			for _, n := range sites {
				siteSet[n] = true
			}
			for _, n := range res.fileNames {
				if siteSet[n] {
					res.Sites = addUnique(res.Sites, n)
				}
			}
		}
	} else {
		for _, n := range res.fileNames {
			res.Sites = addUnique(res.Sites, n)
		}
	}
	sort.Strings(res.Sites)
	sort.Strings(res.Apps)

	switch {
	case res.HasStore:
		res.Kind, res.KindText = "full", "全量包（含面板台账）"
	case res.HasManifest:
		res.Kind, res.KindText = "selective", "自选包（只动包里那几个站和库）"
	default:
		res.Kind, res.KindText = "unknown", "认不出结构的老包"
	}

	// 空包、断包直接判死
	if broken != "" {
		res.Verdict = "bad"
		res.Text = broken
		return res, nil
	}
	if res.Files == 0 && res.Dirs == 0 {
		res.Verdict = "bad"
		res.Text = "这份包里一个文件都没有，恢复它等于把现在的文件清空，别恢复"
		return res, nil
	}

	// 恢复要占多少地方，先算清楚
	if res.Bytes > 0 && res.Free > 0 && res.Bytes > res.Free*9/10 {
		res.Verdict = "bad"
		res.Text = fmt.Sprintf("解开要占 %s，可网站所在的盘只剩 %s，现在恢复会写到一半没地方（一个文件都还没动）",
			res.BytesText, res.FreeText)
		res.Notes = append(res.Notes, "先腾出空间（清回收站、删旧备份），再来恢复")
		return res, nil
	}

	warn := false
	if res.Links > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("包里有 %d 个软链接，恢复时会照原样建回来", res.Links))
	}
	if res.Kind == "full" {
		res.Notes = append(res.Notes, "全量包：恢复会把面板台账（站点列表、账号、设置）一起换回备份时的样子；恢复前会自动留一份「恢复前快照」")
	} else if res.Kind == "selective" {
		res.Notes = append(res.Notes, "自选包不含面板台账：站还在这台机上就就地盖回去（旧文件进回收站），站没了才按清单新建；台账一个字段都不动")
	} else {
		warn = true
		res.Notes = append(res.Notes, "认不出清单（没有 manifest.json，多半是旧版本做的包）：恢复后要自己核对站点、证书是不是都回来了")
	}
	if len(res.Sites) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("会动 %d 个站点目录：%s（同名的先挪进回收站）", len(res.Sites), strings.Join(res.Sites, "、")))
	}
	if len(res.Databases) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("带 %d 个库的 SQL：%s", len(res.Databases), strings.Join(res.Databases, "、")))
	}
	if len(res.Apps) > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("带 %d 个应用的台账：%s（恢复时重建反代配置和守护服务，守护服务的内存上限按这台机器重算）", len(res.Apps), strings.Join(res.Apps, "、")))
	}
	// 没带 nginx 配置这一条，只对「包里真有站点」的包有意义。
	// 真机验出来的（2026-12-29）：只勾了一个应用、没勾站点的包，体检结果也弹这句
	// 「站点绑定还得手动对一下」，还标成黄灯——可包里根本没有站点，应用那一套
	// 反代配置是恢复时按台账重新生成的，用户照着这句话去手动对，纯属白折腾。
	if res.Confs == 0 && res.Kind != "unknown" && len(res.Sites) > 0 {
		warn = true
		res.Notes = append(res.Notes, "包里没带 nginx 配置：恢复时按面板现在的记录重新生成，站点用的是哪个域名、哪个端口，以面板记录为准")
	}
	if res.CertKeys > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("包里有 %d 个证书私钥（.key）：这份包别外发，恢复后原证书直接能用", res.CertKeys))
	}
	if res.Encrypted {
		res.Notes = append(res.Notes, "这是加密包，本机钥匙对得上（解开了才数得出上面这些数）")
	}

	if warn {
		res.Verdict = "warn"
		res.Text = fmt.Sprintf("能恢复，但有要注意的地方：%d 个文件、解开占 %s，%d 个站点、%d 个库%s",
			res.Files, res.BytesText, len(res.Sites), len(res.Databases), appCountText(res.Apps))
		return res, nil
	}
	res.Verdict = "ok"
	res.Text = fmt.Sprintf("这份包能恢复：%d 个文件、解开占 %s，带 %d 个站点、%d 个库%s%s",
		res.Files, res.BytesText, len(res.Sites), len(res.Databases), appCountText(res.Apps),
		ternaryStr(res.Encrypted, "，加密包且钥匙对得上", ""))
	return res, nil
}

func ternaryStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// apiBackupCheck 体检一份备份（试恢复）。只读，不动文件、不改台账。
func apiBackupCheck(w http.ResponseWriter, r *http.Request) {
	// 体检要把整包顺着读一遍，跟备份/恢复错开，别抢盘
	if msg := beginHeavy(); msg != "" {
		failCode(w, codeStateConflict, msg)
		return
	}
	defer releaseHeavy()
	id := pathID(r, "id")
	// 只读一份快照出来，别攥着台账指针去跑几秒的解包：
	// 这条路径自己管锁，后面写回结论时会单独拿写锁。
	var item BackupItem
	have := false
	storeMu.RLock()
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			item = db.Backups[i]
			have = true
			break
		}
	}
	storeMu.RUnlock()
	if !have {
		failJSON(w, "没有这条备份", 1)
		return
	}
	if item.Kind == "dbexport" {
		failJSON(w, "这是数据库导出的 .sql，不是整站包：恢复请用 phpMyAdmin 导入，或者命令行 source，面板的「试恢复」看不了它", 1)
		return
	}
	archive, okName := backupArchivePath(item.Filename)
	if !okName {
		failJSON(w, "这条备份的记录里文件名不对劲（可能是旧包恢复带进来的），为防读到备份目录以外的东西，这次不体检。清理掉这条记录即可", 1)
		return
	}
	if _, err := os.Lstat(archive); err != nil {
		failJSON(w, "备份文件已经不在了（可能被清过），列表上这条点删除就行", 1)
		return
	}
	// 「恢复前快照」不是整站包：它只有台账 + 面板站点配置，没有 manifest.json。
	// 用整站包那套体检去看它，会得出"认不出清单，多半是旧版包"这种驴唇不对马嘴的结论，
	// 用户看了以为这份退路是坏的。所以单独按快照的标准判。
	if item.Kind == preRestoreKind {
		vs, vmsg := verifyPreRestoreSnapshot(archive)
		res := &backupCheckResult{
			ID:        item.ID,
			Filename:  item.Filename,
			Kind:      preRestoreKind,
			KindText:  "恢复前快照",
			HasStore:  true,
			Verdict:   "ok",
			Text:      "这是「恢复前快照」：台账加面板站点配置，能解开",
			Encrypted: backupFileEncrypted(archive),
		}
		res.Notes = append(res.Notes, "它不是整站包：网站文件在回收站里。恢复它只把台账和站点配置倒回恢复前那一刻，网站文件得自己去回收站取")
		if vs != backupVerifyOK {
			res.Verdict = "bad"
			res.Text = vmsg
		}
		writeBackVerifyResult(item.ID, res.Verdict == "bad", strings.TrimSpace(res.Text))
		okJSON(w, res, res.Text)
		return
	}

	res, err := analyzeBackupPackage(archive)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	res.ID = item.ID
	// 结论写回台账：验过一次就记下来，列表上「没验过」变成「能解开 / 打不开」。
	// 老包一键验完也走这条路——平时没人会主动去验，验完再不记，等于白验。
	// 写回只是改一行 + 落盘，单独拿一下写锁，不跟刚才几秒的解包绑在一起。
	writeBackVerifyResult(item.ID, res.Verdict == "bad", strings.TrimSpace(res.Text))
	okJSON(w, res, res.Text)
}

// writeBackVerifyResult 把"验过一次"的结论记进台账。
// 平时没人会主动去验，验完再不记，等于白验。
func writeBackVerifyResult(id int, bad bool, msg string) {
	vstate, vmsg := backupVerifyOK, ""
	if bad {
		vstate, vmsg = backupVerifyBad, msg
	}
	storeMu.Lock()
	for i := range db.Backups {
		if db.Backups[i].ID == id {
			db.Backups[i].VerifyState = vstate
			db.Backups[i].VerifyMsg = vmsg
			db.Backups[i].VerifiedAt = now()
			break
		}
	}
	db.save()
	storeMu.Unlock()
}

// appCountText "、N 个应用" 这种后缀，没有应用就不提。
func appCountText(apps []string) string {
	if len(apps) == 0 {
		return ""
	}
	return fmt.Sprintf("、%d 个应用", len(apps))
}

// manifestNamesFromPackage 为了分站点和应用，再读一遍包，只挑 manifest.json。
// 体检本来就要把包整个读一遍，这里多读一遍的代价能接受：分不清站点和应用，
// 结论里说"3 个站点"就会把应用也算进去，用户看了对不上数。
func manifestNamesFromPackage(path string) (sites, apps []string, ok bool) {
	f, err := openBackupPlain(path)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, false
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err != nil {
			return nil, nil, false
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if name != "manifest.json" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(tr, 8<<20))
		if rerr != nil {
			return nil, nil, false
		}
		var man backupManifest
		if uerr := json.Unmarshal(raw, &man); uerr != nil {
			return nil, nil, false
		}
		for _, x := range man.Sites {
			sites = append(sites, x.Name)
		}
		for _, x := range man.Apps {
			apps = append(apps, x.Name)
		}
		return sites, apps, true
	}
}
