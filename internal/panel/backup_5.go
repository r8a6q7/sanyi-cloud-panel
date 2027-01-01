package panel

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ===== 原 backup_mirror_api.go =====
// apiBackupMirrorGet 给页面看配置和状态。私钥不出本机，只出公钥。
func apiBackupMirrorGet(w http.ResponseWriter, r *http.Request) {
	cfg := loadMirror()
	pub := ""
	if cfg.Mode == mirrorModeSSH {
		// 只有开了 SSH 模式才生成密钥，免得没开就凭空多一对密钥文件
		pub, _ = ensureMirrorKey()
	}
	okJSON(w, map[string]any{
		"mode":       cfg.Mode,
		"dir":        cfg.Dir,
		"host":       cfg.Host,
		"port":       cfg.Port,
		"user":       cfg.User,
		"remote_dir": cfg.RemoteDir,
		"keep":       cfg.Keep,
		"public_key": pub,
		// 对象存储：Secret Key 只回"填了没"，明文永不出本机
		"s3_endpoint":   cfg.S3Endpoint,
		"s3_bucket":     cfg.S3Bucket,
		"s3_region":     cfg.S3Region,
		"s3_access_key": cfg.S3AccessKey,
		"s3_secret_set": cfg.S3SecretKey != "",
		"s3_prefix":     cfg.S3Prefix,
		"s3_style":      s3StyleOf(cfg),
		"last_at":       settingGet("mirror_last_at"),
		"last_ok":       settingGet("mirror_last_ok"),
		"last_err":      settingGet("mirror_last_err"),
		"last_file":     settingGet("mirror_last_file"),
		// 数据库定时导出那条线单独记，页面上要能分开看，不然两条混一起谁也说不清
		"dblast_at":   settingGet("dbmirror_last_at"),
		"dblast_ok":   settingGet("dbmirror_last_ok"),
		"dblast_err":  settingGet("dbmirror_last_err"),
		"dblast_file": settingGet("dbmirror_last_file"),
	}, "")
}

func apiBackupMirrorSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	req := mirrorCfg{
		Mode:      strVal(m, "mode"),
		Dir:       strVal(m, "dir"),
		Host:      strVal(m, "host"),
		User:      strVal(m, "user"),
		RemoteDir: strVal(m, "remote_dir"),
	}
	if v, ok := m["port"].(float64); ok {
		req.Port = int(v)
	}
	if v, ok := m["keep"].(float64); ok {
		req.Keep = int(v)
	}
	req.S3Endpoint = strings.TrimSpace(strVal(m, "s3_endpoint"))
	req.S3Bucket = strings.TrimSpace(strVal(m, "s3_bucket"))
	req.S3Region = strings.TrimSpace(strVal(m, "s3_region"))
	req.S3AccessKey = strings.TrimSpace(strVal(m, "s3_access_key"))
	req.S3SecretKey = strings.TrimSpace(strVal(m, "s3_secret_key"))
	req.S3Prefix = strings.Trim(strings.TrimSpace(strVal(m, "s3_prefix")), "/")
	req.S3Style = strings.TrimSpace(strings.ToLower(strVal(m, "s3_style")))
	// Secret Key 留空 = 不改（页面上永远是空的，不回显明文）
	if req.S3SecretKey == "" {
		req.S3SecretKey = settingGet("mirror_s3_secret_key")
	}
	req.Mode = strings.TrimSpace(strings.ToLower(req.Mode))
	req.Dir = strings.TrimSpace(req.Dir)
	req.Host = strings.TrimSpace(req.Host)
	req.User = strings.TrimSpace(req.User)
	req.RemoteDir = strings.TrimSpace(req.RemoteDir)
	// 目录末尾的斜杠统一去掉，拼路径时不会出现双斜杠
	req.Dir = strings.TrimRight(req.Dir, "/")
	req.RemoteDir = strings.TrimRight(req.RemoteDir, "/")
	if req.Port == 0 {
		req.Port = 22
	}
	if req.Keep <= 0 {
		req.Keep = mirrorKeepDefault
	}
	if req.Keep > mirrorKeepMax {
		req.Keep = mirrorKeepMax
	}
	if msg := req.validate(); msg != "" {
		failJSON(w, msg, 1)
		return
	}

	pub := ""
	if req.Mode == mirrorModeSSH {
		var err error
		pub, err = ensureMirrorKey()
		if err != nil {
			failJSON(w, "密钥生成不出来，看面板日志："+err.Error(), 1)
			return
		}
	}
	req.save()
	db.logOp(sessionOf(r).Username, "设置异地备份", mirrorDescribe(req))
	msg := "记下了。往后的备份会自动多送一份"
	if req.Mode == mirrorModeOff {
		msg = "已关掉，备份只留在本机"
	}
	okJSON(w, map[string]any{"public_key": pub}, msg)
}

