package panel

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// 客户层专项测试：档案、续费窗口、到期判断、客户账号的可见范围与只读红线。
func TestAddCustomerValidation(t *testing.T) {
	withTestDB(t, func() {
		if _, err := addCustomer("", "", "", "", ""); err == nil {
			t.Error("没填名字不该让建客户")
		}
		c, err := addCustomer("老张", "13800000000", "", "", "")
		if err != nil {
			t.Fatalf("正常建客户失败: %v", err)
		}
		if c.ID == 0 {
			t.Error("客户 ID 不该是 0")
		}
		if _, err := addCustomer("老张", "", "", "", ""); err == nil {
			t.Error("重名客户不该让建")
		}
	})
}

func TestCustomerIDForUser(t *testing.T) {
	withTestDB(t, func() {
		c, _ := addCustomer("老李", "", "", "", "")
		c.UserID = 7
		db.Customers[0] = *c
		if got := customerIDForUser(7); got != c.ID {
			t.Errorf("应找到客户 %d，实际 %d", c.ID, got)
		}
		if got := customerIDForUser(999); got != 0 {
			t.Errorf("没开登录账号的客户应返回 0，实际 %d", got)
		}
	})
}

func TestNextRenewalWindow(t *testing.T) {
	today := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	// 没设到期日：从今天起算一年，到明年前一天。
	from, to := nextRenewalWindow("", today, 12)
	if from != "2026-12-17" || to != "2027-12-16" {
		t.Errorf("空到期日窗口不对: %s ~ %s", from, to)
	}

	// 还没到期：从到期日次日接上，不浪费已买的天数。
	from, to = nextRenewalWindow("2027-01-31", today, 12)
	if from != "2027-02-01" || to != "2028-01-31" {
		t.Errorf("未到期续接窗口不对: %s ~ %s", from, to)
	}

	// 已经过期：从今天重新起算。
	from, to = nextRenewalWindow("2026-11-30", today, 12)
	if from != "2026-12-17" || to != "2027-12-16" {
		t.Errorf("过期重算窗口不对: %s ~ %s", from, to)
	}

	// 月数乱填按 12 个月处理。
	if _, to = nextRenewalWindow("", today, 0); to != "2027-12-16" {
		t.Errorf("月数为 0 应按 12 个月，实际到期 %s", to)
	}
}

func TestRecordRenewalAndRecompute(t *testing.T) {
	withTestDB(t, func() {
		today := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		db.Sites = []Site{{ID: 10, Name: "shop", Status: 1}}

		// 不支持的收款方式要拦住，不能写进台账。
		if _, err := recordRenewal(10, 100, 12, "wechat", "", today); err == nil {
			t.Error("未注册的收款方式不该放行")
		}
		if len(db.Renewals) != 0 {
			t.Error("失败的续费不该留下记录")
		}

		msg, err := recordRenewal(10, 299.5, 12, PayMethodOffline, "线下收的现金", today)
		if err != nil {
			t.Fatalf("线下续费失败: %v", err)
		}
		if len(db.Renewals) != 1 || db.Renewals[0].PayStatus != PayStatusPaid {
			t.Fatal("续费记录没写对")
		}
		if db.Sites[0].ExpiresAt != "2027-12-16" {
			t.Errorf("站点到期日没同步，实际 %s", db.Sites[0].ExpiresAt)
		}
		if got := recomputeExpiry(10); got != "2027-12-16" {
			t.Errorf("重算到期日不对，实际 %s", got)
		}
		if msg == "" {
			t.Error("应返回给用户看的白话结果")
		}

		// 再续一年：接上之前的到期日，重算取最大的 PeriodTo。
		if _, err := recordRenewal(10, 299.5, 12, PayMethodOffline, "", today); err != nil {
			t.Fatalf("第二次续费失败: %v", err)
		}
		if db.Sites[0].ExpiresAt != "2028-12-16" {
			t.Errorf("续接后到期日不对，实际 %s", db.Sites[0].ExpiresAt)
		}
		if got := recomputeExpiry(10); got != "2028-12-16" {
			t.Errorf("重算应取最大到期日，实际 %s", got)
		}
	})
}

