package panel

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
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

// 自选包的恢复。
//
// 导入（搬家）和恢复是两件事，以前共用一套"按清单补建"的流程，于是撞了个大坑：
// 站还在的时候点恢复，预检直接报"网站名「x」这台机器上已经有了，先改名或删掉再导"。
// 可用户最常干的就是"站还在，我要把它倒回昨天那份备份"——这一拦，自选包基本没法恢复。
//
// 这里的口径：
//  1. 台账里有同名站点 → **就地盖回去**：包里的文件替换站目录里的同名文件（旧文件进回收站），
//     配置按现在台账（域名、端口、PHP）重新生成并发布。台账一个字段都不动——
//     自选包本来就不带台账，恢复它不该改站点归属、到期日这些。
//  2. 台账里没有同名站点 → 才走搬家那套（建目录、写配置、登记台账）。
//  3. 同名库 → 就地导入这份 SQL（旧数据被覆盖）；没有同名库 → 才新建。

// findSiteByName 按站名找台账记录。
func findAppByName(name string) *App {
	name = strings.ToLower(strings.TrimSpace(name))
	for i := range db.Apps {
		if db.Apps[i].Name == name {
			return &db.Apps[i]
		}
	}
	return nil
}

func findSiteByName(name string) *Site {
	for i := range db.Sites {
		if db.Sites[i].Name == name {
			return &db.Sites[i]
		}
	}
	return nil
}

// precheckRestore 自选包恢复前的检查。
// 跟 precheckImport 的区别只有一条，但很关键：同名站点 / 同名库**不是冲突**，
// 那就是"就地盖回去"的对象；只有包里缺东西、盘不够、PHP 版本不对这些才拦。
func precheckRestore(man *backupManifest, xdir string) []importIssue {
	out := []importIssue{}

	for _, s := range man.Sites {
		src := filepath.Join(xdir, "files", s.Name)
		if _, err := os.Stat(src); err != nil {
			out = append(out, importIssue{"block",
				fmt.Sprintf("包里没有「%s」的网站文件，恢复过去是个空站", s.Name)})
			continue
		}
		if findSiteByName(s.Name) != nil {
			// 就地恢复：先让人知道现在的文件要去回收站
			out = append(out, importIssue{"warn",
				fmt.Sprintf("「%s」这台机器上已经有了：会就地把文件盖回去，现在的文件先挪进回收站（能捞回来）；域名、端口、PHP、归属这些台账不变", s.Name)})
			continue
		}
		// 站不在了才要新建，这时 PHP 版本对不上就是真问题
		if s.PHP == 1 {
			if s.PHPVersion == "" {
				out = append(out, importIssue{"warn",
					fmt.Sprintf("「%s」的备份包里没记 PHP 版本（旧格式）。恢复时会用本机版本，程序对不上可能白屏", s.Name)})
			} else if phpSocketFor(s.PHPVersion) == "" {
				have := []string{}
				for _, v := range scanPHPVersions() {
					if v.Socket != "" {
						have = append(have, v.Version)
					}
				}
				out = append(out, importIssue{"warn",
					fmt.Sprintf("「%s」原来跑 PHP %s，这台机器没有这个版本的 FPM（本机只有：%s）。这一个站会恢复失败，其他项照常",
						s.Name, s.PHPVersion, strings.Join(have, "、"))})
			}
		}
	}

	for _, d := range man.Databases {
		sql := filepath.Join(xdir, "sql", d.Name+".sql")
		_, statErr := os.Stat(sql)
		rec := findDatabaseByName(d.Name)
		switch {
		case rec != nil && statErr != nil:
			out = append(out, importIssue{"warn",
				fmt.Sprintf("同名库「%s」在，但包里没有它的数据文件，这个库这次不会被改动", d.Name)})
		case rec != nil:
			out = append(out, importIssue{"warn",
				fmt.Sprintf("同名库「%s」在：会把这包里的数据导进去，库里现在的数据被覆盖", d.Name)})
		case statErr != nil:
			out = append(out, importIssue{"warn",
				fmt.Sprintf("清单里有库「%s」但包里没有它的数据文件，只能建个空库", d.Name)})
		}
	}

	for _, j := range man.Crons {
		if !cronTimingValid(j.Timing) {
			out = append(out, importIssue{"warn",
				fmt.Sprintf("任务「%s」的时间格式不对（%s），会被跳过", j.Name, j.Timing)})
		}
	}

	if size := dirSize(xdir); size > 0 {
		if free := freeBytes(); free > 0 && free < size*3 {
			out = append(out, importIssue{"block",
				fmt.Sprintf("磁盘不够：包解开约 %s，这台机器只剩 %s", humanSize(size), humanSize(free))})
		}
	}

	if len(man.Certs) > 0 {
		out = append(out, importIssue{"warn",
			fmt.Sprintf("包里带了 %d 张证书。证书和域名绑死，换了机器建议去「网站加密锁」重新申请，这里不会自动装", len(man.Certs))})
	}
	// 应用：同名就地盖回，不同名按导入那套检查
	out = append(out, appPrecheck(man, true)...)

	return out
}

