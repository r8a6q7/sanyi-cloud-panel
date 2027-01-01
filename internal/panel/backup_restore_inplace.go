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
package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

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
