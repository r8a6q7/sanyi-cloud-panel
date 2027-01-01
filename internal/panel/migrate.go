package panel

import (
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ===== 原 migrate_import.go =====
// btPackage 传上来的一个包，识别结果。
type btPackage struct {
	Token string `json:"token"`
	Kind  string `json:"kind"` // site / db / mixed / unknown
	Name  string `json:"name"` // 猜出来的站名或库名
	Size  int64  `json:"size"`
	Files int    `json:"files"`
	Note  string `json:"note"`
	// 整机包才有：每个站的预览，前端拿它做勾选
	Fleet []fleetPreview `json:"fleet,omitempty"`
}

// apiMigrateUpload 收一个旧面板备份包，解开，认一认它是什么。
//
// 认错比认不出更糟：用户点一下"确认导入"，结果把 A 站的包导成了 B 站。
// 所以这里只做"猜"，把猜的结果交给用户看，让他确认或者改。
func apiMigrateUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<30)
	// 大包解析时标准库会在临时目录留副本，收完必须自己删
	defer multipartTempCleaner(r)
	file, hdr, err := r.FormFile("file")
	if err != nil || hdr == nil {
		failJSON(w, "没收到文件。选一个旧面板导出的备份包再传", 1)
		return
	}
	defer file.Close()
	if hdr.Size > 1<<30 {
		failJSON(w, "包太大了（上限 1GB）", 1)
		return
	}

	sweepImportDirs()
	token := randomToken()
	dir := importDir(token)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		failJSON(w, "临时目录建不起来，看磁盘", 1)
		return
	}

	name := strings.ToLower(hdr.Filename)
	pkg := filepath.Join(dir, "pkg")
	out, err := os.Create(pkg) // #nosec G304
	if err != nil {
		failJSON(w, "存包失败", 1)
		return
	}
	if _, err := io.Copy(out, file); err != nil {
		out.Close()
		_ = os.RemoveAll(dir)
		failJSON(w, "传一半断了，重传一次", 1)
		return
	}
	out.Close()

	p, perr := sniffBtPackage(pkg, name, hdr.Filename)
	if perr != nil {
		_ = os.RemoveAll(dir)
		failJSON(w, perr.Error(), 1)
		return
	}
	p.Token = token
	okJSON(w, map[string]any{"pkg": p}, "认出来了，确认一下再导")
}

// sniffBtPackage 只看不打：这个包是网站还是数据库，叫什么名字。
//
// 一个规矩：不管是什么包，解出来的东西一律放进 xdir。后面导入只认 xdir 一条路——
// 之前单文件 SQL 走了另一条路，结果上传时认出来了、点导入却找不到临时目录。
func sniffBtPackage(pkg, lowerName, origName string) (*btPackage, error) {
	var sz int64
	if st, e := os.Stat(pkg); e == nil {
		sz = st.Size()
	}
	p := &btPackage{Size: sz}
	xdir := filepath.Join(filepath.Dir(pkg), "x")

	// 单文件 SQL（可能是 .sql，也可能是 .sql.gz）：不解包，挪进 xdir 就行
	if strings.HasSuffix(lowerName, ".sql") || strings.HasSuffix(lowerName, ".sql.gz") {
		if err := os.MkdirAll(xdir, 0o700); err != nil {
			return nil, fmt.Errorf("临时目录建不起来，看磁盘")
		}
		if err := copyFileTo(pkg, filepath.Join(xdir, safeFileBase(origName))); err != nil {
			return nil, fmt.Errorf("存包失败：%s", err.Error())
		}
		p.Kind = "db"
		p.Name = guessDBName(origName)
		p.Note = "这是一个 SQL 文件，会导成一个新库"
		if p.Name == "" {
			p.Note = "这是一个 SQL 文件，但没从文件名看出库名，导入时请自己填一个"
		}
		return p, nil
	}

	if !isArchiveName(lowerName) {
		return nil, fmt.Errorf("不认识的格式。旧面板备份一般是 .tar.gz、.zip 或 .sql.gz")
	}
	skippedLinks, err := extractAny(pkg, lowerName, xdir)
	if err != nil {
		return nil, fmt.Errorf("这个包解不开：%s", err.Error())
	}
	ents, err := os.ReadDir(xdir)
	if err != nil {
		return nil, fmt.Errorf("解开了但读不到内容")
	}
	// 只有一层目录时，把那一层当根——旧面板的站点包就是这样：
	// 包里是 www.example.com/ 一个目录，里面才是网站文件。
	inner := xdir
	if len(ents) == 1 && ents[0].IsDir() {
		inner = filepath.Join(xdir, ents[0].Name())
		p.Name = ents[0].Name()
	}

	// 先看是不是整机迁移包（bt-export.sh 打的）。是的话后面那套"单站/单库"
	// 的判断全不适用，直接按整机包返回预览。
	if mf, mdir, err := readFleetManifest(inner); err == nil && mf != nil {
		p.Kind = "fleet"
		p.Name = "整机迁移包"
		if strings.TrimSpace(mf.From) != "" {
			p.Name = mf.From + " 的整机迁移包"
		}
		for _, st := range mf.Sites {
			fp := fleetPreview{
				Name: st.Name, Domains: st.Domains, PHP: st.PHP,
				DBs: st.DBs, Cert: st.Cert == 1,
			}
			if size, e := os.Stat(filepath.Join(mdir, "sites", st.Name+".tar.gz")); e == nil {
				fp.Size = size.Size()
			}
			p.Fleet = append(p.Fleet, fp)
		}
		p.Note = fmt.Sprintf("整机包：%d 个网站、%d 个数据库，来自 %s。勾要搬的站，一次导进来",
			len(mf.Sites), len(mf.DBs), mf.From)
		return p, nil
	}

	hasSQL, hasIndex, nfiles := inspectDir(inner)
	p.Files = nfiles
	switch {
	case hasSQL && !hasIndex:
		p.Kind = "db"
		if p.Name == "" || looksLikeDomain(p.Name) {
			p.Name = guessDBName(origName)
		}
		p.Note = "包里有 SQL 文件，会导成一个新库"
	case hasIndex:
		p.Kind = "site"
		if p.Name == "" {
			p.Name = guessSiteName(origName)
		}
		p.Note = "包里有网站文件（" + itoa(nfiles) + " 个），会建成一个网站"
	case hasSQL && hasIndex:
		p.Kind = "mixed"
		p.Note = "这包里同时有网站文件和 SQL。这一版先导网站，数据库请单独传 SQL"
	default:
		p.Kind = "unknown"
		p.Note = "认不出这是什么。里面既没有网站首页也没有 SQL 文件"
	}
	// 软链接在解包那一步就丢掉了，得让用户知道——万一站里真有靠链接的东西，
	// 他心里有个数，而不是等站跑起来才发现少了东西。
	if skippedLinks > 0 {
		p.Note += "。另外包里 " + itoa(skippedLinks) + " 个软链接没有解出来，不会跟随到系统里的任何位置"
	}
	return p, nil
}

