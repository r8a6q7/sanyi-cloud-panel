// 备份加密的几个界面接口：看状态、要迁移码、导迁移码、开关。
//
// 一条铁律：迁移码就是钥匙本体，看它必须再输一遍当前密码。
// 光有登录态不够——机器没锁屏、会话还热着，别人走过来就能把钥匙抄走，
// 那这层加密就只防住了硬盘，没防住人。
package panel

import (
	"encoding/base64"
	"net/http"
	"os"
	"strings"
)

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
