// 文件管理的“管辖范围”。
//
// 以前文件管理只有管理员能进，看到的是整个网站根目录（/www/wwwroot 下所有站）。
// 现在要放开给站点管理员，麻烦就来了：同一套接口、同一个进程、同一份 root 权限，
// 稍有一条路径没卡住，他就能翻别人家的站、甚至读 /etc。
//
// 所以这里把“这个请求能碰哪一块”算成一个值（filesScope），
// 所有文件接口都只认它给出来的 base；safePath/withinBase 那套字符串校验
// 全部换成“相对 base 解析 + os.Root 句柄”（见 safefs.go）。
//
// 谁能碰哪：
//   - 管理员：整个网站根目录 NginxWebRoot（跟以前一样）
//   - 站点管理员：只能是 OwnerID 等于自己的那些站，一次锁一个站（?site=ID）
//   - 客户（只读身份）：一点不给，接口直接拒
//   - API 令牌：绑了单站的令牌只能碰那一个站；全局令牌按管理员算
package panel

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// filesScope 一次请求能碰的目录范围。
type filesScope struct {
	// Base 这个请求所有路径的根。空串表示没法用（没分到站之类）。
	Base string
	// SiteID/SiteName 站点管理员当前锁定的站；管理员为 0。
	SiteID   int
	SiteName string
	// Locked 是不是“只能在站内活动”（站点管理员、单站令牌）。
	Locked bool
	// Choices 站点管理员可供切换的站（前端下拉用）。
	Choices []Site
}

var errFilesNoSite = errors.New("no site for files")
var errFilesNeedPick = errors.New("need pick site")
var errFilesNotMine = errors.New("site not mine")

// filesSiteParam 前端把当前操作的站放在 ?site= 上，所有文件接口都带。
//
// 只认查询串，绝不碰 r.FormValue：传文件、解压这两条路是按流读 multipart 的，
// FormValue 会先把整个请求体解析一遍（超过 32MB 还要落 /tmp），
// 之后 MultipartReader 直接报"called twice"，传文件就成了
// 「没收到文件内容（浏览器可能太旧）」——这句错话会把人带偏。
func filesSiteParam(r *http.Request) int {
	v := strings.TrimSpace(r.URL.Query().Get("site"))
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// filesScopeOf 算出这次请求的管辖范围。返回错误时调用方必须直接拒掉。
func filesScopeOf(r *http.Request) (filesScope, error) {
	// 单站点令牌：只能碰它绑定的那一个站，别的站连名字都不给看
	if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
		for i := range db.Sites {
			s := db.Sites[i]
			if s.ID == tok.SiteID {
				return filesScope{Base: siteRoot(s), SiteID: s.ID, SiteName: s.Name, Locked: true}, nil
			}
		}
		return filesScope{}, errFilesNoSite
	}

	// 只认台账里的活人：会话里那份角色不作数（账号被删、降级后旧 Cookie 还在）。
	u := currentUser(r)
	if u == nil {
		return filesScope{}, errFilesNoSite
	}
	if u.Role == RoleAdmin {
		return filesScope{Base: NginxWebRoot}, nil
	}
	if u.Role != RoleSite {
		// 客户是只读身份，文件管理一点不给
		return filesScope{}, errFilesNoSite
	}

	mine := visibleSites(r)
	if len(mine) == 0 {
		return filesScope{}, errFilesNoSite
	}
	if id := filesSiteParam(r); id > 0 {
		for i := range mine {
			if mine[i].ID == id {
				s := mine[i]
				return filesScope{Base: siteRoot(s), SiteID: s.ID, SiteName: s.Name,
					Locked: true, Choices: mine}, nil
			}
		}
		// 点了别人的站：不告诉他是谁，只说没有
		return filesScope{}, errFilesNotMine
	}
	if len(mine) > 1 {
		return filesScope{Choices: mine}, errFilesNeedPick
	}
	s := mine[0]
	return filesScope{Base: siteRoot(s), SiteID: s.ID, SiteName: s.Name,
		Locked: true, Choices: mine}, nil
}

