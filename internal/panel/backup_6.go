package panel

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ===== 原 backup_verify.go =====
// 备份做完就地验一遍。
//
// 为什么非要这一步：备份最坑人的失败不是"没做出来"——没做出来会当场报错，看得见。
// 最坑的是做出来了、盘上躺着一个大小正常的文件、列表上写着"备份成功"，
// 等真出事那天点恢复才发现它打不开（传了一半、写到一半断电、包被压坏了）。
// 那时候往往只有这一份能用，没有第二次机会。
//
// 校验走的是跟「试恢复」一模一样的那条路：顺着读整包、解出清单、数清里面有什么。
// 所以「做完时报通过」和「点试恢复看到能恢复」永远是同一个结论，不会两套标准。
//
// 代价是备份任务多读一遍自己的产物（几十 MB 通常几百毫秒，GC 级别的包也就几秒），
// 备份本来就在后台跑，值这个时间。
const (
	backupVerifyNone = 0 // 没验过：老版本做的包，或者刻意跳过
	backupVerifyOK   = 1 // 顺着读完了，能解开
	backupVerifyBad  = 2 // 打不开，别指望它
)

// verifyBackupPackage 校验一份刚落盘的备份包，返回状态和一句人话。
// 只读，不改包本身。
func verifyBackupPackage(path string) (int, string) {
	if _, err := os.Lstat(path); err != nil {
		// 刚写完就找不到，说明写的时候出事了（磁盘满、被清理抢走）
		return backupVerifyBad, "备份文件没落到盘上：" + err.Error()
	}
	res, err := analyzeBackupPackage(path)
	if err != nil {
		return backupVerifyBad, "这份包打不开：" + err.Error()
	}
	if res == nil {
		return backupVerifyBad, "这份包读不出内容"
	}
	// bad = 包里缺关键东西（比如没有清单、解压出错），这种恢复时会当场失败
	if res.Verdict == "bad" {
		msg := strings.TrimSpace(res.Text)
		if msg == "" {
			msg = "这份包能解开，但里面缺了恢复要用的东西"
		}
		return backupVerifyBad, msg
	}
	// ok 和 warn 都算"能解开"：warn 只是提醒（比如包里没台账、是明文包），
	// 恢复照样能走。这种提醒不升级成故障，免得天天报红把真故障淹了。
	return backupVerifyOK, ""
}

// backupVerifyText 把状态翻成人话，给界面和告警用。
func backupVerifyText(state int) string {
	switch state {
	case backupVerifyOK:
		return "已验：能解开"
	case backupVerifyBad:
		return "打不开"
	default:
		return "没验过"
	}
}

// verifyPreRestoreSnapshot 校验「恢复前自动留的那份快照」。
//
// 快照不是标准备份包：里面只有 store/store.json 和 nginx/，没有 manifest.json，
// 所以套不上 verifyBackupPackage。这里要确认的事情只有两件——包能解开、
// 台账那份 JSON 在里面且解析得出来。缺了台账，这个包恢复回去什么都不会回来。
//
// 它是「倒错了救命」用的最后一份，验不过就不该让恢复继续往前冲（调用方按 bad 拦）。
func verifyPreRestoreSnapshot(path string) (int, string) {
	// 走和恢复同一条读取入口：面板开了「备份加密」时快照也是密文包，
	// 直接用 gzip 去解会报 invalid header，那就成了"能恢复的包被判成坏的"。
	rc, err := openBackupPlain(path)
	if err != nil {
		return backupVerifyBad, "快照打不开：" + err.Error()
	}
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		return backupVerifyBad, "快照不是 gzip 格式，打不开：" + err.Error()
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return backupVerifyBad, "快照读不完整（可能写到一半断了）：" + err.Error()
		}
		if hdr.Name != "store/store.json" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size <= 0 {
			return backupVerifyBad, "快照里的台账是空文件"
		}
		if hdr.Size > 64<<20 {
			return backupVerifyBad, "快照里的台账大得不像话，不敢认"
		}
		buf := make([]byte, hdr.Size)
		if _, err := io.ReadFull(tr, buf); err != nil {
			return backupVerifyBad, "快照里的台账读不全：" + err.Error()
		}
		var st Store
		if err := json.Unmarshal(buf, &st); err != nil {
			return backupVerifyBad, "快照里的台账解析不出来：" + err.Error()
		}
		return backupVerifyOK, ""
	}
	return backupVerifyBad, "快照里没有台账，恢复回去站点和账号都不会回来"
}

