package panel

// 备份存到别处——接口层：读配置、保存、测连接、立刻推一次。

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