func TestExpiryJudgement(t *testing.T) {
	withTestDB(t, func() {
		// 用当天 0 点算，整天数才对得齐。
		today := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

		noExpiry := Site{ID: 1}
		if siteIsExpired(noExpiry, today) {
			t.Error("没设到期日的站永不到期")
		}
		if daysUntilExpiry(noExpiry, today) != 0 {
			t.Error("没设到期日剩余天数应为 0")
		}

		future := Site{ID: 2, ExpiresAt: "2026-12-27"}
		if siteIsExpired(future, today) {
			t.Error("十天后才到期的站不该判过期")
		}
		if daysUntilExpiry(future, today) != 10 {
			t.Errorf("应剩 10 天，实际 %d", daysUntilExpiry(future, today))
		}

		past := Site{ID: 3, ExpiresAt: "2026-12-07"}
		if !siteIsExpired(past, today) {
			t.Error("十天前到期的站应判过期")
		}
		if daysUntilExpiry(past, today) != -10 {
			t.Errorf("应剩 -10 天，实际 %d", daysUntilExpiry(past, today))
		}
	})
}

func TestClientVisibleSitesOnlyOwn(t *testing.T) {
	withTestDB(t, func() {
		admin := mkUser(1, "admin", RoleAdmin)
		client := mkUser(2, "c1", RoleClient)
		db.Users = []User{admin, client}
		db.Settings["multi_user_enabled"] = "1"

		c, _ := addCustomer("客户甲", "", "", "", "")
		c.UserID = client.ID
		db.Customers[0] = *c

		db.Sites = []Site{
			{ID: 10, Name: "mine", CustomerID: c.ID, Status: 1},
			{ID: 11, Name: "notmine", CustomerID: 999, Status: 1},
			{ID: 12, Name: "loose", Status: 1},
		}

		got := visibleSites(reqAs(t, client))
		if len(got) != 1 || got[0].ID != 10 {
			t.Fatalf("客户只该看到自己名下 1 个站，实际 %d 个", len(got))
		}
		if len(visibleSites(reqAs(t, admin))) != 3 {
			t.Error("管理员仍应看到全部 3 个站")
		}
	})
}

func TestClientWriteEndpointsBlocked(t *testing.T) {
	withTestDB(t, func() {
		client := mkUser(2, "c1", RoleClient)
		db.Users = []User{client}
		db.Settings["multi_user_enabled"] = "1"
		c, _ := addCustomer("客户甲", "", "", "", "")
		c.UserID = client.ID
		db.Customers[0] = *c
		db.Sites = []Site{{ID: 10, Name: "mine", CustomerID: c.ID, Status: 1}}

		// 停/启站：failJSON 回业务码，code 不能是 0。
		r := reqAs(t, client)
		r.SetPathValue("id", "10")
		w := httptest.NewRecorder()
		apiSitesToggle(w, r)
		var resp struct {
			Code int `json:"code"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("响应不是合法 JSON: %v", err)
		}
		if resp.Code == 0 {
			t.Error("客户不该能停/启站点")
		}

		// 系统概况：真实 HTTP 403。
		r2 := reqAs(t, client)
		w2 := httptest.NewRecorder()
		apiSystemOverview(w2, r2)
		if w2.Code != 403 {
			t.Errorf("客户看系统概况应被 403，实际 %d", w2.Code)
		}

		// SSL 状态：真实 HTTP 403。
		r3 := reqAs(t, client)
		w3 := httptest.NewRecorder()
		apiSSLStatus(w3, r3)
		if w3.Code != 403 {
			t.Errorf("客户看 SSL 状态应被 403，实际 %d", w3.Code)
		}
	})
}

func TestClientRenewalsOnlyOwn(t *testing.T) {
	withTestDB(t, func() {
		client := mkUser(2, "c1", RoleClient)
		db.Users = []User{client}
		db.Settings["multi_user_enabled"] = "1"
		c, _ := addCustomer("客户甲", "", "", "", "")
		c.UserID = client.ID
		db.Customers[0] = *c
		db.Sites = []Site{
			{ID: 10, Name: "mine", CustomerID: c.ID, Status: 1},
			{ID: 11, Name: "other", CustomerID: 999, Status: 1},
		}
		db.Renewals = []Renewal{
			{ID: 1, SiteID: 10, PayStatus: PayStatusPaid, PeriodTo: "2027-12-16"},
			{ID: 2, SiteID: 11, PayStatus: PayStatusPaid, PeriodTo: "2027-11-11"},
		}

		w := httptest.NewRecorder()
		apiMyRenewals(w, reqAs(t, client))
		var resp struct {
			Data struct {
				Items []struct {
					SiteID int `json:"site_id"`
				} `json:"items"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("响应不是合法 JSON: %v", err)
		}
		if len(resp.Data.Items) != 1 || resp.Data.Items[0].SiteID != 10 {
			t.Fatalf("客户只该看到自己站的 1 笔续费，实际 %d 笔", len(resp.Data.Items))
		}
	})
}

