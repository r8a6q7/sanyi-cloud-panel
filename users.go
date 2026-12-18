// 多用户与权限（v1.1.0）
//
// 设计口径（与台账一致，别改）：
//  1. 默认单用户，界面和单用户时一模一样，看不出区别
//  2. 只有管理员在设置里主动加人，才会出现第二个账号
//  3. 两种固定身份，不做自定义角色——自定义角色是权限漏洞重灾区
//  4. 权限检查永远在跑，不受开关影响；开关只管"能不能加人"
//  5. 停用 ≠ 清空：停用只是让人登不上，账号和站点归属都留着
package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

const (
	RoleAdmin  = "admin"
	RoleSite   = "site"
	RoleClient = "client"
)

var userNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{3,32}$`)

// ---------- 身份判定 ----------

// currentUser 每次从台账取最新身份，绝不信 Cookie 里那份。
func currentUser(r *http.Request) *User {
	// 正常链路里 session 已由中间件解析好放进 context；
	// 取不到时自己解析一次，免得漏掉中间件外的调用点（比如模板渲染、测试）。
	s := sessionOf(r)
	if s == nil {
		s = readSession(r)
	}
	if s == nil {
		return nil
	}
	// API 令牌不是台账里的账号，这里给它一个"虚拟管理员"身份。
	// 它到底能干什么，在 apiAuth 里已经按令牌级别和白名单卡过一遍了；
	// 走到这儿的只是让下游 adminOnly / visibleSites 认识它。
	// 伪造不了：session 有 HMAC 签名，且必须 UID=0 + api: 前缀同时成立。
	if s.UID == 0 && strings.HasPrefix(s.Username, "api:") {
		return &User{ID: 0, Username: s.Username, Role: RoleAdmin, Status: 1}
	}
	return db.userByID(s.UID)
}

func isAdmin(r *http.Request) bool {
	u := currentUser(r)
	return u != nil && u.Role == RoleAdmin
}

// isClient 判断是不是客户账号。客户是只读身份：能看自己的站，任何写操作都不行。
func isClient(r *http.Request) bool {
	u := currentUser(r)
	return u != nil && u.Role == RoleClient
}

// adminOnly 只有管理员能过的闸门。
func adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			errJSON(w, http.StatusForbidden, codeForbidden, "这个操作只有管理员能做")
			return
		}
		next(w, r)
	}
}

// anyRole 管理员和站点管理员都能进，具体能看哪些数据由 handler 按归属过滤。
func anyRole(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if currentUser(r) == nil {
			errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
			return
		}
		next(w, r)
	}
}

// canTouchSite 判断当前用户能不能操作某个站点。
// 管理员随便；站点管理员只能碰 OwnerID 是自己的。
func canTouchSite(r *http.Request, site *Site) bool {
	u := currentUser(r)
	if u == nil || site == nil {
		return false
	}
	if u.Role == RoleAdmin {
		return true
	}
	// 客户：只能碰挂在自己名下的站（站 → 客户档案 → 客户登录账号）。
	if u.Role == RoleClient {
		cid := customerIDForUser(u.ID)
		return cid != 0 && site.CustomerID == cid
	}
	return site.OwnerID != 0 && site.OwnerID == u.ID
}

// visibleSites 按身份过滤站点列表。
func visibleSites(r *http.Request) []Site {
	// 单站点级令牌：只能看到绑定的那一个站，别的站名都不露
	if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
		out := make([]Site, 0, 1)
		for _, s := range db.Sites {
			if s.ID == tok.SiteID {
				out = append(out, s)
			}
		}
		return out
	}
	u := currentUser(r)
	if u == nil {
		return nil
	}
	if u.Role == RoleAdmin {
		return db.Sites
	}
	out := make([]Site, 0, len(db.Sites))
	// 客户看到的是自己客户档案下的站。
	if u.Role == RoleClient {
		cid := customerIDForUser(u.ID)
		for _, s := range db.Sites {
			if cid != 0 && s.CustomerID == cid {
				out = append(out, s)
			}
		}
		return out
	}
	for _, s := range db.Sites {
		if s.OwnerID != 0 && s.OwnerID == u.ID {
			out = append(out, s)
		}
	}
	return out
}

// ---------- 用户管理 ----------

type userView struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	Status    int    `json:"status"`
	CreatedAt string `json:"created_at"`
	SiteCount int    `json:"site_count"`
	IsSelf    bool   `json:"is_self"`
}

func toUserView(u User, selfID int) userView {
	n := 0
	for _, s := range db.Sites {
		if s.OwnerID == u.ID {
			n++
		}
	}
	return userView{
		ID: u.ID, Username: u.Username, Role: u.Role, Status: u.Status,
		CreatedAt: u.CreatedAt, SiteCount: n, IsSelf: u.ID == selfID,
	}
}

func apiUsersList(w http.ResponseWriter, r *http.Request) {
	self := currentUser(r)
	selfID := 0
	if self != nil {
		selfID = self.ID
	}
	out := make([]userView, 0, len(db.Users))
	for _, u := range db.Users {
		out = append(out, toUserView(u, selfID))
	}
	okJSON(w, map[string]any{
		"users":     out,
		"enabled":   db.getSetting("multi_user_enabled") == "1",
		"site_role": RoleSite,
	}, "ok")
}

// activeAdmins 数一遍还能登录的管理员，用来防止把最后一个管理员弄没了。
func activeAdmins(exceptID int) int {
	n := 0
	for _, u := range db.Users {
		if u.Role == RoleAdmin && u.Status == 1 && u.ID != exceptID {
			n++
		}
	}
	return n
}

func apiUsersAdd(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	username := strings.TrimSpace(strVal(m, "username"))
	password := strVal(m, "password")
	role := strings.TrimSpace(strVal(m, "role"))
	if role == "" {
		role = RoleSite
	}

	if !userNameRe.MatchString(username) {
		failJSON(w, "用户名只能用字母、数字、下划线，3 到 32 位，不能用中文", 1)
		return
	}
	if len([]rune(password)) < 8 {
		failJSON(w, "密码至少 8 位。给别人开的号更要长一点，别用 12345678", 1)
		return
	}
	if role != RoleAdmin && role != RoleSite {
		failJSON(w, "身份只有两种：管理员、站点管理员", 1)
		return
	}
	// 先查重、再写入，中间必须一把锁：不加锁的话两个人同时提交同名账号，
	// 两边都查到"没人用"，最后库里出现两个同名号。
	storeMu.Lock()
	if db.findUser(username) != nil {
		storeMu.Unlock()
		failJSON(w, "这个用户名已经有人用了，换一个", 1)
		return
	}

	u := User{
		ID: db.next("users"), Username: username, Password: hashPassword(password),
		Role: role, Status: 1, SessToken: randomToken(), CreatedAt: now(),
	}
	db.Users = append(db.Users, u)

	// 加人的动作本身就是"我要用多人模式"，顺手把开关打开，免得出现"加了人却登不上"。
	db.Settings["multi_user_enabled"] = "1"
	db.save()
	storeMu.Unlock()
	if s := sessionOf(r); s != nil {
		db.logOp(s.Username, "新增账号", username+"（"+roleCn(role)+"）")
	}

	msg := "账号加好了，把用户名和密码告诉对方就能登录"
	if role == RoleSite {
		msg += "。注意：站点管理员要先在「我的网站」把站点分给他，否则他进去是空的"
	}
	okJSON(w, map[string]any{"id": u.ID}, msg)
}

func roleCn(role string) string {
	if role == RoleAdmin {
		return "管理员"
	}
	if role == RoleClient {
		return "客户"
	}
	return "站点管理员"
}

func apiUsersUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	target := db.userByID(id)
	if target == nil {
		failJSON(w, "这个账号不存在，刷新看看", 1)
		return
	}
	m := jsonBody(r)
	self := currentUser(r)

	// 有人会以为"分配网站给谁"是在改账号时传一个站点列表。真这么做的话，
	// 下面的代码不认识这个字段，会静默忽略、还回一句"账号已更新"，
	// 看着像成功了其实什么都没发生。这里直接把话说清楚。
	if _, ok := m["site_ids"]; ok {
		failJSON(w, "分配网站不在账号这里改。去「我的网站」点那个站的「改」，把「归谁管」选成这个人", 1)
		return
	}

	// 密码：非空才改
	if pw := strVal(m, "password"); pw != "" {
		if len([]rune(pw)) < 8 {
			failJSON(w, "密码至少 8 位", 1)
			return
		}
		target.Password = hashPassword(pw)
		target.SessToken = randomToken() // 改密后旧会话立刻失效
	}

	// 身份
	if role := strings.TrimSpace(strVal(m, "role")); role != "" {
		if role != RoleAdmin && role != RoleSite {
			failJSON(w, "身份只有两种：管理员、站点管理员", 1)
			return
		}
		if role != target.Role && target.Role == RoleAdmin && activeAdmins(target.ID) == 0 {
			failJSON(w, "这是最后一个能用的管理员，不能降级，不然没人管得动面板了", 1)
			return
		}
		target.Role = role
	}

	// 启用 / 停用
	if raw, ok := m["status"]; ok {
		// 注意别用 atoiSafe / intFromAny 这种"0 当没填"的解析：
		// 传 0 就是想停用，被当成没填就等于停不掉。
		st := target.Status
		switch strings.TrimSpace(fmt.Sprint(raw)) {
		case "":
			// 没给具体值，保持原状
		case "0":
			st = 0
		case "1":
			st = 1
		default:
			failJSON(w, "状态只能是 1（启用）或 0（停用）", 1)
			return
		}
		if st == 0 {
			if self != nil && target.ID == self.ID {
				failJSON(w, "不能把自己停用，那等于把自己锁在门外", 1)
				return
			}
			if target.Role == RoleAdmin && activeAdmins(target.ID) == 0 {
				failJSON(w, "这是最后一个能用的管理员，不能停用", 1)
				return
			}
			target.SessToken = randomToken() // 停用顺手踢掉在线会话
		}
		target.Status = st
	}

	db.save()
	if self != nil {
		db.logOp(self.Username, "修改账号", target.Username)
	}
	okJSON(w, nil, "账号已更新")
}

func apiUsersDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	self := currentUser(r)
	if self != nil && id == self.ID {
		failJSON(w, "不能删自己。真要删，先用别的管理员账号登进来删", 1)
		return
	}
	idx := -1
	for i := range db.Users {
		if db.Users[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "这个账号不存在", 1)
		return
	}
	victim := db.Users[idx]
	if victim.Role == RoleAdmin && activeAdmins(victim.ID) == 0 {
		failJSON(w, "这是最后一个能用的管理员，删了就没人管得动面板了", 1)
		return
	}
	if len(db.Users) <= 1 {
		failJSON(w, "面板至少要留一个账号", 1)
		return
	}

	// 他名下的站点不删，只解除归属，免得删个人把网站一起删了
	orphaned := 0
	for i := range db.Sites {
		if db.Sites[i].OwnerID == victim.ID {
			db.Sites[i].OwnerID = 0
			orphaned++
		}
	}
	db.Users = append(db.Users[:idx], db.Users[idx+1:]...)
	db.save()
	if self != nil {
		msg := victim.Username
		if orphaned > 0 {
			msg += "（名下 " + itoa(orphaned) + " 个站点已改回未分配，网站本身没动）"
		}
		db.logOp(self.Username, "删除账号", msg)
	}
	okJSON(w, map[string]any{"orphaned_sites": orphaned}, "账号已删除，他名下的站点没删，只是改回未分配")
}

// apiMultiUserToggle 多用户模块总开关。
// 关掉 = 所有非管理员账号当场失效，但数据一条不删；重新打开就都回来了。
func apiMultiUserToggle(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	enabled := strVal(m, "enabled") == "1"
	// 设置表是全站共读的（发信循环、定时任务都在读），写它必须拿全局锁，
	// 不然正好撞上别人在读，Go 的 map 并发读写会直接把进程崩掉，不给 recover 机会。
	storeMu.Lock()
	if enabled {
		db.Settings["multi_user_enabled"] = "1"
	} else {
		db.Settings["multi_user_enabled"] = "0"
	}
	db.save()
	storeMu.Unlock()
	if s := sessionOf(r); s != nil {
		act := "启用多人使用"
		if !enabled {
			act = "停用多人使用"
		}
		db.logOp(s.Username, act, "")
	}
	if enabled {
		okJSON(w, nil, "已启用。之前加过的账号现在能登录了")
		return
	}
	okJSON(w, nil, "已停用。所有非管理员账号立刻登不上，但账号和站点归属都还在，随时能再打开")
}

// pageAuthAdmin 页面级的管理员闸门：站点管理员撞上来就送回仪表盘，
// 不是报错，因为对他而言那几个页面本来就不该存在。
func pageAuthAdmin(next http.HandlerFunc) http.HandlerFunc {
	return pageAuth(func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			target := "/dashboard"
			if u := currentUser(r); u != nil && u.Role == RoleClient {
				target = "/client/sites"
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		next(w, r)
	})
}

// visibleCerts 按身份过滤证书列表：站点管理员只看得到自己名下站点对应的域名。
// 页面渲染和 API 都必须走这个，别一个过滤一个不过滤——那样页面就成了后门。
func visibleCerts(r *http.Request) []SSLCert {
	// 单站点级令牌：只能看到绑定站点域名的证书
	if tok := currentAPIToken(r); tok != nil && tok.SiteID > 0 {
		var bound string
		for _, s := range db.Sites {
			if s.ID == tok.SiteID {
				bound = s.Domain
			}
		}
		if bound == "" {
			return []SSLCert{}
		}
		bd := strings.ToLower(bound)
		out := make([]SSLCert, 0, 1)
		for _, c := range db.Certs {
			if strings.ToLower(c.Domain) == bd {
				out = append(out, c)
			}
		}
		return out
	}
	u := currentUser(r)
	if u == nil {
		return nil
	}
	if u.Role == RoleAdmin {
		return db.Certs
	}
	own := map[string]bool{}
	for _, s := range db.Sites {
		if s.OwnerID == u.ID {
			own[strings.ToLower(s.Domain)] = true
		}
	}
	out := make([]SSLCert, 0, len(db.Certs))
	for _, c := range db.Certs {
		if own[strings.ToLower(c.Domain)] {
			out = append(out, c)
		}
	}
	return out
}