// apiBackupMirrorTest 现场试一下能不能通，别等半夜备份失败才知道。
func apiBackupMirrorTest(w http.ResponseWriter, r *http.Request) {
	cfg := loadMirror()
	switch cfg.Mode {
	case mirrorModeOff:
		failJSON(w, "还没选存到哪儿，先选一个再测", 1)
	case mirrorModeDir:
		if _, err := os.Stat(cfg.Dir); err != nil {
			failJSON(w, "这个目录现在读不到："+err.Error()+"。U 盘或 NAS 拔了？", 1)
			return
		}
		probe := filepath.Join(cfg.Dir, ".sanyi-write-test")
		if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
			failJSON(w, "目录在，但写不进去："+err.Error(), 1)
			return
		}
		_ = os.Remove(probe)
		okJSON(w, nil, "通了。这个目录能写，备份能落到这儿")
	case mirrorModeSSH:
		if _, err := ensureMirrorKey(); err != nil {
			failJSON(w, "密钥准备不出来："+err.Error(), 1)
			return
		}
		out, err := mirrorSSHRun(cfg, "echo sanyi-mirror-ok", 40*time.Second)
		if err != nil || !strings.Contains(out, "sanyi-mirror-ok") {
			reason := strings.TrimSpace(out)
			if reason == "" {
				reason = "连不上"
			}
			// 这里把最常见的原因直接说给用户，省得他去搜 ssh 报错
			hint := mirrorHint(reason)
			if hint != "" {
				failJSON(w, hint+"（原始提示："+reason+"）", 1)
				return
			}
			failJSON(w, "连不上："+reason, 1)
			return
		}
		// 通了还要确认目录能建，不然真正传的时候照样失败
		if _, err := mirrorSSHRun(cfg, "mkdir -p "+shQuote(cfg.RemoteDir)+" && test -w "+shQuote(cfg.RemoteDir), 60*time.Second); err != nil {
			failJSON(w, "连上了，但那个目录建不出来或者写不进去，换一个目录试试", 1)
			return
		}
		okJSON(w, nil, "通了。对方认得这把钥匙，目录也能写")
	case mirrorModeS3:
		c, err := newS3Client(cfg)
		if err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		probe := s3Join(s3PrefixOf(cfg), ".sanyi-write-test")
		if err := c.putBytes(probe, []byte("sanyi-mirror-ok")); err != nil {
			failJSON(w, "传不上去："+err.Error(), 1)
			return
		}
		if err := c.deleteKey(probe); err != nil {
			failJSON(w, "能传上去，但删不掉（权限只开了写没开删？）："+err.Error(), 1)
			return
		}
		okJSON(w, nil, "通了。这个桶能传也能删，备份能落到这儿")
	default:
		failJSON(w, "不认识的存放方式", 1)
	}
}

// apiBackupMirrorPush 把最近一份备份立刻推一遍，验证整条路。
func apiBackupMirrorPush(w http.ResponseWriter, r *http.Request) {
	cfg := loadMirror()
	if cfg.Mode == mirrorModeOff {
		failJSON(w, "还没选存到哪儿", 1)
		return
	}
	// 翻台账那一瞬也得有个锁：自己管锁的请求外层没给锁，裸读会和别处的
	// append 抢同一块内存（历史上崩过）。外层给着锁就不要再要，会自己卡死。
	name := ""
	if storeLockSelfManaged(r) {
		storeMu.RLock()
		name = latestBackupFilename()
		storeMu.RUnlock()
	} else {
		name = latestBackupFilename()
	}
	if name == "" {
		failJSON(w, "还没有备份可以推，先做一次备份", 1)
		return
	}
	p, okName := backupArchivePath(name)
	if !okName {
		failJSON(w, "最近那条备份记录里的文件名不对劲（可能是旧包恢复带进来的），先不推。清理掉这条记录再试", 1)
		return
	}
	if _, err := os.Stat(p); err != nil {
		failJSON(w, "最近那份备份文件已经不在本机了（可能被清理过），重新做一次备份再推", 1)
		return
	}
	// 真正的传输在锁外（这条路径已经进了 pathSelfLocked 名单）：
	// 传一份几十上百兆要几分钟，占着全局写锁就是"备份期间整站排队"。
	err := mirrorPush(p)
	// 锁跟着"谁管的锁"走：自己管就现拿一把，外层拿着就直接写，两种都不会重入。
	if storeLockSelfManaged(r) {
		storeMu.Lock()
		defer storeMu.Unlock()
	}
	if err != nil {
		mirrorNote(name, err)
		failJSON(w, "没推成功："+err.Error(), 1)
		return
	}
	mirrorNote(name, nil)
	db.logOp(sessionOf(r).Username, "推送异地备份", name)
	okJSON(w, map[string]string{"file": name}, fmt.Sprintf("推过去了：%s", name))
}

// latestBackupFilename 取最近一份备份的文件名；调用方负责持锁。
func latestBackupFilename() string {
	name := ""
	id := 0
	for i := range db.Backups {
		b := &db.Backups[i]
		if b.ID > id {
			id, name = b.ID, b.Filename
		}
	}
	return name
}

// ===== 原 backup_snapshot.go 的文件头注释 =====
// 恢复前自动留一份快照。
//
// 为什么要这个：点「恢复」是往回倒，倒错了就没有第二次机会。
// 恢复本身会先把网站文件整体挪进回收站、把台账挪进回收站，但那些是"文件级"的退路，
// 面板页面上一时半会儿理不清"回到几分钟前那套站点和账号"。
// 所以恢复动手之前，先把**台账 + 面板自己管的站点配置**打成一个包留下来：
// 倒错了，拿这份包再恢复一次就回到恢复前，站点的域名、证书、端口、到期日全都还在。
//
// 为什么不带上整站文件：
// 1) 恢复前网站文件已经整棵挪进回收站，本身就能退；
// 2) 每次恢复都复制一遍几百兆的站点，盘就是那时候最紧的时候，反而把恢复卡死。
// 真要连文件一起留，用户自己点「新建备份」就行，那是显式动作。

