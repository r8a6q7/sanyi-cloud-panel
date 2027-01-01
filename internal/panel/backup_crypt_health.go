// 备份加密的"体检"：不等恢复那天才发现打不开，平时就把话说在前面。
//
// 要回答的事只有几样，但每一样出问题都会让人在关键时刻卡住：
// 1) 这台机器有没有钥匙？钥匙文件权限是不是 0600？读得出来吗？
// 2) 盘上那些包，哪些是这把钥匙做的、哪些是别的钥匙做的（别的钥匙 = 现在打不开）；
// 3) 还有多少明文老包（能恢复，但放着就是把站点的文件摆在盘上给人看）；
// 4) 加密开关是不是被人关了。
//
// 输出故意是"人话清单"，页面上直接贴，AI 通过 MCP 也能照着答用户。
package panel

import (
	"bytes"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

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
