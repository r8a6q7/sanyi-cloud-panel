package panel

// 备份与恢复：把应用（反代托管那一套）也带进去。
//
// 真机上验出来的洞（2026-12-29）：建了应用、做全量备份，包检查结果只有站点，
// 应用一条都没有——域名、反代、专用账号、守护单元全得在新机器上手工重来。
// 用户以为「整机搬家用」的包，搬过去应用全没了。
//
// 这一轮补的是：
//   1. 清单里带应用那一条台账（域名、端口、路径、启动命令、工作目录）
//   2. 程序目录在网站目录里的，文件一起带走
//   3. 恢复时按本机情况重建：反代配置、专用账号、systemd 单元（内存上限重算）
//
// 故意不带的、以及为什么：
//   - 程序目录在 /home /opt /srv 的：家目录可能好几个 G，还夹着 .ssh 这类东西，
//     不该进备份包。台账照记，包说明里写清楚「程序文件自己拷」。
//   - systemd 单元原文：内存上限是按本机内存和已有应用分摊算的，照抄过来就是错的。
//   - nginx 反代那份 conf：靠台账重新生成更可靠，抄旧的可能跟本机证书、路径对不上。

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// appRestoreDir 恢复时这条应用的程序目录落在哪儿。
//
// 优先级：
//  1. 包里带了文件（WebSub 非空）：落到本机网站目录 + 那一层相对段。
//     存相对不存绝对，就是为了换机器时能跟着本机的网站目录走。
//  2. 台账里的工作目录还在，或者它落在允许的根下面（/www /opt /srv /home）：沿用。
//  3. 都不行：退回网站目录下的同名子目录——至少能建出来，不会往系统目录里写。
func appRestoreDir(m manifestApp) string {
	// 兜底总是这条路：网站目录 + 洗干净的名字。包里给的东西再离谱，也落在网站目录里。
	fallback := filepath.Join(NginxWebRoot, safeFileBase(m.Name))
	if sub := strings.TrimSpace(m.WebSub); sub != "" {
		if p, ok := safeSubJoin(NginxWebRoot, sub); ok {
			return p
		}
		return fallback
	}
	if wd := strings.TrimSpace(m.WorkDir); wd != "" {
		// 安全边界不因为「写在备份里」就放开：只认白名单根下面的目录。
		// 这里不能只判"这个目录存在"——恶意包把 workdir 写成 /etc，那目录当然存在。
		if err := appSvcValidateWorkDir(wd); err == nil {
			return wd
		}
	}
	return fallback
}

// safeSubJoin 把备份包里记的相对段拼到 base 下面。
//
// 备份包是外部文件，可能是别人给的、也可能被改过。清单里写 web_sub="../.."，
// 拼出来的目录就跑到网站目录外面去了，恢复时还会往那儿 MkdirAll、往里写程序文件。
// 所以拼完必须复核仍在 base 内，否则这个段一律不认，由调用方退回安全兜底。
func safeSubJoin(base, sub string) (string, bool) {
	sub = strings.TrimSpace(sub)
	if sub == "" {
		return "", false
	}
	if filepath.IsAbs(filepath.FromSlash(sub)) {
		return "", false
	}
	p := filepath.Join(base, filepath.FromSlash(sub))
	if !withinDir(p, base) {
		return "", false
	}
	return p, true
}

// rewriteAppCommand 启动命令里把工作目录写死了的（/www/order/server），
// 换机器后目录变了就得跟着改：不改的话单元指向一个不存在的文件，服务一起来就退，
// 用户看到的是「建好了、但一起来就退」，去查命令、查依赖，就是想不到路径。
func rewriteAppCommand(cmd, oldDir, newDir string) string {
	oldDir = strings.TrimSpace(oldDir)
	newDir = strings.TrimSpace(newDir)
	if oldDir == "" || newDir == "" || oldDir == newDir || !strings.Contains(cmd, oldDir) {
		return cmd
	}
	return strings.ReplaceAll(cmd, oldDir, newDir)
}

