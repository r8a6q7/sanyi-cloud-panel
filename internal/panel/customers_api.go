package panel

// 客户层的 HTTP 接口。全部要管理员权限——客户自己的入口是 client 角色那套过滤。

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// customerView 给页面看的客户：档案 + 名下站点 + 有没有登录账号。
type customerView struct {
	Customer
	SiteCount int      `json:"site_count"`
	Sites     []string `json:"sites"`
	HasLogin  bool     `json:"has_login"`
}

func customerToView(c Customer) customerView {
	v := customerView{Customer: c, Sites: []string{}, HasLogin: c.UserID != 0}
	for _, s := range db.Sites {
		if s.CustomerID == c.ID {
			v.SiteCount++
			v.Sites = append(v.Sites, s.Name)
		}
	}
	return v
}

func apiCustomersList(w http.ResponseWriter, r *http.Request) {
	out := make([]customerView, 0, len(db.Customers))
	for _, c := range db.Customers {
		out = append(out, customerToView(c))
	}
	okJSON(w, map[string]any{"items": out, "count": len(out)}, "ok")
}

// createClientLogin 给客户开一个 client 登录账号。
// 用户名不填就自动生成；密码自动生成，明文只在这一次响应里返回，台账里只存哈希。
func createClientLogin(customerID int, username string) (u User, plain string, err error) {
	username = strings.TrimSpace(username)
	if username == "" {
		// 自动生成不重名的：cli + 客户 id（至少 3 位，才能过用户名规则），撞了再补数字
		base := "cli" + itoa(customerID)
		username = base
		for n := 1; db.findUser(username) != nil; n++ {
			username = base + "_" + itoa(n)
		}
	}
	if !userNameRe.MatchString(username) {
		return User{}, "", errors.New("用户名只能用字母、数字、下划线，3 到 32 位")
	}
	if db.findUser(username) != nil {
		return User{}, "", errors.New("这个用户名已经有人用了，换一个")
	}
	plain = randomPassword(12)
	u = User{
		ID: db.next("users"), Username: username, Password: hashPassword(plain),
		Role: RoleClient, Status: 1, SessToken: randomToken(), CreatedAt: now(),
	}
	db.Users = append(db.Users, u)
	// 顺手把客户档案和登录账号关联上，这一步放在函数里，免得哪个调用点建了账号却忘了回写 UserID。
	if c := findCustomer(customerID); c != nil {
		c.UserID = u.ID
	}
	return u, plain, nil
}

func apiCustomersCreate(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	c, err := addCustomer(
		strings.TrimSpace(strVal(m, "name")),
		strings.TrimSpace(strVal(m, "phone")),
		strings.TrimSpace(strVal(m, "wechat")),
		strings.TrimSpace(strVal(m, "company")),
		strings.TrimSpace(strVal(m, "note")),
	)
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	resp := map[string]any{"id": c.ID}
	// 邮箱要了就直接验；写得不像邮箱只是提醒他改，档案照样建成。
	if e := strings.TrimSpace(strVal(m, "email")); e != "" {
		if serr := setCustomerEmail(c.ID, e); serr != nil {
			db.save()
			failJSON(w, "客户建好了，但邮箱没存上："+serr.Error(), 1)
			return
		}
	}
	// 要开登录账号就顺手开，密码只回这一次。
	if boolFromAny(m["create_login"], false) {
		u, plain, lerr := createClientLogin(c.ID, strVal(m, "username"))
		if lerr != nil {
			// 客户档案已经建成，先落盘保住，别让账号这一步的失败连累档案一起丢。
			db.save()
			failJSON(w, "客户建好了，但登录账号没开成："+lerr.Error(), 1)
			return
		}
		c.UserID = u.ID
		resp["login_username"] = u.Username
		resp["login_password"] = plain
	}
	db.save()
	db.logOp(sessionOf(r).Username, "新建客户", c.Name)
	okJSON(w, resp, "客户建好了")
}

func apiCustomersUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	fields := map[string]string{}
	for _, k := range []string{"name", "phone", "wechat", "company", "note", "email"} {
		if _, ok := m[k]; ok {
			fields[k] = strings.TrimSpace(strVal(m, k))
		}
	}
	if err := updateCustomer(id, fields); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	// 补开登录账号（建客户时没开的）
	if boolFromAny(m["create_login"], false) {
		c := findCustomer(id)
		if c != nil && c.UserID == 0 {
			u, plain, lerr := createClientLogin(id, strVal(m, "username"))
			if lerr != nil {
				db.save()
				failJSON(w, "改好了，但登录账号没开成："+lerr.Error(), 1)
				return
			}
			c.UserID = u.ID
			db.save()
			db.logOp(sessionOf(r).Username, "给客户开登录账号", c.Name)
			okJSON(w, map[string]any{"login_username": u.Username, "login_password": plain},
				"改好了，登录账号也开了，密码只显示这一次，记好")
			return
		}
	}
	db.save()
	db.logOp(sessionOf(r).Username, "修改客户", itoa(id))
	okJSON(w, nil, "客户信息改好了")
}

func apiCustomersDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	c := findCustomer(id)
	if c == nil {
		failJSON(w, "这个客户不存在", 1)
		return
	}
	// 站点不删，只解绑，免得客户一删站没了。
	for i := range db.Sites {
		if db.Sites[i].CustomerID == id {
			db.Sites[i].CustomerID = 0
		}
	}
	// 登录账号一并删掉（账号只属于这个客户）。
	if c.UserID != 0 {
		for i := range db.Users {
			if db.Users[i].ID == c.UserID {
				db.Users = append(db.Users[:i], db.Users[i+1:]...)
				break
			}
		}
	}
	for i := range db.Customers {
		if db.Customers[i].ID == id {
			db.Customers = append(db.Customers[:i], db.Customers[i+1:]...)
			break
		}
	}
	db.save()
	db.logOp(sessionOf(r).Username, "删除客户", c.Name)
	okJSON(w, nil, "客户删掉了，他名下的站点没动，只是解绑了")
}

// apiSiteCustomerBind 把站点挂到客户名下；customer_id 传 0 就是解绑。
func apiSiteCustomerBind(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	customerID := intFromAny(m["customer_id"], 0)
	var s *Site
	for i := range db.Sites {
		if db.Sites[i].ID == id {
			s = &db.Sites[i]
			break
		}
	}
	if s == nil {
		failJSON(w, "站点不存在", 1)
		return
	}
	if customerID != 0 && findCustomer(customerID) == nil {
		failJSON(w, "没有这个客户，先去客户页建一个", 1)
		return
	}
	s.CustomerID = customerID
	db.save()
	db.logOp(sessionOf(r).Username, "站点绑定客户", s.Name+"→"+itoa(customerID))
	if customerID == 0 {
		okJSON(w, nil, "已解绑客户")
	} else {
		okJSON(w, nil, "站点挂到客户名下了")
	}
}

// apiSiteRenew 登记一笔续费，自动改到期日；到期停着的站自动恢复。
func apiSiteRenew(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	m := jsonBody(r)
	amount := floatFromAny(m["amount"], 0)
	months := intFromAny(m["months"], 12)
	if months <= 0 {
		months = 12
	}
	method := strings.TrimSpace(strVal(m, "pay_method"))
	note := strings.TrimSpace(strVal(m, "note"))
	msg, err := recordRenewal(id, amount, months, method, note, time.Now())
	if err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	db.save()
	db.logOp(sessionOf(r).Username, "登记续费", itoa(id))
	okJSON(w, nil, msg)
}

// apiExpiring 看板和列表用：30 天内到期的、已经过期的。
func apiExpiring(w http.ResponseWriter, r *http.Request) {
	today := time.Now()
	soon, expired := []map[string]any{}, []map[string]any{}
	// 客户只能看到自己名下站点的到期情况，别人的站不露面。
	visibleIDs := map[int]bool{}
	clientView := isClient(r)
	if clientView {
		for _, vs := range visibleSites(r) {
			visibleIDs[vs.ID] = true
		}
	}
	for _, s := range db.Sites {
		if clientView && !visibleIDs[s.ID] {
			continue
		}
		if s.ExpiresAt == "" {
			continue
		}
		d := daysUntilExpiry(s, today)
		row := map[string]any{
			"id": s.ID, "name": s.Name, "expires_at": s.ExpiresAt,
			"days": d, "customer_id": s.CustomerID,
		}
		if d < 0 {
			expired = append(expired, row)
		} else if d <= 30 {
			soon = append(soon, row)
		}
	}
	okJSON(w, map[string]any{"soon": soon, "expired": expired}, "ok")
}

// floatFromAny 金额这种小数：JSON 里是 float64，表单可能是字符串，都接住。
func floatFromAny(v any, def float64) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return def
		}
		return f
	}
	return def
}

// apiMyRenewals 客户看自己的续费记录：只能看到自己名下站点的，别的站点一笔不露。
func apiMyRenewals(w http.ResponseWriter, r *http.Request) {
	siteIDs := map[int]bool{}
	for _, s := range visibleSites(r) {
		siteIDs[s.ID] = true
	}
	nameByID := map[int]string{}
	for _, s := range db.Sites {
		nameByID[s.ID] = s.Name
	}
	out := []map[string]any{}
	for _, rn := range db.Renewals {
		if !siteIDs[rn.SiteID] {
			continue
		}
		out = append(out, map[string]any{
			"id": rn.ID, "site_id": rn.SiteID, "site_name": nameByID[rn.SiteID],
			"amount": rn.Amount, "pay_method": rn.PayMethod, "pay_status": rn.PayStatus,
			"period_from": rn.PeriodFrom, "period_to": rn.PeriodTo,
			"note": rn.Note, "created_at": rn.CreatedAt,
		})
	}
	okJSON(w, map[string]any{"items": out, "count": len(out)}, "ok")
}
