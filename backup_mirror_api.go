package main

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
		"last_at":    db.Settings["mirror_last_at"],
		"last_ok":    db.Settings["mirror_last_ok"],
		"last_err":   db.Settings["mirror_last_err"],
		"last_file":  db.Settings["mirror_last_file"],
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
		if _, err := mirrorSSHRun(cfg, "mkdir -p '"+cfg.RemoteDir+"' && test -w '"+cfg.RemoteDir+"'", 60*time.Second); err != nil {
			failJSON(w, "连上了，但那个目录建不出来或者写不进去，换一个目录试试", 1)
			return
		}
		okJSON(w, nil, "通了。对方认得这把钥匙，目录也能写")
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
	var latest *BackupItem
	for i := range db.Backups {
		b := &db.Backups[i]
		if latest == nil || b.ID > latest.ID {
			latest = b
		}
	}
	if latest == nil {
		failJSON(w, "还没有备份可以推，先做一次备份", 1)
		return
	}
	p := filepath.Join(backupsDir(), latest.Filename)
	if _, err := os.Stat(p); err != nil {
		failJSON(w, "最近那份备份文件已经不在本机了（可能被清理过），重新做一次备份再推", 1)
		return
	}
	if err := mirrorPush(p); err != nil {
		mirrorNote(latest.Filename, err)
		failJSON(w, "没推成功："+err.Error(), 1)
		return
	}
	mirrorNote(latest.Filename, nil)
	db.logOp(sessionOf(r).Username, "推送异地备份", latest.Filename)
	okJSON(w, map[string]string{"file": latest.Filename}, fmt.Sprintf("推过去了：%s", latest.Filename))
}