// runRestoreSteps 自选包恢复：站还在就就地盖，站不在才按清单新建。
func runRestoreSteps(r *http.Request, xdir string, man *backupManifest, clearExtra bool) []importStep {
	steps := []importStep{}
	newSites := map[string]Site{}

	for _, s := range man.Sites {
		if cur := findSiteByName(s.Name); cur != nil {
			ok, msg := restoreSiteInPlace(*cur, filepath.Join(xdir, "files", s.Name), clearExtra)
			steps = append(steps, importStep{"site", s.Name, ok, msg})
			newSites[s.Name] = *cur
			continue
		}
		st, msg := importOneSite(r, s, xdir)
		steps = append(steps, importStep{"site", s.Name, st != nil, msg})
		if st != nil {
			newSites[s.Name] = *st
		}
	}

	for _, d := range man.Databases {
		sql := filepath.Join(xdir, "sql", d.Name+".sql")
		rec := findDatabaseByName(d.Name)
		if rec != nil {
			if _, err := os.Stat(sql); err != nil {
				steps = append(steps, importStep{"db", d.Name, false, "包里的数据文件不见了，这个库保持原样没动"})
				continue
			}
			// 台账里记着这个库、机器上其实已经没了（客户手删过、或者换了台机器恢复）。
			// 不管的话就是往一个不存在的库里灌：一句"没导回去"，谁也看不出去哪儿修。
			if !dbExistsOnServer(d.Name) {
				if cerr := recreateDatabaseFromRecord(*rec); cerr != nil {
					steps = append(steps, importStep{"db", d.Name, false, "这台机器上已经没有这个库了，重建也没成：" + cerr.Error()})
					continue
				}
				if err := importDatabase(*rec, sql); err != nil {
					steps = append(steps, importStep{"db", d.Name, false, "库重建好了，但数据没灌进去：" + err.Error()})
					continue
				}
				steps = append(steps, importStep{"db", d.Name, true, "这台机器上原本没这个库，重建了一个再把数据导进去的"})
				continue
			}
			if err := importDatabase(*rec, sql); err != nil {
				steps = append(steps, importStep{"db", d.Name, false, err.Error()})
				continue
			}
			steps = append(steps, importStep{"db", d.Name, true, "已就地导回同名库（旧数据被这份覆盖）"})
			continue
		}
		ok, msg := importOneDB(d, xdir, newSites)
		steps = append(steps, importStep{"db", d.Name, ok, msg})
	}

	for _, j := range man.Crons {
		ok, msg := importOneCron(j)
		steps = append(steps, importStep{"cron", j.Name, ok, msg})
	}

	for _, m := range man.Apps {
		// 容器型走自己那条：没有程序目录、没有守护单元，套原生程序那套只会
		// 得到一条反代还在、后面没人听的应用。
		if appManifestContainer(m) {
			if cur := findAppByName(m.Name); cur != nil {
				ok, msg := restoreAppContainerInPlace(*cur, m)
				steps = append(steps, importStep{"app", m.Name, ok, msg})
				continue
			}
			st, msg := importOneAppContainer(m, sessionOf(r).Username)
			steps = append(steps, importStep{"app", m.Name, st != nil, msg})
			continue
		}
		if cur := findAppByName(m.Name); cur != nil {
			ok, msg := restoreAppInPlace(*cur, m, xdir)
			steps = append(steps, importStep{"app", m.Name, ok, msg})
			continue
		}
		st, msg := importOneApp(m, xdir)
		steps = append(steps, importStep{"app", m.Name, st != nil, msg})
	}

	// 站和库都落定了，最后统一对一遍 WordPress 地址。
	// 不能在建站那一步做：那时库还没导回来，读 siteurl 读到的是"表不存在"。
	// 恢复出来的站端口/域名常常变了（80 被占会换端口），库里记的还是老地址，
	// 一打开就被 301 甩回去——站回来了、页面打不开，用户只会说"恢复没成功"。
	// 这里在 storeGuard 的写锁里，只能用 Locked 那份。
	for i := range steps {
		if steps[i].Kind != "site" || !steps[i].OK {
			continue
		}
		s, ok := newSites[steps[i].Name]
		if !ok {
			continue
		}
		if _, note := syncWordPressForSiteLocked(s); note != "" {
			steps[i].Msg += "。" + note
		}
	}
	return steps
}