// verifySQLDump 校验导出的 .sql。
//
// 它不是打包文件，解不开，只能看两头：文件得非空，末尾得有 mariadb-dump
// 写完时留下的 "Dump completed" 标记。导出中途断掉（磁盘满、进程被杀）
// 最典型的样子就是「有内容但没写完」，这种文件 source 进去会导到一半报错、
// 留下半个库——比没有备份更坑，因为看着像有。
func verifySQLDump(path string) (int, string) {
	fi, err := os.Stat(path)
	if err != nil {
		return backupVerifyBad, "导出的文件不在了：" + err.Error()
	}
	if fi.Size() == 0 {
		return backupVerifyBad, "导出的是空文件"
	}
	f, err := os.Open(path)
	if err != nil {
		return backupVerifyBad, "导出的文件打不开：" + err.Error()
	}
	defer f.Close()
	const tailN = 8192
	start := fi.Size() - tailN
	if start < 0 {
		start = 0
	}
	tail := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(tail, start); err != nil && err != io.EOF {
		return backupVerifyBad, "读不到文件末尾：" + err.Error()
	}
	s := string(tail)
	if strings.Contains(s, "Dump completed") {
		return backupVerifyOK, ""
	}
	// 有些版本或参数不带那句注释：退一步看末尾是不是落在一条完整语句上。
	if strings.HasSuffix(strings.TrimSpace(s), ";") {
		return backupVerifyOK, ""
	}
	return backupVerifyBad, "文件末尾没有写完的标记，多半是导出中途断了"
}

// ===== 原 backup_mirror_s3_api.go =====
// s3ClientFor 取当前配置的客户端；没开对象存储就明确告诉调用方。
func s3ClientFor() (*s3Client, mirrorCfg, error) {
	cfg := loadMirror()
	if cfg.Mode != mirrorModeS3 {
		return nil, cfg, fmt.Errorf("现在没选「对象存储」这种存放方式")
	}
	c, err := newS3Client(cfg)
	if err != nil {
		return nil, cfg, err
	}
	return c, cfg, nil
}

// apiMirrorS3Files 列出桶里我们自己放的备份（整站包 + 各库导出）。
func apiMirrorS3Files(w http.ResponseWriter, r *http.Request) {
	c, cfg, err := s3ClientFor()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	prefix := s3PrefixOf(cfg)
	objs, err := c.list(prefix)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	var pkgs, dbs []map[string]any
	for _, o := range objs {
		name := strings.TrimPrefix(o.Key, prefix)
		name = strings.TrimPrefix(name, "/")
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		// 只列"名字一看就是备份"的：桶里别人放的、自己传的实验文件（.sanyi-write-test）
		// 都不往页面上摆——摆出来用户会以为那是能还原的东西。
		if !s3LooksLikeOurs(filepath.Base(name)) {
			continue
		}
		row := map[string]any{
			"key":      o.Key,
			"name":     filepath.Base(name),
			"size":     o.Size,
			"size_str": humanSize(o.Size),
			"at":       o.LastModified,
		}
		if strings.HasPrefix(name, "databases/") {
			parts := strings.Split(name, "/")
			if len(parts) >= 3 {
				row["db"] = parts[1]
				row["name"] = parts[len(parts)-1]
			}
			dbs = append(dbs, row)
			continue
		}
		pkgs = append(pkgs, row)
	}
	okJSON(w, map[string]any{
		"bucket":     cfg.S3Bucket,
		"endpoint":   cfg.S3Endpoint,
		"prefix":     prefix,
		"packages":   pkgs,
		"databases":  dbs,
		"local_keep": cfg.Keep,
	}, "")
}