// ===== 原 backup_snapshot.go =====
const (
	preRestoreKind = "pre-restore"
	// 只留最近几份：这东西是"倒错了救命"用的，不是长期归档，
	// 留太多会把盘占满，反而害了下一次恢复。
	preRestoreKeep = 3
)

func preRestorePrefix() string { return "pre-restore-" }

// makePreRestoreSnapshot 留一份恢复前快照，登记进备份列表（跟普通备份一样能下载、能恢复）。
// 出错就返回错误，调用方必须拦下恢复——留不了退路就不该往前冲。
func makePreRestoreSnapshot(user string) (*BackupItem, error) {
	if err := os.MkdirAll(backupsDir(), 0o700); err != nil {
		return nil, fmt.Errorf("备份目录建不起来：%s", err.Error())
	}
	if _, err := os.Lstat(DBPath); err != nil {
		return nil, fmt.Errorf("面板台账读不到（%s）", err.Error())
	}
	base := preRestorePrefix() + time.Now().Format("20060102-150405")
	fname := base + ".tar.gz"
	fpath := filepath.Join(backupsDir(), fname)
	// 同一秒里连着恢复两次（或者页面重发）会撞名：撞了就把名字往后编，
	// 绝不能共用同一个文件——清理旧快照时会把还在用的那份一起删掉。
	for i := 2; ; i++ {
		if _, err := os.Lstat(fpath); os.IsNotExist(err) {
			break
		}
		fname = base + "-" + itoa(i) + ".tar.gz"
		fpath = filepath.Join(backupsDir(), fname)
	}

	entries := []archiveEntry{{src: DBPath, name: "store/store.json"}}
	// 面板自己写的站点配置跟着走：倒回去之后 nginx 里的域名、端口、证书路径要一致
	if st, err := os.Stat(filepath.Join(DataDir, "nginx")); err == nil && st.IsDir() {
		entries = append(entries, archiveEntry{src: filepath.Join(DataDir, "nginx"), name: "nginx"})
	}
	if err := createTarGzOpt(fpath, entries, backupEncryptEnabled()); err != nil {
		_ = os.Remove(fpath)
		_ = os.Remove(fpath + ".part")
		return nil, fmt.Errorf("快照没打成：%s", err.Error())
	}
	st, err := os.Stat(fpath)
	if err != nil {
		_ = os.Remove(fpath)
		return nil, fmt.Errorf("快照打完了却看不见文件：%s", err.Error())
	}
	item := BackupItem{
		ID:        db.next("backups"),
		Filename:  fname,
		Kind:      preRestoreKind,
		Scope:     "恢复前自动留的快照：台账 + 面板站点配置（网站文件在回收站里）",
		Note:      "恢复前自动留的，倒错了拿它再恢复一次就回到恢复前",
		Size:      st.Size(),
		CreatedAt: now(),
	}
	// 快照是"倒错了"唯一的退路。它自己就是坏的，就不该让恢复继续往前冲——
	// 早点拦住，用户还能查清原因；等真倒错了才发现退路是空的，就没救了。
	vs, vmsg := verifyPreRestoreSnapshot(fpath)
	if vs != backupVerifyOK {
		_ = os.Remove(fpath)
		return nil, fmt.Errorf("恢复前快照没验过，这次恢复先不做：%s", vmsg)
	}
	item.VerifyState, item.VerifyMsg, item.VerifiedAt = vs, vmsg, now()
	db.Backups = append(db.Backups, item)
	db.save()
	db.logOp(user, "恢复前留快照", fname+" "+humanSize(item.Size))
	prunePreRestoreSnapshots(preRestoreKeep)
	return &item, nil
}

// prunePreRestoreSnapshots 只留最近 keep 份快照，更老的连文件带记录一起删。
// 普通备份一份都不动。
func prunePreRestoreSnapshots(keep int) {
	var idx []int
	for i := range db.Backups {
		if db.Backups[i].Kind == preRestoreKind {
			idx = append(idx, i)
		}
	}
	if len(idx) <= keep {
		return
	}
	// 按创建时间从旧到新排；时间一样就按编号，别让顺序随机
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0; j-- {
			a, b := db.Backups[idx[j-1]], db.Backups[idx[j]]
			older := b.CreatedAt < a.CreatedAt || (b.CreatedAt == a.CreatedAt && b.ID < a.ID)
			if !older {
				break
			}
			idx[j-1], idx[j] = idx[j], idx[j-1]
		}
	}
	drop := map[int]bool{}
	for _, k := range idx[:len(idx)-keep] {
		drop[db.Backups[k].ID] = true
		if p, ok := backupArchivePath(db.Backups[k].Filename); ok {
			_ = os.Remove(p)
		}
	}
	if len(drop) == 0 {
		return
	}
	kept := db.Backups[:0]
	for _, b := range db.Backups {
		if drop[b.ID] {
			continue
		}
		kept = append(kept, b)
	}
	db.Backups = kept
	db.save()
}