// dbExistsOnServer 这个库名在真实的 MariaDB 上还在不在。
// 台账和机器是两回事：客户可能手删过库，也可能刚从别的机器恢复过来。
func dbExistsOnServer(name string) bool {
	real, err := realDatabaseNames()
	if err != nil {
		// 连库都查不了，别硬说"没有"，交给后面导入那步如实报错。
		return true
	}
	return real[name]
}

// restoreSiteInPlace 把包里的站文件盖回已有站点目录，再把配置按台账重新发一遍。
//
// 配置为什么不照包里的 .conf 抄：自选包不带台账，抄一份旧配置回来，端口/域名
// 可能跟现在的台账对不上，面板显示一个样、nginx 跑一个样。按台账重生成，
// 两边永远一致；顺手还修掉了"配置被改坏、站打不开"这种要恢复的常见起因。
func restoreSiteInPlace(site Site, srcDir string, clearExtra bool) (bool, string) {
	root := siteRoot(site)
	if fi, err := os.Stat(srcDir); err != nil || !fi.IsDir() {
		return false, "包里没有这个站的文件，跳过"
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return false, "站目录建不起来：" + err.Error()
	}

	moved, trashed, err := swapInTree(srcDir, root, clearExtra)
	if err != nil {
		return false, err.Error()
	}
	// 两件事互不牵连，谁坏了说谁：属主不对只是后台传图/写缓存会失败，
	// 配置没发出去才是站打不开。任何一件失败都不该把另一件跳过去。
	var problems []string
	if err := regenerateSiteConf(site); err != nil {
		problems = append(problems, "配置没重新发布（"+err.Error()+"），去「网站」页点一下保存就能修好")
	}
	if err := chownSiteTree(site.Name, root); err != nil {
		problems = append(problems, "文件属主没改过来（"+err.Error()+"），后台传图、写缓存可能会失败")
	}
	base := fmt.Sprintf("文件已盖回（%d 项，%d 项旧的进了回收站）", moved, trashed)
	if clearExtra {
		base += "，站里多出来的也挪进回收站了"
	}
	if len(problems) > 0 {
		return true, base + "，但有两件事要处理：" + strings.Join(problems, "；")
	}
	return true, base + "，配置按现在的台账重新发布，站点能直接打开"
}