func isArchiveName(lower string) bool {
	for _, ext := range []string{".tar.gz", ".tgz", ".tar", ".zip"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// copyFileTo 普通拷贝。不用 rename：包还留在临时目录里，出问题好排查。
func copyFileTo(src, dst string) error {
	in, err := os.Open(src) // #nosec G304
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst) // #nosec G304
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// inspectDir 只看顶层两层，判断包里有没有 SQL 和网站首页。
func inspectDir(dir string) (hasSQL, hasIndex bool, files int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		if e.IsDir() {
			// 往下一层看：WordPress 的 index.php 在根上，但有些包多套一层
			if sub, err2 := os.ReadDir(filepath.Join(dir, e.Name())); err2 == nil {
				for _, s := range sub {
					if !s.IsDir() && isWebsiteEntry(s.Name()) {
						hasIndex = true
					}
				}
			}
			continue
		}
		files++
		if strings.HasSuffix(n, ".sql") {
			hasSQL = true
		}
		if isWebsiteEntry(n) {
			hasIndex = true
		}
	}
	return
}

func isWebsiteEntry(name string) bool {
	switch strings.ToLower(name) {
	case "index.php", "index.html", "index.htm", "wp-config.php", "wp-config.php.bak":
		return true
	}
	return false
}

// guessSiteName 从备份文件名猜站名：www.example.com_20250101_120000_abc.tar.gz
// 旧面板的命名是「域名_日期_时分秒_随机」，从右边切三段就剩域名。
func guessSiteName(fn string) string {
	base := stripArchiveExt(filepath.Base(fn))
	parts := strings.Split(base, "_")
	if len(parts) >= 4 {
		cand := strings.Join(parts[:len(parts)-3], "_")
		if looksLikeDomain(cand) {
			return cand
		}
	}
	if looksLikeDomain(base) {
		return base
	}
	// 猜不出来就取第一段，至少比空着强，用户可以改
	if len(parts) > 0 && safeToken(parts[0]) {
		return parts[0]
	}
	return ""
}

func guessDBName(fn string) string {
	base := stripArchiveExt(filepath.Base(fn))
	if strings.HasSuffix(strings.ToLower(base), ".sql") {
		base = base[:len(base)-4]
	}
	parts := strings.Split(base, "_")
	if len(parts) >= 4 {
		cand := strings.Join(parts[:len(parts)-3], "_")
		if validDbIdent(cand) {
			return cand
		}
	}
	if validDbIdent(base) {
		return base
	}
	if len(parts) > 0 && validDbIdent(parts[0]) {
		return parts[0]
	}
	return ""
}

func stripArchiveExt(s string) string {
	for _, ext := range []string{".tar.gz", ".tgz", ".tar", ".zip", ".sql.gz", ".gz"} {
		if strings.HasSuffix(strings.ToLower(s), ext) {
			return s[:len(s)-len(ext)]
		}
	}
	return s
}

// renderNginxConfAdopt 给接管来的站生成配置。跟新建站的配置只差一点：
// 原来有伪静态规则的，把规则原样带过来，替掉默认的 location /。
//
// 为什么必须带过来：WordPress 少了那条 rewrite，首页能开、点任何链接都 404。
// 用户看到的就是"搬迁把站搞坏了"，哪怕文件一个字节都没动。
func renderNginxConfAdopt(name, domain, root string, port int, php bool, phpVer, rewrite string) (string, error) {
	phpBlock := ""
	fallback := "=404"
	if php {
		if why := checkPHPVersionUsable(phpVer); why != "" {
			return "", fmt.Errorf("%s", why)
		}
		sock := phpSocketFor(phpVer)
		fallback = "/index.php?$args"
		// 跟新建站用同一段：接管来的站同样要吃上传目录禁执行和 try_files 那两道
		// 防线。这里以前留了一份老模板的拷贝，改主模板时最容易漏的就是它。
		phpBlock = phpLocationBlock(sock)
	} else {
		// 纯静态站也要挡住 PHP 相关后缀，不然源码会被当文件下载。
		phpBlock = phpLocationBlock("")
	}

	serverName := domain + " www." + domain
	if strings.HasPrefix(domain, "www.") {
		serverName = domain + " " + strings.TrimPrefix(domain, "www.")
	}

	loc := ""
	if rewrite != "" {
		loc = indentText(rewrite, "    ") + "\n"
	} else {
		loc = "    location / {\n        try_files $uri $uri/ " + fallback + ";\n    }\n"
	}

	idx := "index index.html index.php;"
	if php {
		idx = "index index.php index.html;"
	}
	return siteConfVerMark + "\n" +
		"# 三亿控云生成 - 从旧面板接管 " + name + "\n" +
		"server {\n" +
		"    listen " + itoa(port) + ";\n" +
		"    server_name " + serverName + ";\n" +
		"    root " + root + ";\n" +
		"    " + idx + "\n" +
		"    client_max_body_size 100m;\n" +
		loc +
		phpBlock +
		"}\n", nil
}

// extractAny 按后缀挑解包方式。zip 是旧面板的另一个选项，
// 很多用户备份出来就是 zip。
func extractAny(pkg, lowerName, dest string) (int, error) {
	if strings.HasSuffix(lowerName, ".zip") {
		return extractZip(pkg, dest)
	}
	return extractTarGz(pkg, dest, true)
}

// extractZip 解 zip 包。防护跟 tar 那边一个口径：不许绝对路径、
// 不许 .. 穿越、不许炸弹（条目数上限）。
func extractZip(pkg, destRoot string) (skipped int, err error) {
	zr, err := zip.OpenReader(pkg)
	if err != nil {
		return 0, fmt.Errorf("备份包格式不对")
	}
	defer zr.Close()
	if len(zr.File) > maxArchiveEntries {
		return 0, fmt.Errorf("这个包里有超过 %d 个文件，不像是正常备份，已停止", maxArchiveEntries)
	}
	// 动手前先算账。zip 的每个条目头里都写了原始大小，加起来就是解压后的体积；
	// tar.gz 那条路有 checkArchiveFits，zip 这条路原来漏了——一个几十 KB 的包
	// 能解出几十 GB 把盘写满，那时候面板自己都存不了数据。
	var declared int64
	for _, f := range zr.File {
		if f.Mode().IsRegular() && f.UncompressedSize64 > 0 {
			declared += int64(f.UncompressedSize64)
			if declared < 0 {
				declared = 1 << 62
			}
		}
	}
	free := freeBytesAt(destRoot)
	if free > 0 && declared > 0 && declared > free*9/10 {
		return 0, fmt.Errorf("这个包解开要占 %s，可目标盘只剩 %s。先腾出空间再来，这次一个文件都没动",
			humanSize(declared), humanSize(free))
	}
	rootAbs, err := filepath.Abs(destRoot)
	if err != nil {
		return 0, err
	}
	var written int64
	for _, f := range zr.File {
		name := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "../") || name == "" {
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
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return skipped, err
			}
			continue
		}
		// 软链接和特殊文件一律不认：zip 里的软链接在 Linux 上解得出来，
		// 但一个网站备份用不着它，放了只会给穿越留口子。
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 || !mode.IsRegular() {
			skipped++
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return skipped, err
		}
		src, err := f.Open()
		if err != nil {
			return skipped, err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644) // #nosec G304
		if err != nil {
			src.Close()
			return skipped, err
		}
		// 头里的大小是可以撒谎的：声明 1KB、实际吐 10GB。多读一个字节就能识破。
		want := int64(f.UncompressedSize64)
		limit := want + 1
		if want <= 0 {
			limit = 1 << 40
		}
		n, cerr := io.Copy(out, io.LimitReader(src, limit))
		out.Close()
		src.Close()
		if cerr != nil {
			return skipped, cerr
		}
		if want > 0 && n > want {
			return skipped, fmt.Errorf("包里的文件比它声明的大，像是压缩炸弹，已停止")
		}
		written += n
		if free > 0 && written > free*9/10 {
			return skipped, fmt.Errorf("解出来的东西已经超过目标盘剩余空间，已停止")
		}
	}
	return skipped, nil
}