func TestCreateClientLoginAutoName(t *testing.T) {
	withTestDB(t, func() {
		c, _ := addCustomer("客户甲", "", "", "", "")

		// 不指定用户名：自动生成的名字必须自己就能通过用户名规则（个位数 id 也一样）。
		u, plain, err := createClientLogin(c.ID, "")
		if err != nil {
			t.Fatalf("自动开客户登录账号失败: %v", err)
		}
		// 账号开了之后，台账里客户档案的 UserID 得指向这个账号，否则客户登录看不到站。
		if stored := findCustomer(c.ID); stored == nil || stored.UserID != u.ID {
			t.Errorf("客户档案的 UserID 没更新成新账号 %d", u.ID)
		}
		if !userNameRe.MatchString(u.Username) {
			t.Errorf("自动用户名 %s 不合法", u.Username)
		}
		if len(plain) == 0 {
			t.Error("应返回一次性明文密码")
		}
		if u.Role != RoleClient {
			t.Errorf("新账号角色应是客户，实际 %s", u.Role)
		}

		// 再开一个：自动名撞了也得能生成不重名的合法名字。
		c2, _ := addCustomer("客户乙", "", "", "", "")
		u2, _, err := createClientLogin(c2.ID, "")
		if err != nil {
			t.Fatalf("第二个自动账号失败: %v", err)
		}
		if u2.Username == u.Username || !userNameRe.MatchString(u2.Username) {
			t.Errorf("第二个自动用户名不对: %s", u2.Username)
		}
	})
}

func TestDeleteCustomerKeepsSites(t *testing.T) {
	withTestDB(t, func() {
		client := mkUser(2, "c1", RoleClient)
		db.Users = []User{client}
		c, _ := addCustomer("客户甲", "", "", "", "")
		c.UserID = client.ID
		db.Customers[0] = *c
		db.Sites = []Site{{ID: 10, Name: "mine", CustomerID: c.ID, Status: 1}}

		// 直接走删除 handler：apiCustomersDelete 内部按 id 解绑。
		// 测试绕过了中间件，会话得手动注入，否则 handler 里取不到操作人。
		r := reqAs(t, mkUser(1, "admin", RoleAdmin))
		r = withSession(r, &Session{UID: 1, Username: "admin", Role: RoleAdmin})
		r.SetPathValue("id", "1")
		w := httptest.NewRecorder()
		apiCustomersDelete(w, r)

		if len(db.Sites) != 1 {
			t.Fatal("删客户不该删站点")
		}
		if db.Sites[0].CustomerID != 0 {
			t.Error("删客户后站点应解绑 CustomerID")
		}
		if len(db.Users) != 0 {
			t.Error("删客户应一并删掉其登录账号")
		}
	})
}

func TestCustomerDataSurvivesReload(t *testing.T) {
	oldPath := DBPath
	DBPath = filepath.Join(t.TempDir(), "store.json")
	defer func() { DBPath = oldPath }()

	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	c, _ := addCustomer("持久客户", "13900000000", "", "", "")
	db.Sites = []Site{{ID: 1, Name: "keep", Status: 1, CustomerID: c.ID}}
	if _, err := recordRenewal(1, 199, 12, PayMethodOffline, "", time.Now()); err != nil {
		t.Fatalf("续费失败: %v", err)
	}
	db.save()

	// 模拟重启：重新从磁盘加载。
	reloaded := loadStore()
	if len(reloaded.Customers) != 1 || reloaded.Customers[0].Name != "持久客户" {
		t.Fatal("重启后客户档案丢了")
	}
	if len(reloaded.Renewals) != 1 {
		t.Fatal("重启后续费记录丢了")
	}
	var found bool
	for _, s := range reloaded.Sites {
		if s.Name == "keep" && s.CustomerID == c.ID && s.ExpiresAt != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("重启后站点的客户归属和到期日没保住")
	}
}
