package panel

// 数据库定时导出也往异地送一份。
//
// 为什么单独一层：整站备份包那边已经接好了"备份存到别处"，但数据库导出没接——
// 这是个漏洞。库里的数据才是每天在变、最赔不起的东西，而它又特别小（几 MB），
// 往异地送几乎不占带宽，性价比比整站包高得多。
//
// 目标路径单独开 dbbackups/<库名>/ 一层，不跟整站包混在一起：
// 整站包几十上百 MB、按 keep 份清；混着放的话，谁清谁都会清错对象。
//
// 送失败只记一笔，绝不影响本地那份——本地是底线，异地是加分。

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// dbMirrorNameRe 库名只允许这套字符。库名在建库时就校验过，
// 这里再挡一道是因为它要拼进对方的 shell 命令里——多一道校验不吃亏。
var dbMirrorNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`)

func dbMirrorDir(base, dbName string) string {
	return filepath.Join(base, "dbbackups", dbName)
}

// dbBackupMirrorPush 把一份刚做好的 .sql 送到异地，并在那边只留 keep 份。
// cfg 由调用方在持锁时取好传进来，避免这里再去读全局配置。
func dbBackupMirrorPush(cfg mirrorCfg, localPath, dbName string, keep int) error {
	if cfg.Mode == mirrorModeOff {
		return nil
	}
	if !dbMirrorNameRe.MatchString(dbName) {
		return fmt.Errorf("库名里有不认识的字符（%s），不敢拼到对方命令里，这次没送", dbName)
	}
	if keep < 1 {
		keep = 1
	}
	switch cfg.Mode {
	case mirrorModeDir:
		return dbMirrorPushDir(cfg, localPath, dbName, keep)
	case mirrorModeSSH:
		return dbMirrorPushSSH(cfg, localPath, dbName, keep)
	case mirrorModeS3:
		return dbMirrorPushS3(cfg, localPath, dbName, keep)
	}
	return nil
}

// dbMirrorPushDir 复制到目标目录下的 dbbackups/<库名>/。
func dbMirrorPushDir(cfg mirrorCfg, localPath, dbName string, keep int) error {
	dstDir := dbMirrorDir(cfg.Dir, dbName)
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return fmt.Errorf("异地目录建不出来：%v", err)
	}
	dst := filepath.Join(dstDir, filepath.Base(localPath))
	in, err := os.Open(localPath) // #nosec G304 -- 本面板自己刚生成的备份文件
	if err != nil {
		return fmt.Errorf("读不到刚做好的导出：%v", err)
	}
	defer in.Close()
	// 先写 .part 再改名：传到一半断了，对方目录里不会出现一个看着像完整的半个 SQL
	tmp := dst + ".part"
	out, err := os.Create(tmp) // #nosec G304 -- 目标目录由管理员在面板里填，已过 cleanAbsDir
	if err != nil {
		return fmt.Errorf("异地目录写不进去：%v", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("复制到一半失败：%v", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("复制完落盘失败：%v", err)
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("落到异地目录时出错：%v", err)
	}
	dbMirrorPruneDir(dstDir, dbName, keep)
	return nil
}

// dbMirrorPruneDir 异地目录里只留这个库最近 keep 份。
// 只认 <库名>-YYYYMMDD-HHMM(-N).sql 这种名字，别人放进去的一概不碰。
func dbMirrorPruneDir(dir, dbName string, keep int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type it struct {
		name string
		mod  time.Time
	}
	var files []it
	for _, e := range ents {
		if e.IsDir() || !dbBackupFileNameOK(dbName, e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, it{name: e.Name(), mod: info.ModTime()})
	}
	if len(files) <= keep {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for _, f := range files[keep:] {
		_ = os.Remove(filepath.Join(dir, f.name))
	}
}

// dbMirrorPushSSH 传到另一台服务器，目标 dbbackups/<库名>/，那边只留 keep 份。
func dbMirrorPushSSH(cfg mirrorCfg, localPath, dbName string, keep int) error {
	if _, err := ensureMirrorKey(); err != nil {
		return fmt.Errorf("密钥准备不出来：%v", err)
	}
	remoteDir := dbMirrorDir(cfg.RemoteDir, dbName)
	if out, err := mirrorSSHRun(cfg, "mkdir -p "+shQuote(remoteDir), 60*time.Second); err != nil {
		if h := mirrorHint(out); h != "" {
			return fmt.Errorf("%s", h)
		}
		return fmt.Errorf("对方机器上建目录失败：%v", err)
	}
	target := cfg.User + "@" + cfg.Host + ":" + remoteDir + "/"
	args := mirrorSSHArgs(cfg, "-P", "-C", localPath, target)
	out, code, err := runArgs("scp", args, mirrorCopyTimeout(localPath))
	if err != nil || code != 0 {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = "传不完（网络断了，或者对方空间不够）"
		}
		if h := mirrorHint(msg); h != "" {
			return fmt.Errorf("%s", h)
		}
		return fmt.Errorf("%s", msg)
	}
	// 那边按时间排序，只留最近 keep 份。
	// tail -n +N 是 POSIX 标准的写法，比 head -n -N 在各家 coreutils 上更保险。
	pruneCmd := "cd " + shQuote(remoteDir) + " && ls -1t " + shQuote(dbName+"-") + "*.sql 2>/dev/null | tail -n +" +
		itoa(keep+1) + " | while IFS= read -r f; do rm -f -- \"$f\"; done"
	_, _ = mirrorSSHRun(cfg, pruneCmd, 60*time.Second)
	return nil
}

// noteDBMirror 记下数据库导出最近一次送异地的情况。
// 单独一套键，不跟整站备份包的 mirror_last_* 抢那几行——
// 两边混着写的话，页面上"最后一次成功"会一会儿是 tar 一会儿是 sql，谁也看不懂。
// 写设置必须持全局写锁，这里在后台 goroutine 里跑，没有中间件替它拿锁。
func noteDBMirror(file string, err error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	settingUpdate(func(m map[string]string) {
		m["dbmirror_last_at"] = now()
		m["dbmirror_last_file"] = file
		if err == nil {
			m["dbmirror_last_ok"] = "1"
			m["dbmirror_last_err"] = ""
		} else {
			m["dbmirror_last_ok"] = "0"
			m["dbmirror_last_err"] = msg
		}
	})
	db.save()
}
