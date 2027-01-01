package panel

// 对象存储那条路的接口：看里面有什么、拉一份回来。
//
// 为什么"拉回来"要单独做：备份能不能救回来，只有真拉回来一次才知道。
// 只写不读的异地备份，出事那天才发现密码错了、桶是别的账号的，等于没有。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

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