// apiMigrateImport 用户确认了名字之后，真把包导成站或库。
//
// 名字是用户在页面上改过的，所以这里不能拿"猜出来的名字"当准——
// 但也绝不能让前端随便给个路径。名字过 safeToken，路径在这边拼。
func apiMigrateImport(w http.ResponseWriter, r *http.Request) {
	// 导入会往网站目录里放文件，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()
	m := jsonBody(r)
	token := strings.TrimSpace(strVal(m, "token"))
	kind := strings.TrimSpace(strVal(m, "kind"))
	name := strings.TrimSpace(strVal(m, "name"))
	// 凭证是 base64url，本来就不可能有斜杠。出现了就是伪造的，
	// 不能把斜杠删掉再放行——那等于帮它蒙混过关，还会让 a/b 和 ab 撞成同一个目录。
	if token == "" || !safeToken(token) {
		failJSON(w, "导入凭证不对，重新传一次包", 1)
		return
	}
	dir := importDir(token)
	xdir := filepath.Join(dir, "x")
	if _, err := os.Stat(xdir); err != nil {
		failJSON(w, "这个包已经清理掉了（超过 24 小时或重新传过）。重新传一次", 1)
		return
	}
	defer os.RemoveAll(dir)

	switch kind {
	case "site":
		if !safeToken(name) {
			failJSON(w, "网站名只能用字母、数字、点、横线、下划线", 1)
			return
		}
		okJSON(w, map[string]any{"msg": importBtSite(xdir, name)}, "网站建好了")
	case "db":
		if !validDbIdent(name) {
			failJSON(w, "库名要用小写字母开头，只能有字母数字下划线", 1)
			return
		}
		msg, err := importBtDB(xdir, name)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		okJSON(w, map[string]any{"msg": msg}, "数据库导好了")
	default:
		failJSON(w, "这个包不是网站也不是数据库，没法导", 1)
	}
}

