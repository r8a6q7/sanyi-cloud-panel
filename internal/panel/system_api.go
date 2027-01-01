package panel

import "net/http"

// ---------- 系统 ----------
func apiSystemOverview(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到服务器的运行情况")
		return
	}
	okJSON(w, overview(), "ok")
}

func apiSystemMonitor(w http.ResponseWriter, r *http.Request) {
	if isClient(r) {
		errJSON(w, http.StatusForbidden, codeForbidden, "客户账号看不到服务器的运行情况")
		return
	}
	okJSON(w, monitor(), "ok")
}

func apiSystemProcesses(w http.ResponseWriter, r *http.Request) {
	okJSON(w, processList(30), "ok")
}
