package panel

import "net/http"

// apiTrafficSummary 这个月往外发了多少、月底大概多少、哪个站吃得最多。
// 只给管理员：分站流量等于把客户之间的底细摊开，站点管理员只看自己那站
// 以后单独开接口，别在这里漏。
func apiTrafficSummary(w http.ResponseWriter, r *http.Request) {
	// 走 locked 版：GET 进来时 storeGuard 已经持着全局读锁，这里不能再拿。
	okJSON(w, trafficSummaryLocked(), "")
}