// swapInTree 把 srcRoot 下的每一个条目挪到 dstRoot，同名先挪进回收站。
// 只并这一层、不整体替换目录：站点目录本身（属主、权限、目录 inode）保持不变，
// 站里别人的东西也不会因为"目录被换掉"而莫名消失。
//
// clearExtra 为 true 时，把 dstRoot 里"包里根本没有"的条目也挪进回收站——
// 这是为"站被人塞了乱七八糟的东西、要回到备份那一刻"准备的。默认不开：
// 恢复的本意是把备份放回去，不是把站清空；包要是只备了某个目录（不是整站），
// 一清就会把站里该留的东西也清走。
//
// 两样东西永远不动，不管开不开：
//   - .well-known/：证书验证要往这里写文件，清了下次续期就过不去；
//   - .user.ini：PHP 的运行参数，是环境的东西，不属于站点内容。
//
// 清走的都进回收站，能捞回来——真清错了也还有一次机会。
func swapInTree(srcRoot, dstRoot string, clearExtra bool) (moved, trashed int, err error) {
	children, rerr := os.ReadDir(srcRoot)
	if rerr != nil {
		return 0, 0, fmt.Errorf("包里的站目录读不出来：%v", rerr)
	}
	want := make(map[string]bool, len(children))
	for _, c := range children {
		want[c.Name()] = true
	}
	if clearExtra {
		if dsts, derr := os.ReadDir(dstRoot); derr == nil {
			for _, d := range dsts {
				if want[d.Name()] {
					continue
				}
				if d.Name() == ".well-known" || d.Name() == ".user.ini" {
					continue
				}
				if _, terr := moveToTrash(filepath.Join(dstRoot, d.Name())); terr != nil {
					return moved, trashed, fmt.Errorf("站里多出来的东西没挪进回收站（%s），为防恢复出一半已停下", d.Name())
				}
				trashed++
			}
		}
	}
	for _, c := range children {
		from := filepath.Join(srcRoot, c.Name())
		to := filepath.Join(dstRoot, c.Name())
		if _, lerr := os.Lstat(to); lerr == nil {
			if _, terr := moveToTrash(to); terr != nil {
				return moved, trashed, fmt.Errorf("当前文件没挪进回收站（%s），为防覆盖已停止", c.Name())
			}
			trashed++
		}
		if rerr := os.Rename(from, to); rerr != nil {
			// 跨盘（站点目录在另一块盘）时 rename 会失败，退回逐个拷
			if cerr := copyTree(from, to); cerr != nil {
				return moved, trashed, fmt.Errorf("文件归位失败（%s），原文件在回收站里", c.Name())
			}
		}
		moved++
	}
	return moved, trashed, nil
}

// regenerateSiteConf 按台账里这个站的现状渲染一份配置，写下去并发布。
func regenerateSiteConf(site Site) error {
	root := siteRoot(site)
	if dr := strings.TrimSpace(site.DocRoot); dr != "" {
		root = dr
	}
	conf, err := renderNginxConf(site.Name, site.Domain, root, site.Port,
		site.PHPEnabled, site.PHPVersion, site.ForceHTTPS == 1, nginxOpts{PreferWWW: site.PreferWWW, Sock: sitePHPSock(site), Adv: site.Adv})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return err
	}
	localConf := filepath.Join(nginxConfDir(), site.Name+".conf")
	if err := os.WriteFile(localConf, []byte(conf), 0o644); err != nil {
		return err
	}
	return publishNginxFn(site.Name, localConf)
}

// publishNginxFn 抽成变量，测试里能替掉——发布要真 nginx，测试机上没装也能测逻辑。
var publishNginxFn = publishNginx

// 备份包落盘加密。
//
// 为什么要有这一层：备份包里装着网站源码、证书私钥、数据库账号密码，是全盘最敏感的东西。
// 以前这些包就是明文 tar.gz，只要备份目录被人拿到（对象存储密钥泄露、异地副本落到别人机器、
// 运维把包发给别人排查），等于把整站连钥匙一起递出去。这里把它变成"面板自己有把钥匙，
// 包在盘上就是密文；要恢复、要下载、要导出，面板自动解开给你"。
//
// 几个定死的口径：
//  1. 钥匙单独一个文件 DataDir/backups.key（0600），**不进 store.json**。
//     store.json 会被打进备份包，钥匙要是在里面，加密就白做了。
//  2. 老包（明文）照旧能恢复：读的时候嗅开头 8 个字节，不是我们的魔数就当明文放过。
//     不搞一次性全量转格式那套，转一半断电就是全废。
//  3. 换机器/重装靠「迁移码」把钥匙带过去。迁移码是 base32 的钥匙本体，不是口令，
//     拿到就等于拿到钥匙，所以面板上要看它必须先输一遍当前密码。
//  4. 包头上带钥匙指纹：钥匙不对时当场说"钥匙不匹配"，而不是解到一半报"包坏了"。