// chownAppTree 把程序目录整体交给专用账号。
// 不交给它的话，服务能启动但写不了自己的日志和缓存——过两天才发现「怎么保存不了」。
func chownAppTree(dir, user string) error {
	// 目录不在就别回"交好了"：文件一个都没交过去，程序起不来也写不了日志，
	// 而调用方会把它当成成功。
	if !dirExists(dir) {
		return fmt.Errorf("程序目录不在了（%s）", dir)
	}
	u, err := sisoLookup(user)
	if err != nil || u == nil {
		return fmt.Errorf("找不到专用账号 %s", user)
	}
	uid, e1 := strconv.Atoi(u.Uid)
	gid, e2 := strconv.Atoi(u.Gid)
	if e1 != nil || e2 != nil {
		return fmt.Errorf("专用账号 %s 的 uid/gid 读不出来", user)
	}
	var firstErr error
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		// #nosec G122 -- 用 Lchown：只改链接自己的属主，不跟进去改它指向的东西
		if e := os.Lchown(p, uid, gid); e != nil && firstErr == nil {
			firstErr = e
		}
		return nil
	})
	if firstErr != nil {
		return fmt.Errorf("%s（专用账号 %s）", firstErr, user)
	}
	return nil
}

// appPrecheck 应用那几条的预检。inPlace 表示这是自选包在本机就地恢复：
// 同名应用不算冲突，那就是要盖回去的对象。
func appPrecheck(man *backupManifest, inPlace bool) []importIssue {
	out := []importIssue{}
	for _, m := range man.Apps {
		name := strings.ToLower(strings.TrimSpace(m.Name))
		if !appNameRe.MatchString(name) {
			out = append(out, importIssue{"block", fmt.Sprintf("应用名「%s」不合法（小写字母开头、字母数字短横线、2~32 位），这一条跳不过去", m.Name)})
			continue
		}
		exists := false
		for _, a := range db.Apps {
			if a.Name == name {
				exists = true
				break
			}
		}
		if exists {
			if !inPlace {
				out = append(out, importIssue{"block", fmt.Sprintf("应用名「%s」这台机器上已经有了，先改名或删掉再导", name)})
				continue
			}
			out = append(out, importIssue{"warn", fmt.Sprintf("应用「%s」这台机器上已经有了：会把程序文件盖回去、配置按现在的台账重发，域名和端口不动", name)})
		}
		for _, s := range db.Sites {
			if s.Name == name && !exists {
				out = append(out, importIssue{"block", fmt.Sprintf("应用「%s」和本机的网站重名，两者共用一套配置目录，先给网站改名", name)})
			}
		}
		if strings.TrimSpace(m.Domain) == "" {
			out = append(out, importIssue{"block", fmt.Sprintf("应用「%s」在清单里没有域名，没法建", name)})
			continue
		}
		if !exists {
			if why := appDomainConflict(m.Domain, 0); why != "" {
				out = append(out, importIssue{"block", "应用「" + name + "」建不了：" + why})
			}
		}
		if strings.TrimSpace(m.Target) == "" {
			out = append(out, importIssue{"block", fmt.Sprintf("应用「%s」没记后端端口，没法建", name)})
		} else if _, err := parseAppTarget(m.Target); err != nil {
			out = append(out, importIssue{"warn", fmt.Sprintf("应用「%s」原来的后端端口 %s 在这台机器上用不了（%s）。这一条会换成手动方式重建，端口要你自己改", name, m.Target, err.Error())})
		}
		if strings.TrimSpace(m.FilesSub) == "" {
			out = append(out, importIssue{"warn", fmt.Sprintf("应用「%s」的程序文件没进包（原目录不在网站目录里），恢复只重建台账和配置，程序要自己拷过去", name)})
		}
		if strings.EqualFold(strings.TrimSpace(m.Run), appSvcRunService) && !exists {
			if !appSvcSystemdReady() {
				out = append(out, importIssue{"warn", fmt.Sprintf("应用「%s」原来由面板管着进程，这台机器没有 systemd，只能按「自己跑」恢复", name)})
			}
		}
	}
	return out
}