// apiMirrorS3Pull 从桶里拉一份回到本机的备份目录，拉完就能在备份列表里直接还原。
func apiMirrorS3Pull(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	key := strings.TrimSpace(strVal(m, "key"))
	if key == "" {
		failJSON(w, "要指名拉哪一份（key 不能空）", 1)
		return
	}
	c, cfg, err := s3ClientFor()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 只允许拉我们自己前缀下的、名字认得出的备份——
	// 别拿这个接口当"从桶里随便下载一个文件"的口子。
	prefix := s3PrefixOf(cfg)
	if prefix != "" && !strings.HasPrefix(key, prefix+"/") {
		failJSON(w, "这条不在面板自己的备份目录下，不拉", 1)
		return
	}
	name := filepath.Base(key)
	if !s3LooksLikeOurs(name) || strings.Contains(name, "..") {
		failJSON(w, "这个名字看着不像备份文件（要 backup-日期-时间.tar.gz 或 库名-日期-时间.sql）", 1)
		return
	}
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		failJSON(w, "本地备份目录建不出来："+err.Error(), 1)
		return
	}
	dst := filepath.Join(backupsDir(), name)
	if _, err := os.Stat(dst); err == nil {
		failJSON(w, "本机已经有同名备份（"+name+"），不用再拉。要重新拉先在本机把它删掉", 1)
		return
	}
	if err := c.getTo(key, dst); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	st, _ := os.Stat(dst)
	size := int64(0)
	if st != nil {
		size = st.Size()
	}
	// 刚从对象存储拉回来的包也可能是坏的（传到一半断了、桶里那份本身早就废了）。
	// 拉回来就地验一遍，别让它以"能还原"的样子进列表。
	vstate, vmsg := verifyBackupPackage(dst)
	verifiedAt := ""
	if vstate != backupVerifyNone {
		verifiedAt = now()
	}
	// 拉回来的包登记进台账，备份列表里就能直接点「还原」——不登记的话，
	// 文件躺在目录里但页面上看不见，等于白拉。
	item := BackupItem{
		Filename:    name,
		Kind:        "pulled",
		Scope:       "从对象存储拉回",
		Note:        "拉自 " + cfg.S3Bucket + "/" + key,
		Size:        size,
		CreatedAt:   now(),
		VerifyState: vstate, VerifyMsg: vmsg, VerifiedAt: verifiedAt,
	}
	locked := storeLockSelfManaged(r)
	if locked {
		storeMu.Lock()
		defer storeMu.Unlock()
	}
	// 台账里本来就有同名记录（文件在本地被删了、从桶里拉回来救）时，
	// 更新那条记录，不再添一条——添了列表里会出现两行指向同一个文件，
	// 用户不知道该点哪行，删一行另一行还留着。
	reused := false
	for i := range db.Backups {
		if db.Backups[i].Filename == name {
			db.Backups[i].Kind = item.Kind
			db.Backups[i].Scope = item.Scope
			db.Backups[i].Note = item.Note
			db.Backups[i].Size = item.Size
			db.Backups[i].CreatedAt = item.CreatedAt
			db.Backups[i].VerifyState = item.VerifyState
			db.Backups[i].VerifyMsg = item.VerifyMsg
			db.Backups[i].VerifiedAt = item.VerifiedAt
			item = db.Backups[i]
			reused = true
			break
		}
	}
	if !reused {
		item.ID = db.next("backups")
		db.Backups = append(db.Backups, item)
	}
	if s := sessionOf(r); s != nil {
		db.logOp(s.Username, "从对象存储拉回备份", name)
	}
	db.save()
	okJSON(w, map[string]any{"file": name, "id": item.ID, "size": size}, "拉回来了："+name+"，在备份列表里可以直接还原")
}