// importBtSite 把解开的包建成一个站。
//
// 找"网站根"这件事必须做对：旧面板的包解开是 www.example.com/ 一层目录，
// 里面才是网站文件。少剥这一层，用户的站会变成 example.com/example.com/index.php。
func importBtSite(xdir, name string) string {
	// 单站包没有独立域名，站名当域名用（和以前一致）
	return importBtSiteAs(xdir, name, name)
}

// importBtSiteAs 是 importBtSite 的本体，多一个 domain：整机包里站名和域名
// 是两回事（站名可能是 abc_shop，域名是 shop.example.com），得分开传。
func importBtSiteAs(xdir, name, domain string) string {
	if strings.TrimSpace(domain) == "" {
		domain = name
	}
	root := filepath.Join(NginxWebRoot, name)
	if _, err := os.Stat(root); err == nil {
		// 已存在就不动。宁可让用户先删掉，也不能把两个站混在一个目录里。
		return "这个目录已经有了，先把原来的改名或删掉再来"
	}
	src := xdir
	if ents, err := os.ReadDir(xdir); err == nil && len(ents) == 1 && ents[0].IsDir() {
		src = filepath.Join(xdir, ents[0].Name())
	}

	if err := os.MkdirAll(root, 0o755); err != nil {
		return "建目录失败：" + err.Error()
	}
	// 从这一刻起，中途任何一步失败都要把这个目录清掉。
	// 不清的话，用户下次重试会撞上"这个目录已经有了"，还得自己去文件管理器
	// 找一个自己从没建过的目录删掉——这种体验等于把人往死胡同里带。
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(root)
		}
	}()
	skipped, cerr2 := copyNoSymlink(src, root)
	if cerr2 != nil {
		return "文件没拷完：" + cerr2.Error()
	}
	// 搬过来的文件是 root 的。旧面板上这些文件原本属于 www，
	// 不交还给 nginx/php 的用户，站能打开但后台上传、装插件、写缓存全失败。
	if oerr := chownSiteTree(name, root); oerr != nil {
		return "文件到位了，但属主没交还给网站用户：" + oerr.Error()
	}

	php := fileHasPHP(root)
	phpVer := ""
	if php {
		phpVer = firstRunningPHPVersion()
		if phpVer == "" {
			return "文件到位了，但这台机器没有能跑的 PHP-FPM，网站会白屏。装好 PHP 再接管"
		}
	}
	// 框架站（Laravel/ThinkPHP）的入口在 public 里，nginx 要用它；
	// 台账里也要记下来，否则用户改一次站设置，配置就被打回站点目录，站立刻 404。
	docRoot := pickImportDocRoot(root)
	docField := ""
	if docRoot != root {
		docField = docRoot
	}
	conf, cerr := renderNginxConf(name, domain, docRoot, 80, b2i(php), phpVer, false)
	if cerr != nil {
		return "文件到位了，但配置生成失败：" + cerr.Error()
	}
	_ = os.MkdirAll(nginxConfDir(), 0o755)
	local := filepath.Join(nginxConfDir(), name+".conf")
	if err := os.WriteFile(local, []byte(conf), 0o644); err != nil {
		return "文件到位了，但写配置失败：" + err.Error()
	}
	if err := publishNginx(name, local); err != nil {
		return "文件到位了，但 nginx 没接上：" + err.Error()
	}

	id := db.next("sites")
	db.Sites = append(db.Sites, Site{
		ID: id, Name: name, Domain: domain, RootPath: root, DocRoot: docField, Port: 80,
		PHPEnabled: b2i(php), PHPVersion: phpVer, Status: 1,
		Remark: "从旧面板备份包导入", CreatedAt: now(),
	})
	db.save()
	done = true
	extra := ""
	if skipped > 0 {
		extra = "（跳过了 " + itoa(skipped) + " 个软链接，不跟随外部指向）"
	}
	if php {
		return "网站建好了，PHP " + phpVer + extra + "。如果内页打不开，去「网站」页补一下伪静态规则"
	}
	return "网站建好了" + extra
}