// adoptOrphanBackupFiles 恢复完把盘上留着的包按文件补回台账，返回补了几条。
//
// 为什么不止管快照：一次恢复是把包里那份台账整份换掉，恢复之前之后的那些备份
// 记录全跟着没了，可它们的包还好端端躺在盘上。以前只补 pre-restore- 前缀，
// 于是手动备份的 backup-*.tar.gz、导出的 .sql 全变成"占着盘、列表里看不见"的孤儿：
// 用户想删也没处删，想恢复也找不着，只看见空间一天天少。
//
// 所以扫一遍备份目录，凡是没记录的、而且看得出是面板自己产的东西就补回来：
//   - pre-restore-*.tar.gz 还是老规矩，按最近 3 份只留这些；
//   - 别的 .tar.gz 按整站包认（恢复时本来就照包里的清单说话）；
//   - .sql 按手动导出认——这类不给"恢复"按钮，免得点了只得到一句"解不开这个包"。
//
// 认不出来的文件一律不碰：备份目录虽然归面板管，也不该凭猜收编东西。
func adoptPreRestoreFiles() int {
	ents, err := os.ReadDir(backupsDir())
	if err != nil {
		return 0
	}
	have := map[string]bool{}
	for _, b := range db.Backups {
		have[b.Filename] = true
	}
	added := 0
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if have[name] || strings.HasSuffix(name, ".part") {
			continue
		}
		kind, scope, note := "full", "恢复之后按盘上文件补回来的包：面板台账里已经没有它的记录了", "面板查不到它的来历，恢复时以包里的清单为准"
		switch {
		case strings.HasPrefix(name, preRestorePrefix()) && strings.HasSuffix(name, ".tar.gz"):
			kind = preRestoreKind
			scope = "恢复前自动留的快照：台账 + 面板站点配置（网站文件在回收站里）"
			note = "恢复前自动留的，倒错了拿它再恢复一次就回到恢复前"
		case strings.HasSuffix(name, ".tar.gz"):
			// 手动备份、从异地拉回来的、单文件备份都长得这样，只能按整站包认
		case strings.HasSuffix(name, ".sql"):
			kind = "dbexport"
			scope = "手动导出的 SQL（恢复之后按盘上文件补回来的）"
			note = "SQL 文件不是整站包，恢复请用 phpMyAdmin 或命令行 source"
		default:
			continue
		}
		st, ierr := e.Info()
		if ierr != nil {
			continue
		}
		db.Backups = append(db.Backups, BackupItem{
			ID:        db.next("backups"),
			Filename:  name,
			Kind:      kind,
			Scope:     scope,
			Note:      note,
			Size:      st.Size(),
			CreatedAt: st.ModTime().Format("2006-01-02 15:04:05"),
		})
		have[name] = true
		added++
	}
	if added > 0 {
		db.save()
		prunePreRestoreSnapshots(preRestoreKeep)
	}
	return added
}

// ===== 原 backup_crypt_health.go 的文件头注释 =====
// 备份加密的"体检"：不等恢复那天才发现打不开，平时就把话说在前面。
//
// 要回答的事只有几样，但每一样出问题都会让人在关键时刻卡住：
// 1) 这台机器有没有钥匙？钥匙文件权限是不是 0600？读得出来吗？
// 2) 盘上那些包，哪些是这把钥匙做的、哪些是别的钥匙做的（别的钥匙 = 现在打不开）；
// 3) 还有多少明文老包（能恢复，但放着就是把站点的文件摆在盘上给人看）；
// 4) 加密开关是不是被人关了。
//
// 输出故意是"人话清单"，页面上直接贴，AI 通过 MCP 也能照着答用户。

// ===== 原 backup_crypt_health.go =====
// backupEncHealthIssue 一条体检结论。Level 只分两档：
// warn = 现在就有麻烦（打不开、权限太宽、开关关了）；
// info = 提醒性质（明文老包、还没钥匙），不吓人。
type backupEncHealthIssue struct {
	Level string `json:"level"`
	Text  string `json:"text"`
}