const (
	// backupEncMagic 是密文包的开头。明文包开头是 gzip 的 1f 8b，绝不会撞上。
	backupEncMagic = "SANYIBK1"
	// backupEncChunk 单块明文大小。1MB 一块：内存稳，GCM 的块开销可以忽略。
	backupEncChunk = 1 << 20
	backupKeyBytes = 32
)

// backupKeyPath 钥匙文件位置：跟数据放一起，但不在 backups 目录里，
// 免得有人把整个 backups 目录拷走时连钥匙一起拷走。
func backupKeyPath() string { return filepath.Join(DataDir, "backups.key") }

// backupKeyRead 读钥匙。没钥匙返回 os.ErrNotExist（调用方据此判断"这台机器还没生成过"）。
func backupKeyRead() ([]byte, error) {
	b, err := os.ReadFile(backupKeyPath()) // #nosec G304 -- 固定路径：数据目录下的 backups.key
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != backupKeyBytes {
		return nil, fmt.Errorf("钥匙文件坏了（%s）：内容是空的或者不是 32 字节，别删别改，找技术支持", backupKeyPath())
	}
	return key, nil
}

// backupKeyEnsure 拿钥匙，没有就当场生一把。
// 用 O_EXCL 建文件：两个请求同时第一次跑备份时，只有一个能建成，另一个读到对方那把，
// 不会出现"两把钥匙、各自加密一半包"的灾难。
func backupKeyEnsure() ([]byte, error) {
	if key, err := backupKeyRead(); err == nil {
		return key, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, backupKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("生不出钥匙（系统随机源不可用）：%w", err)
	}
	if err := os.MkdirAll(DataDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(backupKeyPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			// 抢输了，别人刚建好，读他的
			return backupKeyRead()
		}
		return nil, fmt.Errorf("钥匙存不下来（%s）：%w", backupKeyPath(), err)
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		_ = os.Remove(backupKeyPath())
		return nil, fmt.Errorf("钥匙写不进去：%w", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	_ = os.Chmod(backupKeyPath(), 0o600)
	return key, nil
}

// backupKeyFingerprint 钥匙指纹，8 字节十六进制。
// 放在包头上，用来一眼判断"这把钥匙对不对"，不用真解密。
func backupKeyFingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

// backupKeyShort 给界面看的一小段指纹（前 8 位），够区分两把钥匙了。
func backupKeyShort(fp string) string {
	if len(fp) <= 8 {
		return fp
	}
	return fp[:8]
}

// backupKeyFingerprintBytes 包头里存的那 8 字节
func backupKeyFingerprintBytes(key []byte) []byte {
	sum := sha256.Sum256(key)
	return sum[:8]
}

// ---------- 迁移码 ----------

// migrationCode 把钥匙编成能打印、能抄、能发微信的一串字符。
// 形如 SYBK1-K7QM-3XPD-...，52 个有效字符（32 字节 base32），中间用短横线分块方便人对。
//
// 说清楚它是什么：这串字符**就是钥匙本身**，不是口令、不是哈希。
// 谁拿到它，谁就能解开你所有备份包。所以界面上看它要再输一遍密码。
func migrationCode(key []byte) string {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	raw := strings.ToUpper(enc.EncodeToString(key))
	var b strings.Builder
	b.WriteString("SYBK1-")
	for i, r := range raw {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// parseMigrationCode 反向还原。错在哪要说清楚：长度不对、字符不对、校验不过，
// 三种错给人的处理办法不一样，不能都笼统说"格式不对"。
func parseMigrationCode(code string) ([]byte, error) {
	clean := strings.ToUpper(strings.TrimSpace(code))
	clean = strings.NewReplacer("-", "", " ", "", "\n", "", "\r", "", "\t", "", "—", "", "－", "").Replace(clean)
	clean = strings.TrimPrefix(clean, "SYBK1")
	if clean == "" {
		return nil, errors.New("这串迁移码是空的")
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	key, err := enc.DecodeString(clean)
	if err != nil {
		return nil, errors.New("迁移码里有不认识的字符（只认 0-9 和 A-Z，除了 0、1、8、9 以外的数字也不会有），对着原文再抄一遍")
	}
	if len(key) != backupKeyBytes {
		return nil, fmt.Errorf("迁移码长度不对：解出来 %d 字节，应该是 %d 字节，八成是少抄或多抄了一段", len(key), backupKeyBytes)
	}
	return key, nil
}

// ---------- 加密写 ----------

// backupEncWriter 把明文流加密后写进 w。Close 时补一个"结束块"，读的一头才知道到哪儿停。
type backupEncWriter struct {
	w     io.Writer
	aead  cipher.AEAD
	nonce []byte // 12 字节：前 4 字节随机前缀 + 后 8 字节块序号
	seq   uint64
	buf   []byte
	// 攒满一块再加密：小文件（几百字节的清单）也只会产生一块，不会一个字节一个 GCM 块
}

func newBackupEncWriter(w io.Writer, key []byte) (*backupEncWriter, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	prefix := make([]byte, 4)
	if _, err := rand.Read(prefix); err != nil {
		return nil, err
	}
	// 包头：魔数 + 钥匙指纹 + 4 字节随机前缀
	hdr := make([]byte, 0, 20)
	hdr = append(hdr, []byte(backupEncMagic)...)
	hdr = append(hdr, backupKeyFingerprintBytes(key)...)
	hdr = append(hdr, prefix...)
	if _, err := w.Write(hdr); err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	copy(nonce[:4], prefix)
	return &backupEncWriter{w: w, aead: aead, nonce: nonce, buf: make([]byte, 0, backupEncChunk)}, nil
}

func (e *backupEncWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		space := backupEncChunk - len(e.buf)
		take := len(p)
		if take > space {
			take = space
		}
		e.buf = append(e.buf, p[:take]...)
		p = p[take:]
		written += take
		if len(e.buf) == backupEncChunk {
			if err := e.flushChunk(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (e *backupEncWriter) flushChunk() error {
	binary.BigEndian.PutUint64(e.nonce[4:], e.seq)
	e.seq++
	ct := e.aead.Seal(nil, e.nonce, e.buf, nil)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ct)))
	if _, err := e.w.Write(lenBuf[:]); err != nil {
		return err
	}
	if _, err := e.w.Write(ct); err != nil {
		return err
	}
	e.buf = e.buf[:0]
	return nil
}

// Close 收尾：有剩下的明文就先打一块，最后写一个长度 0 的结束标记。
func (e *backupEncWriter) Close() error {
	if len(e.buf) > 0 {
		if err := e.flushChunk(); err != nil {
			return err
		}
	}
	var end [4]byte
	_, err := e.w.Write(end[:])
	return err
}

// ---------- 解密读 ----------

// backupEncReader 按块解密。一次只留一块明文在内存里。
type backupEncReader struct {
	r     io.Reader
	aead  cipher.AEAD
	nonce []byte
	seq   uint64
	plain []byte
	done  bool
}

func newBackupEncReader(r io.Reader, key []byte) (*backupEncReader, error) {
	hdr := make([]byte, 20)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, fmt.Errorf("备份包开头读不全，这个文件可能传坏了")
	}
	if string(hdr[:8]) != backupEncMagic {
		return nil, fmt.Errorf("这不是本面板的加密备份包")
	}
	if key == nil {
		return nil, errNoBackupKey
	}
	if want := backupKeyFingerprintBytes(key); string(hdr[8:16]) != string(want) {
		return nil, fmt.Errorf("%s（包上的指纹 %s，这台机器的钥匙是 %s）",
			errKeyMismatchText, hex.EncodeToString(hdr[8:16]), backupKeyFingerprint(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	copy(nonce[:4], hdr[16:20])
	return &backupEncReader{r: r, aead: aead, nonce: nonce}, nil
}

var (
	errNoBackupKey = errors.New("这个备份包是加密的，但这台机器上没有钥匙（backups.key 不在了）。" +
		"把原来那台机器的迁移码导进来再恢复：设置 → 备份加密 → 导入迁移码")
	errKeyMismatchText = "这把钥匙打不开这个包。" +
		"这包是老机器/别的机器做的，把那台机器的迁移码导进来就能开：设置 → 备份加密 → 导入迁移码"
)

func (d *backupEncReader) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.done {
			return 0, io.EOF
		}
		var lenBuf [4]byte
		if _, err := io.ReadFull(d.r, lenBuf[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return 0, fmt.Errorf("备份包在中间断了（没读到结束标记），文件不完整")
			}
			return 0, err
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		if n == 0 {
			d.done = true
			return 0, io.EOF
		}
		if n > backupEncChunk+64 { // 一块最大不超过 1MB + GCM 的 16 字节 tag，超了就是文件坏了
			return 0, fmt.Errorf("备份包里有一块长度不对（%d 字节），文件坏了", n)
		}
		ct := make([]byte, n)
		if _, err := io.ReadFull(d.r, ct); err != nil {
			return 0, fmt.Errorf("备份包在中间断了（有一块没读全），文件不完整")
		}
		binary.BigEndian.PutUint64(d.nonce[4:], d.seq)
		d.seq++
		pt, err := d.aead.Open(nil, d.nonce, ct, nil)
		if err != nil {
			return 0, fmt.Errorf("备份包解不开（第 %d 块校验不过）：文件被改过，或者钥匙不对", d.seq)
		}
		d.plain = pt
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	return n, nil
}

// ---------- 对上层的一层薄膜 ----------

// backupFileEncrypted 嗅一下这个文件是不是我们加密过的包。
// 只读 8 个字节，几微秒，列表页逐条判断也不卡。
func backupFileEncrypted(path string) bool {
	f, err := os.Open(path) // #nosec G304 G703 -- 路径是备份目录 + 面板生成或校验过的包名
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [8]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == backupEncMagic
}

// openBackupPlain 打开一个备份包，拿到的永远是**明文 tar.gz**（已经解好密）。
// 明文老包原样返回。上层（解包、下载、导出）都不用自己判断加没加密。
//
// 注意：这里读不出来会返回人话错误（没钥匙 / 钥匙不对 / 包坏了），
// 调用方直接把 err.Error() 给用户看，别再包一层"操作失败"。
func openBackupPlain(path string) (io.ReadCloser, error) {
	f, err := os.Open(path) // #nosec G304 G703 -- 路径是备份目录 + 面板生成或校验过的包名
	if err != nil {
		return nil, err
	}
	var magic [8]byte
	n, _ := io.ReadFull(f, magic[:])
	if n < 8 || string(magic[:]) != backupEncMagic {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	key, kerr := backupKeyRead()
	if kerr != nil {
		f.Close()
		if os.IsNotExist(kerr) {
			return nil, errNoBackupKey
		}
		return nil, kerr
	}
	dr, derr := newBackupEncReader(f, key)
	if derr != nil {
		f.Close()
		return nil, derr
	}
	return &plainReadCloser{Reader: dr, closer: f}, nil
}

type plainReadCloser struct {
	io.Reader
	closer io.Closer
}

func (p *plainReadCloser) Close() error { return p.closer.Close() }

// backupEncryptEnabled 现在做的备份要不要加密。
// 口径：钥匙存在就加密（装了就有）；有人显式在设置里关了就不加密（内部测试、或者他要给别人明文包）。
// 注意"没有钥匙"不等于"不加密"——做备份时会先备份KeyEnsure 生一把。
func backupEncryptEnabled() bool {
	if db != nil && db.getSetting("backup_encrypt") == "0" {
		return false
	}
	return true
}