// importBtDB 从包里找 SQL 灌进一个新库。
func importBtDB(xdir, name string) (string, error) {
	sqlFile := findSQLFile(xdir)
	if sqlFile == "" {
		return "", fmt.Errorf("包里没找到 .sql 文件，只有网站文件的话请按「网站」导入")
	}
	// .sql.gz 先解开：导入那一层只认纯 SQL
	if strings.HasSuffix(strings.ToLower(sqlFile), ".gz") {
		plain := strings.TrimSuffix(sqlFile, filepath.Ext(sqlFile))
		if err := gunzipFile(sqlFile, plain); err != nil {
			return "", fmt.Errorf("SQL 解压失败：%s", err.Error())
		}
		sqlFile = plain
	}

	pw := randomPassword(24)
	rec, err := createDatabaseManual(createDatabaseInput{Name: name, Account: name, Password: pw})
	if err != nil {
		return "", err
	}
	if err := importDatabase(*rec, sqlFile); err != nil {
		// 空库留着没用：用户看到"库建好了"以为搬迁成功，实际里面一条数据都没有，
		// 更糟的是下次重导会撞"库名已存在"。直接擦掉，让这次导入等于没发生。
		dropJustCreatedDB(*rec)
		return "", fmt.Errorf("数据没灌进去，这个空库已经撤掉了，可以重传重导：%s", err.Error())
	}
	return "库 " + name + " 建好了，账号 " + rec.Account + "，密码去「数据库」页看", nil
}

// findSQLFile 在解开的包里找第一个 .sql（含 .sql.gz）。
// 只往下看两层：旧面板的包不会埋得更深，再深就是有人在乱塞。
func findSQLFile(dir string) string {
	var found string
	depth := 0
	var walk func(d string)
	walk = func(d string) {
		if found != "" || depth > 2 {
			return
		}
		ents, err := os.ReadDir(d)
		if err != nil {
			return
		}
		for _, e := range ents {
			n := strings.ToLower(e.Name())
			if e.IsDir() {
				depth++
				walk(filepath.Join(d, e.Name()))
				depth--
				continue
			}
			if found == "" && (strings.HasSuffix(n, ".sql") || strings.HasSuffix(n, ".sql.gz")) {
				found = filepath.Join(d, e.Name())
				return
			}
		}
	}
	walk(dir)
	return found
}

// gunzipFile 单个 .gz 解成普通文件。SQL 备份是单文件压缩，走不了 tar 那条路。
func gunzipFile(src, dst string) error {
	in, err := os.Open(src) // #nosec G304
	if err != nil {
		return err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return fmt.Errorf("不是 gzip 格式")
	}
	defer gz.Close()
	out, err := os.Create(dst) // #nosec G304
	if err != nil {
		return err
	}
	defer out.Close()
	// 单文件 .sql.gz 也是外来的。gzip 的压缩比没有上限，几十 MB 能解出上百 GB，
	// 撑满盘之后面板自己都存不了数据，所以解的时候就掐着数。
	limit := int64(2) << 30
	if free := freeBytesAt(filepath.Dir(dst)); free > 0 && free*9/10 < limit {
		limit = free * 9 / 10
	}
	if limit < 64<<20 {
		limit = 64 << 20
	}
	n, cerr := io.Copy(out, io.LimitReader(gz, limit+1))
	if cerr != nil {
		return cerr
	}
	if n > limit {
		_ = os.Remove(dst)
		return fmt.Errorf("这个库文件解开超过 %s，不像正常的 SQL 备份，已停止", humanSize(limit))
	}
	return nil
}