// ===== 原 backup_export.go =====
// 一次最多打 50 份：再多浏览器那头等不住，机器上也白占 IO。
const backupExportMax = 50

type backupFileRef struct {
	path string
	name string
}

// pickBackupFiles 把勾的编号翻译成文件清单。调用方负责持锁。
// badID 非 0 表示这个编号根本没这条记录；missing 是记录在、文件不在的。
func pickBackupFiles(ids []int) (files []backupFileRef, missing []string, badID int) {
	seen := map[string]bool{}
	for _, id := range ids {
		found := false
		for _, b := range db.Backups {
			if b.ID != id {
				continue
			}
			found = true
			p, okName := backupArchivePath(b.Filename)
			if !okName {
				missing = append(missing, b.Filename)
				break
			}
			if _, err := os.Lstat(p); err != nil {
				missing = append(missing, b.Filename)
				break
			}
			// 同一个文件被两条记录指着（拉回后复用记录的情况）只打一次
			if !seen[b.Filename] {
				seen[b.Filename] = true
				files = append(files, backupFileRef{path: p, name: filepath.Base(b.Filename)})
			}
			break
		}
		if !found {
			return nil, nil, id
		}
	}
	return files, missing, 0
}

func apiBackupExport(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("ids"))
	if raw == "" {
		failJSON(w, "先勾几份再点导出", 1)
		return
	}
	var ids []int
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			failJSON(w, "备份编号看不懂："+s, 1)
			return
		}
		ids = append(ids, n)
	}
	if len(ids) == 0 {
		failJSON(w, "先勾几份再点导出", 1)
		return
	}
	if len(ids) > backupExportMax {
		failJSON(w, fmt.Sprintf("一次最多导出 %d 份，勾的有点多", backupExportMax), 1)
		return
	}

	// 这条路由自己管锁：打包几份几百兆要跑一阵，不能占着全局读写锁。
	// 翻台账那一瞬拿读锁，拿完就松，出去再慢慢打。
	storeMu.RLock()
	files, missing, badID := pickBackupFiles(ids)
	user := ""
	if s := sessionOf(r); s != nil {
		user = s.Username
	}
	storeMu.RUnlock()

	if badID != 0 {
		failJSON(w, fmt.Sprintf("没有编号 %d 这条备份，刷新一下页面", badID), 1)
		return
	}
	// 一个能打的都没有就当场报错，别先发个空 zip，用户点开才发现是空的
	if len(files) == 0 {
		failJSON(w, "勾的这几份文件都不在本机了（可能被清理过），去列表里看看哪份还在", 1)
		return
	}

	name := "备份导出-" + nowCompact() + ".zip"
	if len(files) == 1 {
		name = "备份导出-" + nowCompact() + "-" + files[0].name + ".zip"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	zw := zip.NewWriter(w)
	for _, f := range files {
		// 加密的包在导出时解开：给他的 zip 里躺着的应该是能直接解开的包，
		// 不然换个工具就抓瞎（面板以外没有这把钥匙）。
		src, err := openBackupPlain(f.path)
		if err != nil {
			// 打不开就别在包里留个 0 字节空壳，让"缺失"那张纸说话
			missing = append(missing, f.name)
			continue
		}
		zf, err := zw.Create(f.name)
		if err == nil {
			_, _ = io.Copy(zf, src)
		}
		src.Close()
	}
	if len(missing) > 0 {
		if zf, err := zw.Create("缺失的备份.txt"); err == nil {
			_, _ = zf.Write([]byte("下面这些文件在本机已经找不到了，没打进包里：\n" + strings.Join(missing, "\n") + "\n"))
		}
	}
	_ = zw.Close()

	storeMu.Lock()
	db.logOp(user, "导出备份", fmt.Sprintf("%d 份打包成 zip", len(files)))
	storeMu.Unlock()
}

// nowCompact 给文件名用的紧凑时间：20261221-091530。
func nowCompact() string {
	s := now() // 2006-01-02 15:04:05
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, " ", "-")
	return s
}
