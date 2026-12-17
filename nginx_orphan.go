package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- 上一版留下的站点配置（孤儿） ----------
//
// 场景：面板重装、或者从别的机器把数据目录换了一遍。台账里已经没有某个站了，
// 但 /etc/nginx/conf.d/sanyi-xxx.conf 还在。它会带来两种毛病：
//   1) 引用的证书/目录已经不在了 → nginx -t 直接失败 → 新站一个都建不了；
//   2) 多个残留配置都 listen 80 default_server → 一建站就报 duplicate default server。
// 用户看到的现象是"面板重装完，什么都建不了"，而原因在他根本没动过的地方。
//
// 所以：启动后能查出来、能在页面上看到、点一下就能停用（改名，不删文件，随时能找回）。

type orphanConf struct {
	File string `json:"file"` // 文件名：sanyi-xxx.conf
	Site string `json:"site"` // 站点名：xxx
	Path string `json:"path"`
}

// findOrphanConfs 系统 nginx 目录里、台账对不上的面板配置。
func findOrphanConfs() []orphanConf {
	entries, err := os.ReadDir(systemNginxConfDir)
	if err != nil {
		return nil
	}
	var out []orphanConf
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, systemNginxPrefix) || !strings.HasSuffix(n, ".conf") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(n, systemNginxPrefix), ".conf")
		// 「default」是面板自己的兜底站（没绑域名的请求一律 404 提示），
		// 不是台账里的站，但它必须存在——别把它当垃圾清掉。
		if name == defaultConfName || siteExistsByName(name) {
			continue
		}
		out = append(out, orphanConf{File: n, Site: name, Path: filepath.Join(systemNginxConfDir, n)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

// apiSiteOrphans 看看有多少个孤儿配置（只读，页面打开时问一次）。
func apiSiteOrphans(w http.ResponseWriter, r *http.Request) {
	items := findOrphanConfs()
	// 顺带告诉前端 nginx 现在健不健康：孤儿配置往往就是 nginx 起不来的原因。
	// 机器上压根没装 nginx 就别报"配置坏了"，那是误报。
	confOK, confMsg := true, ""
	if _, err := exec.LookPath("nginx"); err == nil {
		out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
		confOK, confMsg = judgeNginxConf(out, err == nil && code == 0)
		if confOK {
			confMsg = ""
		}
	}
	okJSON(w, map[string]any{
		"items":     items,
		"count":     len(items),
		"nginx_ok":  confOK,
		"nginx_msg": confMsg,
	}, "")
}

// apiSiteOrphansDisable 把孤儿配置改名停用（不删，改成 .off-时间戳，随时能改回来），
// 然后校验 + 重载 nginx。
func apiSiteOrphansDisable(w http.ResponseWriter, r *http.Request) {
	items := findOrphanConfs()
	if len(items) == 0 {
		okJSON(w, map[string]any{"moved": 0}, "没有需要清理的旧配置")
		return
	}
	ts := time.Now().Format("20060102-150405")
	moved := make([]string, 0, len(items))
	for _, it := range items {
		to := it.Path + ".off-" + ts
		if _, code, err := runRoot("mv", []string{it.Path, to}, nginxOpTimeout); err != nil || code != 0 {
			failJSON(w, "有个文件改名没成功："+it.File+"。可能是权限问题，登录服务器手工处理一下", 1)
			return
		}
		moved = append(moved, it.File)
	}
	// 校验失败不能装作成功：把改动退回去，保持用户原样
	out, code, err := runRoot("nginx", []string{"-t"}, nginxOpTimeout)
	if ok, _ := judgeNginxConf(out, err == nil && code == 0); !ok {
		for _, it := range items {
			_ = runRootQuiet("mv", []string{it.Path + ".off-" + ts, it.Path})
		}
		failJSON(w, "停用这些旧配置后 nginx 还是校验不过："+explainNginxErr(out)+"。已经改回原样了，没动你的东西", 1)
		return
	}
	reloadMsg := ""
	if err := reloadNginx(); err != nil {
		reloadMsg = err.Error()
	}
	msg := "已停用 " + strconv.Itoa(len(moved)) + " 个旧配置"
	if reloadMsg != "" {
		msg += "（" + reloadMsg + "）"
	}
	okJSON(w, map[string]any{"moved": len(moved), "files": moved}, msg)
}

// runRootQuiet 只关心"做没做到"，也不要输出。
func runRootQuiet(bin string, args []string) error {
	_, code, err := runRoot(bin, args, nginxOpTimeout)
	if err != nil || code != 0 {
		return err
	}
	return nil
}