// ===== 原 migrate_fleet.go 的文件头注释 =====
// 整机搬迁：旧机器上跑 bt-export.sh，打出来一个包，里面是
//
//	manifest.json
//	sites/<站名>.tar.gz     每个站的网站文件
//	dbs/<库名>.sql.gz       每个库的导出
//	certs/<站名>/*.pem      每个站的证书（有才带）
//
// 这里做的事就是把它一件件落到本机上。底层完全复用单站导入那套
// （importBtSiteAs / importBtDB），不另起炉灶——两条路走同一个落地逻辑，
// 才不会出现"单站导入是好的、整机导入漏了交属主"这种事。

// ===== 原 migrate_fleet.go =====
// fleetFormat 整机包的格式标记。认这个字段才动手，别的包一律不碰。
const fleetFormat = "sanyi-migrate-1"

// fleetManifest 是 bt-export.sh 写出来的清单。
type fleetManifest struct {
	Format string        `json:"format"`
	From   string        `json:"from"`
	At     string        `json:"at"`
	Sites  []fleetSiteIn `json:"sites"`
	DBs    []fleetDBIn   `json:"dbs"`
}

type fleetSiteIn struct {
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
	Root    string   `json:"root"`
	PHP     string   `json:"php"`
	DBs     []string `json:"dbs"`
	Cert    int      `json:"cert"`
}

type fleetDBIn struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// fleetPreview 给前端看的预览条目。用户在页面上勾哪些、导哪些。
type fleetPreview struct {
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
	PHP     string   `json:"php"`
	DBs     []string `json:"dbs"`
	Cert    bool     `json:"cert"`
	Size    int64    `json:"size"`
}

// readFleetManifest 在解开的包里找 manifest.json。
// 旧面板的包常带一层目录，所以"根目录"和"唯一子目录"两处都找。
func readFleetManifest(xdir string) (*fleetManifest, string, error) {
	cands := []string{xdir}
	if ents, err := os.ReadDir(xdir); err == nil && len(ents) == 1 && ents[0].IsDir() {
		cands = append([]string{filepath.Join(xdir, ents[0].Name())}, cands...)
	}
	for _, d := range cands {
		b, err := os.ReadFile(filepath.Join(d, "manifest.json")) // #nosec G304 -- 路径来自解包目录
		if err != nil {
			continue
		}
		var mf fleetManifest
		if json.Unmarshal(b, &mf) != nil {
			continue
		}
		if mf.Format != fleetFormat {
			continue
		}
		return &mf, d, nil
	}
	return nil, "", fmt.Errorf("包里没有整机清单（manifest.json）")
}

// pickFleetDomain 从站点的域名列表里挑一个能用的当主域名。
// 旧机器的 server_name 里可能写着 _、*、IP、带端口的，这些当域名用会坏事。
func pickFleetDomain(s fleetSiteIn) string {
	for _, d := range s.Domains {
		d = strings.TrimSpace(d)
		if d == "" || d == "_" || strings.Contains(d, "*") {
			continue
		}
		if strings.Contains(d, ":") {
			continue
		}
		if looksLikeDomain(d) || isIPLike(d) {
			return strings.ToLower(d)
		}
	}
	return ""
}