// importOneApp 按清单重建一条应用：建目录 → 拷程序文件 → 建账号（需要的话）→
// 发反代配置 → 装守护单元 → 落台账。
//
// 顺序跟建站一个道理：先把配置弄能用了再往里放东西，出问题能一眼看出是哪一步。
// 跟建站不一样的一点：配置发布成功后再装服务，服务装不上不撤配置——
// 反代的用途是「程序自己在跑也能访问」，程序起不来不等于反代该删。
func importOneApp(m manifestApp, xdir string) (*App, string) {
	name := strings.ToLower(strings.TrimSpace(m.Name))
	if !appNameRe.MatchString(name) {
		return nil, "应用名不合法，跳过"
	}
	for _, a := range db.Apps {
		if a.Name == name {
			return nil, "这台机器上已经有同名应用「" + name + "」，跳过"
		}
	}
	for _, s := range db.Sites {
		if s.Name == name {
			return nil, "这台机器上有同名网站「" + name + "」，跳过（两者共用一套配置目录）"
		}
	}
	if strings.TrimSpace(m.Domain) == "" {
		return nil, "清单里没有域名，跳过"
	}
	if why := appDomainConflict(m.Domain, 0); why != "" {
		return nil, why
	}
	target, terr := parseAppTarget(m.Target)
	if terr != nil {
		return nil, "后端地址在这台机器上用不了：" + terr.Error()
	}
	path, perr := normalizeAppPath(m.Path)
	if perr != nil {
		return nil, perr.Error()
	}

	run := appSvcRunManual
	if strings.EqualFold(strings.TrimSpace(m.Run), appSvcRunService) {
		run = appSvcRunService
	}
	wd := appRestoreDir(m)
	cmd := ""
	if run == appSvcRunService {
		cmd = rewriteAppCommand(strings.TrimSpace(m.Command), strings.TrimSpace(m.WorkDir), wd)
		if err := appSvcValidateWorkDir(wd); err != nil {
			return nil, "工作目录不合规：" + err.Error()
		}
		if strings.TrimSpace(cmd) == "" {
			run = appSvcRunManual
		}
	}

	if err := os.MkdirAll(wd, 0o755); err != nil {
		return nil, "程序目录建不起来：" + err.Error()
	}
	notes := []string{}
	if src := strings.TrimSpace(m.FilesSub); src != "" {
		full, ok := safeSubJoin(xdir, src)
		if !ok {
			notes = append(notes, "包里写的程序文件位置越界，没照它拷")
		} else if fi, err := os.Stat(full); err != nil || !fi.IsDir() {
			notes = append(notes, "包里写着有程序文件但找不着，目录是空的")
		} else if err := copyTree(full, wd); err != nil {
			return nil, "程序文件没拷完：" + err.Error()
		} else if run == appSvcRunService {
			if err := appSvcEnsureUser(name); err == nil {
				_ = chownAppTree(wd, appSvcUserName(name))
			}
		}
	} else {
		notes = append(notes, "程序文件没在包里，"+wd+" 是空目录，要把程序自己拷进去")
	}

	// 清单里记的库，只在这台机器台账里真有这个库时才挂上。
	// 库的数据在 sql/ 那份 dump 里，恢复顺序上库可能还没导回来；
	// 没挂上就把话说清楚，别让人以为应用连库这事自己会好。
	dbName := strings.TrimSpace(m.Db)
	if dbName != "" && appDbRecord(dbName) == nil {
		notes = append(notes, "它原来连的库「"+dbName+"」在这台机器上还没有，先把库恢复出来，再点「改」挑一次")
		dbName = ""
	}

	a := App{Name: name, Kind: "proxy", Domain: m.Domain, Path: path, Target: target,
		Status: 1, CreatedAt: now(), Run: run, Db: dbName}
	if run == appSvcRunService {
		a.Command = cmd
		a.WorkDir = wd
	}
	a.ID = db.next("apps")
	if err := publishApp(a); err != nil {
		return nil, "反代配置没发出去：" + err.Error()
	}

	via := "自己跑"
	if run == appSvcRunService {
		totalMB, _ := readMemInfo()
		limitMB, limitNote := appSvcMemPlan(int(totalMB), appSvcAllocatedMB())
		if err := appSvcInstall(a, limitMB); err != nil {
			// 服务装不上就按「自己跑」记：台账写 service 而机器上没有单元，
			// 下次开机谁也不知道该信哪个。反代留着，程序用户自己起。
			a.Run = appSvcRunManual
			a.Command = ""
			a.WorkDir = ""
			notes = append(notes, "守护服务没装上（"+err.Error()+"），按「自己跑」记着了，程序要你自己起")
		} else {
			via = "面板管进程"
			if limitMB > 0 {
				notes = append(notes, "内存上限 "+mbText(limitMB))
			} else if limitNote != "" {
				notes = append(notes, limitNote)
			}
			if w := appSvcBootWarn(a.Name); w != "" {
				notes = append(notes, w)
			}
		}
	}

	if a.Db != "" {
		if p, err := writeAppEnv(a); err != nil {
			notes = append(notes, "连库参数没写成："+err.Error())
		} else {
			notes = append(notes, "连库参数写在 "+p)
		}
	}
	db.Apps = append(db.Apps, a)
	db.save()
	msg := "应用已重建（" + via + "）：" + a.Domain + " → " + a.Target
	if len(notes) > 0 {
		msg += "。" + strings.Join(notes, "；")
	}
	return &a, msg
}