// pathIn 把前端给的相对（或站内绝对）路径换算成绝对路径，越界就报权限错。
// 逻辑跟老的 safePath 一致，只是根目录由 scope 决定。
func (sc filesScope) pathIn(rel string) (string, error) {
	if sc.Base == "" {
		return "", os.ErrPermission
	}
	if rel == "" {
		rel = "."
	}
	base, err := filepath.Abs(sc.Base)
	if err != nil {
		return "", err
	}
	// 用户从别处复制来一个完整路径时，别把它当相对路径又拼一层：
	// /www/wwwroot/site 会被拼成 /www/wwwroot/www/wwwroot/site，看着"创建成功"，
	// 目录却不在他看的地方。落在根内的绝对路径直接认，根外的照旧拒绝。
	if filepath.IsAbs(rel) {
		clean := filepath.Clean(rel)
		switch {
		case clean == string(filepath.Separator):
			// 有人习惯把根写成 "/"。这本来就是根，不是"跑到外面"。
			rel = "."
		case withinDir(clean, base):
			if r, e := filepath.Rel(base, clean); e == nil {
				rel = r
			}
		default:
			return "", os.ErrPermission
		}
	}
	p, err := filepath.Abs(filepath.Join(base, rel))
	if err != nil {
		return "", err
	}
	if !withinDir(p, base) {
		return "", os.ErrPermission
	}
	// 软链二次校验：目录里可能本来就放着符号链接（如 current -> releases/x），
	// 只看字面路径会被软链带出根，进而以 root 身份读写 /etc 等目录。
	realBase := base
	if rb, e := filepath.EvalSymlinks(base); e == nil {
		realBase = rb
	}
	if rp, e := filepath.EvalSymlinks(p); e == nil {
		if !withinDir(rp, realBase) {
			return "", os.ErrPermission
		}
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(p)); e == nil && !withinDir(rp, realBase) {
		return "", os.ErrPermission
	}
	return p, nil
}

// within 二次确认最终路径没越界（防符号链接/边界写法）。
func (sc filesScope) within(p string) bool {
	if sc.Base == "" {
		return false
	}
	base, err := filepath.Abs(sc.Base)
	if err != nil {
		return false
	}
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	if !withinDir(ap, base) {
		return false
	}
	realBase := base
	if rb, e := filepath.EvalSymlinks(base); e == nil {
		realBase = rb
	}
	if rp, e := filepath.EvalSymlinks(ap); e == nil {
		if !withinDir(rp, realBase) {
			return false
		}
	} else if rp, e := filepath.EvalSymlinks(filepath.Dir(ap)); e == nil && !withinDir(rp, realBase) {
		return false
	}
	return true
}

// outsideMsg 路径越界时给用户的话。管理员看到的是"整个网站目录"，
// 站点管理员只该听到"你自己网站目录"，别把别人的范围说漏嘴。
func (sc filesScope) outsideMsg(rel string) string {
	if sc.Locked {
		return "只能看你自己网站目录里的东西，像 " + rel + " 这种不在范围内的，面板不给看"
	}
	return "只能看网站目录里的东西。像 " + rel + " 这种服务器系统路径，面板不碰；要看请用命令行上去看"
}

// isBase 判断 p 是不是这个范围的根（根不能删、不能改名）。
func (sc filesScope) isBase(p string) bool {
	base, err := filepath.Abs(sc.Base)
	if err != nil {
		return false
	}
	ap, e := filepath.Abs(p)
	return e == nil && ap == base
}

// scopeOrFail 拿范围；拿不到就按“没权限/没分到站”给人话。
func scopeOrFail(w http.ResponseWriter, r *http.Request) (filesScope, bool) {
	sc, err := filesScopeOf(r)
	switch {
	case err == nil:
		return sc, true
	case errors.Is(err, errFilesNeedPick):
		names := make([]string, 0, len(sc.Choices))
		for _, s := range sc.Choices {
			names = append(names, s.Name)
		}
		failJSON(w, "你名下有好几个站（"+strings.Join(names, "、")+"），先在页面上选一个再操作", 1)
	case errors.Is(err, errFilesNotMine):
		// 他名下有站，但点了别人的站号：只说"不是你的"，不点出是谁的
		failJSON(w, "只能管你自己名下的网站，别人的站这里不显示", 1)
	case errors.Is(err, errFilesNoSite):
		failJSON(w, "这个账号没有分配到站点，文件管理用不了。让管理员把站分给你再来", 1)
	default:
		failJSON(w, "无权访问", 1)
	}
	return filesScope{}, false
}

// filesGate 文件接口的闸门：管理员、站点管理员都放，客户不行。
// 具体能碰哪由 filesScopeOf 决定，这里只挡身份。
func filesGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if u == nil {
			errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
			return
		}
		if u.Role == RoleAdmin || u.Role == RoleSite {
			next(w, r)
			return
		}
		errJSON(w, http.StatusForbidden, codeForbidden, "这个账号是只读的，不能改文件")
	}
}

// pageAuthFiles 文件页面：管理员和站点管理员能进，客户跳到他自己的页面。
func pageAuthFiles(next http.HandlerFunc) http.HandlerFunc {
	return pageAuth(func(w http.ResponseWriter, r *http.Request) {
		u := currentUser(r)
		if u == nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if u.Role == RoleAdmin || u.Role == RoleSite {
			next(w, r)
			return
		}
		http.Redirect(w, r, "/client/sites", http.StatusFound)
	})
}