func isIPLike(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 3 {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// fleetNameTaken 这个名字的站是不是已经有了。有就不动，宁可少搬一个，
// 也不能把用户已有的站盖掉。
func fleetNameTaken(name string) bool {
	for _, s := range db.Sites {
		if strings.EqualFold(s.Name, name) {
			return true
		}
	}
	return false
}

// fleetDomainTaken 这个域名是不是已经绑在别的站上了。
// nginx 同域名两个 server 会互相抢，导进来就是个定时炸弹。
func fleetDomainTaken(domain string) bool {
	if domain == "" {
		return false
	}
	for _, s := range db.Sites {
		if strings.EqualFold(s.Domain, domain) {
			return true
		}
		if strings.EqualFold(s.Name, domain) {
			return true
		}
	}
	return false
}

// fleetDBSkip 这个库该不该跳过。台账里有、或者数据库里真有，都跳过：
// 搬家的铁律是"不覆盖"。宁可这个库用户自己手动处理，也不能把现有数据灌乱。
func fleetDBSkip(name string, real map[string]bool) string {
	if fleetDBTaken(name) {
		return "库 " + name + " 本机已经有了，没动它"
	}
	if real != nil && real[name] {
		return "库 " + name + " 在本机数据库里已经存在（可能是以前建的），没动它，也没覆盖"
	}
	return ""
}

func fleetDBTaken(name string) bool {
	for _, d := range db.Dbs {
		if d.External {
			continue
		}
		if strings.EqualFold(d.Name, name) {
			return true
		}
	}
	return false
}

// apiMigrateImportFleet 批量导入整机包。
//
// body: {"token":"...","sites":["a.com","b.com"]}，sites 不传就全导。
// 逐条落，一条失败不影响下一条——用户搬十个站，不能因为第八个站的名
// 不合法，前七个也白导了。
func apiMigrateImportFleet(w http.ResponseWriter, r *http.Request) {
	// 整机导入会往网站目录里放文件，不能和后台备份同时进行
	if msg := beginHeavy(); msg != "" {
		failJSON(w, msg, 1)
		return
	}
	defer releaseHeavy()
	m := jsonBody(r)
	token := strings.TrimSpace(strVal(m, "token"))
	if token == "" || !safeToken(token) {
		failJSON(w, "导入凭证不对，重新传一次包", 1)
		return
	}
	dir := importDir(token)
	xdir := filepath.Join(dir, "x")
	if _, err := os.Stat(xdir); err != nil {
		failJSON(w, "这个包已经清理掉了（超过 24 小时或重新传过）。重新传一次", 1)
		return
	}
	defer os.RemoveAll(dir)

	mf, mdir, err := readFleetManifest(xdir)
	if err != nil {
		failJSON(w, "这个包不是整机迁移包："+err.Error(), 1)
		return
	}

	want := map[string]bool{}
	if v, ok := m["sites"].([]any); ok {
		for _, it := range v {
			if s, ok2 := it.(string); ok2 && strings.TrimSpace(s) != "" {
				want[strings.TrimSpace(s)] = true
			}
		}
	}

	type oneResult struct {
		Name   string `json:"name"`
		Domain string `json:"domain"`
		OK     bool   `json:"ok"`
		Msg    string `json:"msg"`
	}
	var results []oneResult
	okN, skipN, failN := 0, 0, 0
	add := func(name, domain string, ok bool, msg string) {
		results = append(results, oneResult{Name: name, Domain: domain, OK: ok, Msg: msg})
		if ok {
			okN++
		} else if strings.HasPrefix(msg, "跳过") {
			skipN++
		} else {
			failN++
		}
	}

	for _, s := range mf.Sites {
		name := strings.TrimSpace(s.Name)
		if !safeToken(name) {
			add(name, "", false, "跳过：站名不合法（只能用字母、数字、点、横线、下划线）")
			continue
		}
		if len(want) > 0 && !want[name] {
			continue
		}
		if fleetNameTaken(name) {
			add(name, "", false, "跳过：本机已经有一个叫 "+name+" 的站了，没动它")
			continue
		}
		domain := pickFleetDomain(s)
		if fleetDomainTaken(domain) {
			add(name, domain, false, "跳过：域名 "+domain+" 已经绑在别的站上了，先处理掉那个再来")
			continue
		}

		// 解站点包：包在 sites/<站名>.tar.gz，解到 work/<站名>
		pkg := filepath.Join(mdir, "sites", name+".tar.gz")
		work := filepath.Join(dir, "work", name)
		if err := os.MkdirAll(work, 0o700); err != nil {
			add(name, domain, false, "临时目录建不起来，看磁盘")
			continue
		}
		if _, err := os.Stat(pkg); err == nil {
			if _, err := extractAny(pkg, strings.ToLower(filepath.Base(pkg)), work); err != nil {
				_ = os.RemoveAll(work)
				add(name, domain, false, "站点包解不开："+err.Error())
				continue
			}
		} else {
			add(name, domain, false, "包里没有这个站的网站文件（只有清单里写了）")
			continue
		}

		msg := importBtSiteAs(work, name, domain)
		if strings.Contains(msg, "没建起来") || strings.Contains(msg, "失败") || strings.Contains(msg, "没拷完") {
			add(name, domain, false, msg)
			_ = os.RemoveAll(work)
			continue
		}

		// 这个站带的库。先拉一次真实库列表：台账可能没登记，但库在数据库里是真有的，
		// 那种情况直接跳过，别走到"库名已存在"再报错——用户会以为搬家失败了。
		realDbs, _ := realDatabaseNames()
		dbMsgs := []string{}
		for _, dbn := range s.DBs {
			dbn = strings.TrimSpace(dbn)
			if dbn == "" {
				continue
			}
			if !validDbIdent(dbn) {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 名字不合法，没导")
				continue
			}
			if why := fleetDBSkip(dbn, realDbs); why != "" {
				dbMsgs = append(dbMsgs, why)
				continue
			}
			gz := filepath.Join(mdir, "dbs", dbn+".sql.gz")
			if _, err := os.Stat(gz); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 的数据没在包里，跳过")
				continue
			}
			dbwork := filepath.Join(dir, "dbwork", dbn)
			if err := os.MkdirAll(dbwork, 0o700); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 临时目录建不起来")
				continue
			}
			plain := filepath.Join(dbwork, dbn+".sql")
			if err := gunzipFile(gz, plain); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 解压失败："+err.Error())
				continue
			}
			if _, err := importBtDB(dbwork, dbn); err != nil {
				dbMsgs = append(dbMsgs, "库 "+dbn+" 没导进去："+err.Error())
				continue
			}
			dbMsgs = append(dbMsgs, "库 "+dbn+" 导好了")
		}

		// 这个站的证书
		if s.Cert == 1 && domain != "" {
			if msg, err := importBtCert(filepath.Join(mdir, "certs", name), domain); err != nil {
				dbMsgs = append(dbMsgs, "证书没装上："+err.Error())
			} else {
				dbMsgs = append(dbMsgs, msg)
			}
		}

		full := msg
		if len(dbMsgs) > 0 {
			full += "；" + strings.Join(dbMsgs, "；")
		}
		add(name, domain, true, full)
		_ = os.RemoveAll(work)
	}

	summary := fmt.Sprintf("搬完：成功 %d 个，跳过 %d 个，失败 %d 个", okN, skipN, failN)
	okJSON(w, map[string]any{"results": results, "ok": okN, "skipped": skipN, "failed": failN, "summary": summary}, summary)
}