// backupEncHealthPackage 盘上一个包的概况，给"哪几份打不开"点名用。
type backupEncHealthPackage struct {
	File        string `json:"file"`
	Encrypted   bool   `json:"encrypted"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Short       string `json:"short,omitempty"`
	Size        int64  `json:"size"`
	Openable    bool   `json:"openable"`
}

// readBackupKeyHeader 只读包头，判断这个包是不是加密的、是哪把钥匙做的。
// ok=false 表示读不出来（文件太短/读错误），调用方按"这个包有问题"处理。
func readBackupKeyHeader(path string) (encrypted bool, fp string, ok bool) {
	f, err := os.Open(path) // #nosec G304 -- 本面板自己的备份目录
	if err != nil {
		return false, "", false
	}
	defer f.Close()
	var hdr [20]byte
	n, _ := io.ReadFull(f, hdr[:])
	if n < len(backupEncMagic) || string(hdr[:len(backupEncMagic)]) != backupEncMagic {
		// 不是我们的加密包：明文老包，或者根本不是 tar.gz
		return false, "", n >= 2 && bytes.Equal(hdr[:2], []byte{0x1f, 0x8b})
	}
	if n < 16 {
		return true, "", false
	}
	return true, hex.EncodeToString(hdr[8:16]), true
}

// backupEncryptionHealth 出一份体检结论。只读，不改任何东西。
func backupEncryptionHealth() map[string]any {
	issues := []backupEncHealthIssue{}
	out := map[string]any{}

	key, kerr := backupKeyRead()
	curFP := ""
	switch {
	case kerr == nil:
		curFP = backupKeyFingerprint(key)
		out["has_key"] = true
		out["fingerprint"] = curFP
		out["short"] = backupKeyShort(curFP)
		out["key_file"] = backupKeyPath()
		if st, serr := os.Stat(backupKeyPath()); serr == nil {
			perm := st.Mode().Perm()
			out["key_mode"] = "0" + strconvOctal(int(perm))
			if perm&0o077 != 0 {
				issues = append(issues, backupEncHealthIssue{"warn",
					"钥匙文件的权限太宽（" + "0" + strconvOctal(int(perm)) + "），同组或其他账号能读。改成 600：chmod 600 " + backupKeyPath()})
			}
		}
	case os.IsNotExist(kerr):
		out["has_key"] = false
	default:
		out["has_key"] = false
		out["key_error"] = kerr.Error()
		issues = append(issues, backupEncHealthIssue{"warn",
			"钥匙文件读不出来（" + kerr.Error() + "）。这份文件坏了的话，加密包都打不开；" +
				"要是手上有迁移码，可以在「备份加密」里导入一次把钥匙补回来"})
	}

	// 扫盘上的包
	var pkgs []backupEncHealthPackage
	byFP := map[string][]string{}
	plain := 0
	broken := 0
	if ents, derr := os.ReadDir(backupsDir()); derr == nil {
		for _, e := range ents {
			if e.IsDir() || strings.HasSuffix(e.Name(), ".part") {
				continue
			}
			p := filepath.Join(backupsDir(), e.Name())
			info, ierr := e.Info()
			if ierr != nil {
				continue
			}
			item := backupEncHealthPackage{File: e.Name(), Size: info.Size()}
			enc, fp, ok := readBackupKeyHeader(p)
			item.Encrypted = enc
			if !ok {
				broken++
				item.Openable = false
				issues = append(issues, backupEncHealthIssue{"warn",
					"这份包读不出来，可能传坏了或者不是备份包：" + e.Name()})
			} else if !enc {
				plain++
				item.Openable = true
			} else {
				item.Fingerprint = fp
				item.Short = backupKeyShort(fp)
				item.Openable = curFP != "" && fp == curFP
				byFP[fp] = append(byFP[fp], e.Name())
			}
			pkgs = append(pkgs, item)
		}
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].File < pkgs[j].File })

	total := 0
	for _, v := range byFP {
		total += len(v)
	}
	if pkgs == nil {
		pkgs = []backupEncHealthPackage{}
	}
	out["packages_total"] = len(pkgs)
	out["encrypted_packages"] = total
	out["plain_packages"] = plain
	out["packages"] = pkgs

	// 别的钥匙做的包：现在打开会报"这把钥匙打不开"
	var foreign []string
	for fp, files := range byFP {
		if curFP != "" && fp == curFP {
			continue
		}
		sort.Strings(files)
		foreign = append(foreign, files...)
	}
	if len(foreign) > 0 {
		sort.Strings(foreign)
		names := foreign
		if len(names) > 5 {
			names = append(names[:5], "…等 "+itoa(len(foreign))+" 份")
		}
		out["foreign_packages"] = foreign
		if curFP == "" {
			issues = append(issues, backupEncHealthIssue{"warn",
				"盘上有 " + itoa(len(foreign)) + " 份加密包，但这台机器没有钥匙，现在一份都打不开：" +
					strings.Join(names, "、") + "。把这台机器原来的迁移码导进来就能开（设置 → 备份 → 备份加密 → 导入迁移码）"})
		} else {
			issues = append(issues, backupEncHealthIssue{"warn",
				"有 " + itoa(len(foreign)) + " 份包是别的钥匙做的，现在的钥匙打不开：" +
					strings.Join(names, "、") + "。要开就导那台机器的迁移码（注意：换钥匙以后，原来那把钥匙做的包又会打不开）"})
		}
	}
	if plain > 0 {
		issues = append(issues, backupEncHealthIssue{"info",
			"还有 " + itoa(plain) + " 份明文老包（没有加密）。它们照样能恢复；要是这些是新做的，说明「备份加密」被关过"})
	}
	if !backupEncryptEnabled() {
		issues = append(issues, backupEncHealthIssue{"warn",
			"「备份加密」现在是关着的：以后做的备份是明文包，站点的文件和库密码就摆在盘上。要打开就在同一块里点开关（要输密码）"})
	}
	if curFP == "" && kerr == nil {
		issues = append(issues, backupEncHealthIssue{"info",
			"还没生成钥匙。下一次做备份时会自动生成一把，不用你动手"})
	}
	if len(pkgs) == 0 {
		issues = append(issues, backupEncHealthIssue{"info", "备份目录里还没有包，第一次做备份时会自动加密"})
	}

	verdict := "ok"
	warns := 0
	for _, it := range issues {
		if it.Level == "warn" {
			warns++
		}
	}
	if warns > 0 {
		verdict = "warn"
	}
	out["verdict"] = verdict
	out["warn_count"] = warns
	out["issues"] = issues
	if warns == 0 {
		if len(pkgs) == 0 {
			out["summary"] = "体检过了：还没有备份包，第一次做备份会自动加密"
		} else {
			out["summary"] = "体检过了：" + itoa(len(pkgs)) + " 份包都归这把钥匙管，钥匙文件也在"
		}
	} else {
		out["summary"] = "体检发现 " + itoa(warns) + " 件事要处理，看下面每一条"
	}
	return out
}

// strconvOctal 把权限位写成 600 这种形式，别让页面上出现 384。
func strconvOctal(v int) string {
	if v == 0 {
		return "000"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%8)}, b...)
		v /= 8
	}
	return string(b)
}

// ===== 原 backup_job.go =====
// heavyGate：会长时间动网站文件的大活（备份、恢复、导入）互斥开关。
// 备份改到锁外跑之后，它就可能和「恢复」「导入」同时动同一批文件——
// 那会打出一个半新半旧的包，或者恢复做到一半被覆盖。
//
// 这里用原子开关而不是互斥锁，是因为恢复还在全局写锁里跑、备份在锁外跑，
// 两者若用锁互相等待就会形成锁顺序死锁（A 等 B 的锁，B 等 A 的锁）。
// 原子开关只尝试一次，占不到就立刻告诉用户，不会卡住任何一方。
var heavyGate int32

func claimHeavy() bool {
	return atomic.CompareAndSwapInt32(&heavyGate, 0, 1)
}

func releaseHeavy() {
	atomic.StoreInt32(&heavyGate, 0)
}

// beginHeavy 给大活占坑，占不到返回一句给用户看的话。
func beginHeavy() string {
	if !claimHeavy() {
		return "现在有另一件大活正在跑（备份、恢复或导入），等它干完再来"
	}
	return ""
}

// 备份是面板里最慢的动作：全量要打包所有网站文件，还要逐个库 mysqldump，
// 大站能跑好几分钟。以前它整段跑在全局写锁里——备份期间整站转圈，
// 首页都打不开，用户以为面板死了。
//
// 现在改成后台任务：点一下立刻返回，前端轮询进度。锁只在两个地方短暂拿一下：
//   1) 读台账快照（读锁，毫秒级，拿完就放）
//   2) 写回一条备份记录（写锁，毫秒级）
// 中间最慢的导出和打包全程在锁外跑，别的请求该干嘛干嘛。

type backupJobState struct {
	mu         sync.Mutex
	running    bool
	started    string
	stage      string // 正在干什么，给人看的大白话
	fail       string // 上一次失败的原因
	lastID     int    // 上一次成功的备份 id
	lastMsg    string // 上一次成功的提示
	finishedAt string
}

var backupJob = &backupJobState{}

func (b *backupJobState) begin() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return false
	}
	b.running = true
	b.started = now()
	b.stage = "准备中"
	b.fail = ""
	b.lastID = 0
	b.lastMsg = ""
	b.finishedAt = ""
	return true
}

func (b *backupJobState) setStage(s string) {
	b.mu.Lock()
	b.stage = s
	b.mu.Unlock()
}

func (b *backupJobState) failWith(s string) {
	b.mu.Lock()
	b.fail = s
	b.running = false
	b.finishedAt = now()
	b.mu.Unlock()
}

func (b *backupJobState) succeed(id int, msg string) {
	b.mu.Lock()
	b.lastID = id
	b.lastMsg = msg
	b.running = false
	b.finishedAt = now()
	b.mu.Unlock()
}

func (b *backupJobState) snapshot() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return map[string]any{
		"running":     b.running,
		"started":     b.started,
		"stage":       b.stage,
		"fail":        b.fail,
		"last_id":     b.lastID,
		"last_msg":    b.lastMsg,
		"finished_at": b.finishedAt,
	}
}

// apiBackupStatus 给前端轮询：备份跑到哪一步了、上一次成没成。
func apiBackupStatus(w http.ResponseWriter, r *http.Request) {
	okJSON(w, backupJob.snapshot(), "")
}

// runBackupJob 后台跑一次备份。m 是请求体（goroutine 独占，不会再被改）。
func runBackupJob(m map[string]any, rel, user string) {
	// 占不到坑说明有恢复/导入正在动文件，这次直接作罢，别两边搅在一起
	if msg := beginHeavy(); msg != "" {
		backupJob.failWith(msg)
		return
	}
	defer releaseHeavy()
	// 后台 goroutine 不在 HTTP 的 recoverPanic 保护内，panic 不接住会让整个面板进程崩掉，
	// 而且任务状态会永远卡在 running。这里把 panic 转成一次失败，进程不挂、状态不卡死。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("备份任务 panic: %v", r)
			backupJob.failWith("备份任务出了内部错误，已自动停下，看面板日志排查")
		}
	}()

	ts := time.Now().Format("20060102-150405")
	fname := "backup-" + ts + ".tar.gz"
	fpath := filepath.Join(backupsDir(), fname)

	kind, note, scope := "full", "全部网站文件和面板台账", ""
	var entries []archiveEntry

	if rel != "" {
		p, err := safePath(rel)
		if err != nil {
			backupJob.failWith("无权访问这个路径")
			return
		}
		entries = append(entries, archiveEntry{p, "files/" + filepath.ToSlash(rel)})
		kind, note = "path", rel
	} else {
		backupJob.setStage("读取要备份的东西")
		storeMu.RLock()
		plan, msg := parseBackupPlan(m)
		storeMu.RUnlock()
		if plan == nil {
			backupJob.failWith(msg)
			return
		}
		// entries() 会把每个库导出成 SQL（慢），必须在锁外做
		backupJob.setStage("导出数据库")
		ent, man, err := plan.entries()
		defer os.RemoveAll(filepath.Join(DataDir, "tmp-sql"))
		defer os.RemoveAll(filepath.Join(DataDir, "tmp-manifest"))
		if err != nil {
			backupJob.failWith("备份准备失败：" + err.Error())
			return
		}
		entries = ent
		kind = man.Kind
		scope = plan.scopeDesc()
		note = scope
	}

	backupJob.setStage("打包中（网站文件 + 数据库），大站要等一会儿")
	// 备份包里有证书私钥和库密码，落盘就加密（钥匙不存在会当场生成一把）。
	if err := createTarGzOpt(fpath, entries, backupEncryptEnabled()); err != nil {
		_ = os.Remove(fpath)
		backupJob.failWith("备份失败：" + err.Error())
		return
	}
	// 包里可能有证书私钥和库密码，只给 root 读写
	_ = os.Chmod(fpath, 0o600)
	info, _ := os.Stat(fpath)
	var size int64
	if info != nil {
		size = info.Size()
	} else {
		size = 0
	}

	// 落盘就验一遍：读整包是慢活，放在锁外做，别占着台账锁
	vstate, vmsg := verifyBackupPackage(fpath)
	verifiedAt := ""
	if vstate != backupVerifyNone {
		verifiedAt = now()
	}

	// 只有写台账这一下才拿全局写锁
	storeMu.Lock()
	item := BackupItem{
		ID: db.next("backups"), Filename: fname, Kind: kind, Scope: scope, Note: note,
		Size: size, CreatedAt: now(),
		VerifyState: vstate, VerifyMsg: vmsg, VerifiedAt: verifiedAt,
	}
	db.Backups = append(db.Backups, item)
	// 到手就核一次总量上限：超了从最老的删，刚做的这份永远留
	pruned, freed := pruneSiteBackupsTo(capLimitBytes(setCapSiteMB, capSiteDefaultMB))
	if pruned > 0 {
		db.logOp(user, "按上限清旧备份", itoa(pruned)+" 个，腾出 "+humanSize(freed))
	}
	db.save()
	db.logOp(user, "创建备份", fname+" "+scope)
	storeMu.Unlock()
	// 台账变了，存储总览的缓存跟着作废
	invalidateStorageCache()

	hint := "备份完成，存在面板自己的备份目录里（" + humanSize(size) + "）"
	if kind == "selective" {
		hint = "备份完成（" + humanSize(size) + "）。这个包里可能有证书私钥和库密码，别放网盘"
	}
	if pruned > 0 {
		hint += "；按上限清掉了 " + itoa(pruned) + " 个更老的，腾出 " + humanSize(freed)
	}
	// 开了"备份存到别处"就先送一份，再报完成：这样"备份完成"这句话出口的时候，
	// 另一份已经在路上或者已经明确知道没送到。送失败不改这次备份的结果，只多一句说明。
	if msg := mirrorPushWithin(fpath); msg != "" {
		hint += "；" + msg
	}
	backupJob.succeed(item.ID, hint)
}

// ===== 原 backup_crypt_api.go 的文件头注释 =====
// 备份加密的几个界面接口：看状态、要迁移码、导迁移码、开关。
//
// 一条铁律：迁移码就是钥匙本体，看它必须再输一遍当前密码。
// 光有登录态不够——机器没锁屏、会话还热着，别人走过来就能把钥匙抄走，
// 那这层加密就只防住了硬盘，没防住人。

// ===== 原 backup_crypt_api.go =====
// backupEncState 当前状态，给页面显示用。
func backupEncState() map[string]any {
	key, err := backupKeyRead()
	out := map[string]any{
		"enabled": backupEncryptEnabled(),
		"has_key": err == nil,
	}
	if err == nil {
		fp := backupKeyFingerprint(key)
		out["fingerprint"] = fp
		out["short"] = backupKeyShort(fp)
		out["key_file"] = backupKeyPath()
	} else if !os.IsNotExist(err) {
		out["key_error"] = err.Error()
	}
	// 顺带数一下盘上有几份包是加密的、几份还是明文，让他心里有数
	var enc, plain int
	if ents, derr := os.ReadDir(backupsDir()); derr == nil {
		for _, e := range ents {
			if e.IsDir() {
				continue
			}
			if backupFileEncrypted(backupsDir() + string(os.PathSeparator) + e.Name()) {
				enc++
			} else {
				plain++
			}
		}
	}
	out["encrypted_packages"] = enc
	out["plain_packages"] = plain
	return out
}

func apiBackupEncryptionState(w http.ResponseWriter, r *http.Request) {
	okJSON(w, backupEncState(), "")
}

// apiBackupEncryptionCheck 加密体检：只读，出人话清单。
// 放在 GET 上、不要求再输密码——它不吐钥匙，只吐"哪几份包现在打不开"。
func apiBackupEncryptionCheck(w http.ResponseWriter, r *http.Request) {
	okJSON(w, backupEncryptionHealth(), "")
}

// requireUserPassword 再验一遍当前登录人的密码。不通过就直接回话并返回 false。
func requireUserPassword(w http.ResponseWriter, r *http.Request, pw string) bool {
	pw = strings.TrimSpace(pw)
	if pw == "" {
		failJSON(w, "输一下你现在的登录密码", 1)
		return false
	}
	s := sessionOf(r)
	// 这里**千万不能再加 storeMu 的锁**：这四个接口挂在 apiAuth 下面，
	// 外层 storeGuard 进门前已经把锁拿住了（GET 读锁、POST 写锁）。
	// 再 RLock 一次就是自己等自己——POST 那条会永久卡死，页面转圈。
	// 直接读 db 才对：锁在外面，量也只有一个账号。
	u := db.userByID(s.UID)
	var hash string
	if u != nil {
		hash = u.Password
	}
	if u == nil || !checkPassword(hash, pw) {
		failJSON(w, "密码不对，再试一次", 1)
		return false
	}
	return true
}

// apiBackupEncryptionCode 把迁移码给出来。要密码。
func apiBackupEncryptionCode(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	if !requireUserPassword(w, r, strVal(m, "password")) {
		return
	}
	key, err := backupKeyEnsure()
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	fp := backupKeyFingerprint(key)
	db.logOp(sessionOf(r).Username, "查看备份迁移码", backupKeyShort(fp))
	okJSON(w, map[string]any{
		"code":        migrationCode(key),
		"fingerprint": fp,
		"short":       backupKeyShort(fp),
	}, "这串就是钥匙本体，别发群里、别贴工单，抄到纸上锁起来")
}

// apiBackupEncryptionImport 导入迁移码，把钥匙换成本地这把。
//
// 已经有一把钥匙、而且跟新来的不一样时，必须显式 confirm：
// 换钥匙等于"以前那些包当场打不开"，这种破坏性的事不能因为手滑就发生。
func apiBackupEncryptionImport(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	if !requireUserPassword(w, r, strVal(m, "password")) {
		return
	}
	newKey, err := parseMigrationCode(strVal(m, "code"))
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	newFP := backupKeyFingerprint(newKey)

	oldKey, oldErr := backupKeyRead()
	if oldErr == nil {
		oldFP := backupKeyFingerprint(oldKey)
		if oldFP == newFP {
			okJSON(w, map[string]any{"fingerprint": newFP, "short": backupKeyShort(newFP)}, "这把钥匙跟现在用的一模一样，不用导")
			return
		}
		if strVal(m, "confirm") != "1" {
			failJSON(w, "这台机器现在用的是另一把钥匙（指纹 "+backupKeyShort(oldFP)+"）。"+
				"换过去以后，用旧钥匙做的备份包就再也打不开了。确认要换，就勾上「我知道旧包会打不开」再来一次", 1)
			return
		}
	} else if !os.IsNotExist(oldErr) {
		failJSON(w, oldErr.Error(), 1)
		return
	}

	// 原子替换：先写临时文件再 rename，中途断电最多是没换成，不会半把钥匙
	tmp := backupKeyPath() + ".new"
	if err := os.WriteFile(tmp, []byte(base64.StdEncoding.EncodeToString(newKey)+"\n"), 0o600); err != nil {
		failJSON(w, "钥匙写不进去（"+err.Error()+"）", 1)
		return
	}
	if err := os.Rename(tmp, backupKeyPath()); err != nil {
		_ = os.Remove(tmp)
		failJSON(w, "钥匙换不上（"+err.Error()+"）", 1)
		return
	}
	_ = os.Chmod(backupKeyPath(), 0o600)
	db.logOp(sessionOf(r).Username, "导入备份迁移码", "指纹 "+backupKeyShort(newFP))
	okJSON(w, map[string]any{"fingerprint": newFP, "short": backupKeyShort(newFP)},
		"钥匙换好了（指纹 "+backupKeyShort(newFP)+"）。以前用旧钥匙做的包打不开了，需要的话把它们导回去再恢复")
}

// apiBackupEncryptionToggle 加密开关。关掉只影响"以后做的包"，已经加密的包照样能读。
func apiBackupEncryptionToggle(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	if !requireUserPassword(w, r, strVal(m, "password")) {
		return
	}
	if strVal(m, "enabled") == "1" {
		if _, err := backupKeyEnsure(); err != nil {
			failJSON(w, err.Error(), 1)
			return
		}
		settingSet("backup_encrypt", "1")
		db.logOp(sessionOf(r).Username, "打开备份加密", "")
		db.save()
		okJSON(w, nil, "以后做的备份都会加密；以前的包不受影响，照样能恢复")
		return
	}
	settingSet("backup_encrypt", "0")
	db.logOp(sessionOf(r).Username, "关闭备份加密", "")
	db.save()
	okJSON(w, nil, "以后做的备份是明文包。已经加密的包还能正常恢复，只是别再往不安全的地方放了")
}