// restoreAppInPlace 本机已经有了这条应用：把程序文件盖回去、配置按现有台账重发。
//
// 为什么不照清单里的域名端口改台账：自选包恢复的约定是「只换内容不换地址」，
// 台账在这台机器上已经能用（域名解析、证书都对着它），改地址等于把能用的东西弄坏。
func restoreAppInPlace(cur App, m manifestApp, xdir string) (bool, string) {
	notes := []string{}
	if src := strings.TrimSpace(m.FilesSub); src != "" {
		full, ok := safeSubJoin(xdir, src)
		if !ok {
			notes = append(notes, "包里写的程序文件位置越界，文件保持原样")
		} else if fi, err := os.Stat(full); err != nil || !fi.IsDir() {
			notes = append(notes, "包里没有这条应用的程序文件，文件保持原样")
		} else {
			dir := appDir(cur)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return false, "程序目录建不起来：" + err.Error()
			}
			moved, trashed, err := swapInTree(full, dir, false)
			if err != nil {
				return false, err.Error()
			}
			notes = append(notes, fmt.Sprintf("文件已盖回（%d 项，%d 项旧的进了回收站）", moved, trashed))
			if cur.Run == appSvcRunService {
				if err := chownAppTree(dir, appSvcUserName(cur.Name)); err != nil {
					notes = append(notes, "文件属主没改成专用账号（"+err.Error()+"），程序写日志、缓存可能失败")
				}
			}
		}
	} else {
		notes = append(notes, "包里没带这条应用的程序文件，只按台账重发了配置")
	}
	// 库密码在这台机器上可能跟原来那台不一样：参数文件按本机台账重写一遍，
	// 不从包里照抄（包里那份是原机器的密码，抄过来就是连不上）。
	if cur.Db != "" {
		if p, err := writeAppEnv(cur); err != nil {
			notes = append(notes, "连库参数没重写："+err.Error())
		} else {
			notes = append(notes, "连库参数按这台机器的库重写了："+p)
		}
	}
	if err := publishApp(cur); err != nil {
		return false, "文件回来了，但反代配置没发出去：" + err.Error()
	}
	notes = append(notes, "反代配置按现在的台账重新发布")
	if cur.Run == appSvcRunService {
		totalMB, _ := readMemInfo()
		limitMB, _ := appSvcMemPlan(int(totalMB), appSvcAllocatedMBExcept(cur.Name))
		if err := appSvcInstall(cur, limitMB); err != nil {
			notes = append(notes, "守护服务重装失败："+err.Error()+"，程序要你自己起")
		} else {
			notes = append(notes, "守护服务按这台机器的内存重算后重装了")
		}
	}
	return true, strings.Join(notes, "；")
}