// importBtCert 把旧机器带过来的证书装上。
//
// 目录里可能是旧面板的 privkey.pem + fullchain.pem，也可能是别的面板的
// key.pem + cert.pem，几种常见名字都认。装之前照样验一遍：
// 解析得了、私钥能和证书对上，才写进台账并重发 nginx——一对错的证书
// 会让整台机器的 nginx 起不来，不能先装上再说。
func importBtCert(srcDir, domain string) (string, error) {
	readFirst := func(names ...string) string {
		for _, n := range names {
			p := filepath.Join(srcDir, n)
			fi, err := os.Stat(p)
			if err != nil || fi.Size() == 0 {
				continue
			}
			b, err := os.ReadFile(p) // #nosec G304 -- 路径来自解包目录
			if err == nil && len(b) > 0 {
				return string(b)
			}
		}
		return ""
	}
	certPEM := readFirst("fullchain.pem", "cert.pem", "domain.crt")
	keyPEM := readFirst("privkey.pem", "key.pem", "domain.key")
	if certPEM == "" || keyPEM == "" {
		return "", fmt.Errorf("包里缺证书或私钥文件")
	}

	dir := sslDirFor(domain)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("证书目录建不起来")
	}
	cp := filepath.Join(dir, "fullchain.pem")
	kp := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cp, []byte(certPEM+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("证书写不进去")
	}
	if err := os.WriteFile(kp, []byte(keyPEM+"\n"), 0o600); err != nil {
		_ = os.Remove(cp)
		return "", fmt.Errorf("私钥写不进去")
	}
	issuer, vf, vt, err := readCertMeta(cp)
	if err != nil {
		_ = os.Remove(cp)
		_ = os.Remove(kp)
		return "", fmt.Errorf("这段内容不是有效证书：%s", err.Error())
	}
	if why := certKeyMatch(cp, kp); why != "" {
		_ = os.Remove(cp)
		_ = os.Remove(kp)
		return "", fmt.Errorf("%s", why)
	}

	// 旧面板那边申请的证书通常一张管 www + 裸域两个名字，
	// 名单要照证书文件里的 SAN 记下来，不然绑 www 的站搬过来 https 就哑了。
	names := readCertDNSNames(cp)

	// 同一域名之前登记过证书的话，更新那一条，不要堆两条
	updated := false
	for i := range db.Certs {
		if strings.EqualFold(db.Certs[i].Domain, domain) {
			db.Certs[i].Issuer = issuer
			db.Certs[i].ValidFrom = vf
			db.Certs[i].ValidTo = vt
			db.Certs[i].Status = "valid"
			db.Certs[i].CertPath = cp
			db.Certs[i].KeyPath = kp
			db.Certs[i].Domains = names
			db.Certs[i].Remark = "从旧面板整机包导入"
			db.Certs[i].CreatedAt = now()
			updated = true
			break
		}
	}
	if !updated {
		db.Certs = append(db.Certs, SSLCert{
			ID: db.next("ssl_certs"), Domain: domain, Domains: names, Issuer: issuer,
			ValidFrom: vf, ValidTo: vt, Status: "valid",
			CertPath: cp, KeyPath: kp, Remark: "从旧面板整机包导入", CreatedAt: now(),
		})
	}
	db.save()
	var refreshErr error
	for _, n := range append([]string{domain}, names...) {
		if e := refreshSiteConfsForDomain(n); e != nil && refreshErr == nil {
			refreshErr = e
		}
	}
	if refreshErr != nil {
		return "证书装好了，但站点配置重发失败（" + refreshErr.Error() + "），去「我的网站」把这个站保存一次就接上了", nil
	}
	return "证书装好了", nil
}
