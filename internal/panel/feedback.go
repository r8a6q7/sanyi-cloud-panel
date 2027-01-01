// 反馈信息：把用户遇到的那一次错误，攒成一段能直接粘到微信发给作者的话。
//
// 这个文件只做三件事：记账、脱敏、拼文本。它不发邮件、不上传、不碰网络，
// 面板永远不会自己把东西送出去——用户必须亲手点「复制」。
//
// 记账的口径：
//   - 请求崩了（panic）：记，带堆栈；
//   - 返回 5xx：记；
//   - 接口返回业务错误（code 不是 0，也不是 2 那个"再确认一次"）：记。
//     4xx 不记：未登录、没权限是正常拦人，不是面板坏了。
//
// 同类错误合并成一条，只累加次数，不刷屏。内存留 200 条，落到
// data/feedback/errors.json，重启也不丢。
package panel

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	maxFeedbackEvents = 200  // 内存里最多留多少条
	maxSnapBody       = 4096 // 响应体最多截这么多字节用来解析错误码
	feedbackFileMax   = 512 << 10
)

// ErrEvent 一条错误记录。Code 是我们自己的四位反馈码，不是接口返回的业务码。
type ErrEvent struct {
	Code    string `json:"code"`   // 反馈码，如 7F3A
	Action  string `json:"action"` // 人话动作名，如"应用商店 → 安装 WordPress"
	Detail  string `json:"detail"` // 错误文案（已脱敏）
	Method  string `json:"method"` // HTTP 方法
	Path    string `json:"path"`   // 归一化后的接口路径，如 /api/sites/{id}/wordpress
	Status  int    `json:"status"` // HTTP 状态码
	Panic   bool   `json:"panic"`  // 是不是崩溃
	Stack   string `json:"stack,omitempty"`
	Count   int    `json:"count"`    // 同类发生次数
	FirstAt string `json:"first_at"` // 第一次
	LastAt  string `json:"last_at"`  // 最近一次
}

var (
	feedbackMu     sync.Mutex
	feedbackEvents []ErrEvent
	feedbackDirty  int32
	// feedbackBootAt 面板这次启动的时间，用来算"已经跑了多久"。
	feedbackBootAt = time.Now()
)

func feedbackDir() string  { return filepath.Join(DataDir, "feedback") }
func feedbackFile() string { return filepath.Join(feedbackDir(), "errors.json") }

// ---------- 记账 ----------

// recordErrEvent 记一条。同样的动作 + 同样的错误文案 + 同样的状态码算一类。
func recordErrEvent(ev ErrEvent) {
	if ev.Action == "" {
		return
	}
	ev.Code = actionCode(ev.Action)
	ev.Detail = redactText(ev.Detail)
	ev.Path = normalizeAPIPath(ev.Path)
	if len(ev.Detail) > 300 {
		ev.Detail = ev.Detail[:300] + "…"
	}
	if len(ev.Stack) > 2000 {
		ev.Stack = ev.Stack[:2000]
	}
	ev.LastAt = now()

	feedbackMu.Lock()
	defer feedbackMu.Unlock()

	for i := range feedbackEvents {
		old := &feedbackEvents[i]
		if old.Code == ev.Code && old.Detail == ev.Detail && old.Status == ev.Status {
			old.Count++
			old.LastAt = ev.LastAt
			if i > 0 {
				// 最近发生的那条要排到最前面，设置页上一眼能看到。
				moved := *old
				feedbackEvents = append(feedbackEvents[:i], feedbackEvents[i+1:]...)
				feedbackEvents = append([]ErrEvent{moved}, feedbackEvents...)
			}
			atomic.StoreInt32(&feedbackDirty, 1)
			return
		}
	}

	ev.Count = 1
	ev.FirstAt = ev.LastAt
	feedbackEvents = append([]ErrEvent{ev}, feedbackEvents...)
	if len(feedbackEvents) > maxFeedbackEvents {
		feedbackEvents = feedbackEvents[:maxFeedbackEvents]
	}
	atomic.StoreInt32(&feedbackDirty, 1)
}

// recordPanic 记一次崩溃。调用点已经 recover 过，这里只负责留证据。
func recordPanic(r *http.Request, rec any, stack []byte) {
	if r == nil {
		return
	}
	recordErrEvent(ErrEvent{
		Action: actionName(r.Method, r.URL.Path),
		Detail: fmt.Sprintf("面板内部崩溃：%v", rec),
		Method: r.Method,
		Path:   r.URL.Path,
		Status: http.StatusInternalServerError,
		Panic:  true,
		Stack:  string(stack),
	})
}

// ---------- 错误码与动作名 ----------

// actionCode 把动作名压成四位十六进制。同一个动作永远是同一个码，
// 加新功能不用回来改表，码旁边永远跟着动作名，看的人不会猜。
func actionCode(action string) string {
	h := crc32.ChecksumIEEE([]byte(action))
	return fmt.Sprintf("%04X", h&0xFFFF)
}

// actionNames 高频操作的人话别名。表里没有的，退回到"接口 方法 路径"。
var actionNames = map[string]string{
	"POST /api/sites":                                  "网站 → 新建网站",
	"PUT /api/sites/{id}":                              "网站 → 修改设置",
	"DELETE /api/sites/{id}":                           "网站 → 删除网站",
	"POST /api/sites/{id}/toggle":                      "网站 → 启用或停用",
	"POST /api/sites/{id}/wordpress":                   "网站 → 安装 WordPress",
	"POST /api/sites/{id}/health/fix":                  "网站体检 → 一键修复",
	"POST /api/sites/{id}/diagnose/explain":            "网站体检 → 看解释",
	"POST /api/sites/{id}/customer":                    "网站 → 绑定客户",
	"POST /api/sites/{id}/renew":                       "客户 → 记一笔续费",
	"POST /api/ssl":                                    "证书 → 手动上传",
	"POST /api/ssl/apply":                              "证书 → 申请免费证书",
	"POST /api/ssl/{id}/renew":                         "证书 → 续期",
	"DELETE /api/ssl/{id}":                             "证书 → 删除",
	"POST /api/databases":                              "数据库 → 新建",
	"PUT /api/databases/{id}":                          "数据库 → 修改",
	"DELETE /api/databases/{id}":                       "数据库 → 删除",
	"POST /api/databases/{id}/password":                "数据库 → 改密码",
	"POST /api/databases/external":                     "数据库 → 开远程访问",
	"POST /api/databases/{id}/test":                    "数据库 → 试连一下",
	"POST /api/backups":                                "备份 → 立即备份",
	"POST /api/backups/{id}/restore":                   "备份 → 恢复",
	"POST /api/backups/import/upload":                  "备份 → 上传备份包",
	"POST /api/backups/import/run":                     "备份 → 恢复上传的包",
	"POST /api/files/upload":                           "文件 → 上传",
	"POST /api/files/unzip":                            "文件 → 在线解压",
	"POST /api/files/write":                            "文件 → 保存编辑",
	"POST /api/files/delete":                           "文件 → 删除",
	"POST /api/files/rename":                           "文件 → 重命名",
	"POST /api/trash/{id}/restore":                     "回收站 → 还原",
	"POST /api/trash/empty":                            "回收站 → 清空",
	"POST /api/cron":                                   "计划任务 → 新建",
	"POST /api/cron/{id}/run":                          "计划任务 → 立即执行",
	"POST /api/firewall":                               "防火墙 → 新建规则",
	"POST /api/firewall/{id}/apply":                    "防火墙 → 下发",
	"POST /api/firewall/{id}/revoke":                   "防火墙 → 撤回",
	"POST /api/docker/install":                         "Docker → 安装",
	"POST /api/docker/{cid}/{action}":                  "Docker → 容器操作",
	"POST /api/php/settings":                           "PHP → 改配置",
	"POST /api/php/extensions":                         "PHP → 装扩展",
	"POST /api/update/apply":                           "面板升级",
	"POST /api/alerts/test":                            "告警 → 发条测试",
	"POST /api/alerts/settings":                        "告警 → 保存设置",
	"POST /api/alerts/scan":                            "告警 → 手动巡检",
	"POST /api/users":                                  "账号 → 新建",
	"DELETE /api/users/{id}":                           "账号 → 删除",
	"PUT /api/users/{id}/password":                     "账号 → 重置密码",
	"POST /api/settings/multi_user":                    "设置 → 多人使用开关",
	"POST /api/migrate/import":                         "搬迁 → 导入整站",
	"POST /api/migrate/import-fleet":                   "搬迁 → 整机导入",
	"POST /api/migrate/upload":                         "搬迁 → 上传包",
	"POST /api/diagnose":                               "诊断包 → 生成",
	"POST /api/whitelabel":                             "白标 → 保存",
	"POST /api/mail/notify":                            "邮件提醒 → 开关",
	"POST /api/notices":                                "公告 → 发布",
	"POST /api/customers":                              "客户 → 新建",
	"PUT /api/customers/{id}":                          "客户 → 修改",
	"POST /api/sites/{id}/ai/checks":                   "AI 发布 → 预检",
	"POST /api/sites/{id}/ai/deployments":              "AI 发布 → 建发布单",
	"POST /api/sites/{id}/ai/deployments/{x}/confirm":  "AI 发布 → 确认上线",
	"POST /api/sites/{id}/ai/deployments/{x}/rollback": "AI 发布 → 回滚",
	"POST /api/sites/{id}/ai/deployments/{x}/cancel":   "AI 发布 → 作废发布单",
	"POST /api/sites/paste":                            "网站 → 粘贴建立",
	"POST /api/sites/orphans/disable":                  "网站 → 停用野站",
	"POST /api/backups/encryption/code":                "备份 → 看迁移码",
}

var numberSeg = regexp.MustCompile(`/[0-9]+`)

// normalizeAPIPath 把路径里的数字换成 {id}，让"同一个接口"归成一类。
func normalizeAPIPath(p string) string {
	if p == "" {
		return ""
	}
	return numberSeg.ReplaceAllString(p, "/{id}")
}

// actionName 给方法 + 路径起个人话名字。
func actionName(method, path string) string {
	norm := normalizeAPIPath(path)
	if v, ok := actionNames[method+" "+norm]; ok {
		return v
	}
	if path == "" {
		return ""
	}
	return "接口 " + method + " " + norm
}

// ---------- 脱敏 ----------

// 出门前必须洗一遍。顺序有讲究：先抹密码令牌，再抹邮箱，最后抹 IP 和域名，
// 免得邮箱里的 @ 后缀先被域名规则换掉、结果拼出一串怪东西。
var (
	reSecret  = regexp.MustCompile(`(?i)(password|passwd|pwd|token|secret|api[_-]?key|authorization)[=:]\s*[^\s,;&"]+`)
	reMail    = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reIPv4    = regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`)
	reIPv6    = regexp.MustCompile(`\b(?:[0-9a-fA-F]{1,4}:){2,7}[0-9a-fA-F]{1,4}\b`)
	reDomain  = regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9\-]{0,61}[a-z0-9])?\.)+(?:com|cn|net|org|top|cc|xyz|info|biz|site|shop|vip|club|online|tech|store|art|link|live|fun|space|website|host|press|icu|wang|ren|asia|mobi|pro|app|dev|io|me|co|so|ai|tv|la|hk|tw)\b`)
	rePhone   = regexp.MustCompile(`\b1[3-9][0-9]{9}\b`)
	reAbsPath = regexp.MustCompile(`/(?:home|www|var|opt|root|srv|tmp|etc|usr|data)/[^\s"'，。；、）)]*`)
)

// redactText 把一段话里不该出门的东西换成占位符。
func redactText(s string) string {
	if s == "" {
		return s
	}
	s = reSecret.ReplaceAllString(s, "$1=***")
	s = reMail.ReplaceAllString(s, "user@example.com")
	s = rePhone.ReplaceAllString(s, "1**********")
	s = reIPv4.ReplaceAllString(s, "x.x.x.x")
	s = reIPv6.ReplaceAllString(s, "::x")
	s = reDomain.ReplaceAllString(s, "example.com")
	s = reAbsPath.ReplaceAllStringFunc(s, func(p string) string {
		// 路径只留文件名，前面全抹掉：/www/wwwroot/a.com/wp-config.php → /…/wp-config.php
		base := p
		if i := strings.LastIndex(p, "/"); i >= 0 && i < len(p)-1 {
			base = p[i+1:]
		}
		return "/…/" + base
	})
	return s
}

// ---------- 环境快照 ----------

// envSnapshot 拼出"这是台什么机器"。只用本地读文件，不跑重命令。
func envSnapshot() string {
	osName := readOSRelease()["PRETTY_NAME"]
	if osName == "" {
		osName = runtime.GOOS
	}
	kernel := strings.TrimSpace(readProc("/proc/sys/kernel/osrelease"))
	if kernel == "" {
		kernel = "未知"
	}
	mem := memTotalMB()
	disk := diskFreeGB("/")

	var b strings.Builder
	b.WriteString(fmt.Sprintf("版本：v%s (%s/%s)\n", PanelVersion, runtime.GOOS, runtime.GOARCH))
	b.WriteString("系统：" + osName + "\n")
	b.WriteString("内核：" + kernel + "\n")
	line := fmt.Sprintf("配置：%d 核", runtime.NumCPU())
	if mem > 0 {
		line += fmt.Sprintf(" / %.1fG 内存", float64(mem)/1024)
	}
	if disk >= 0 {
		line += fmt.Sprintf(" / 磁盘剩 %.1fG", disk)
	}
	b.WriteString(line + "\n")
	b.WriteString("运行：" + humanUptime(time.Since(feedbackBootAt)) + "\n")
	return b.String()
}

// memTotalMB 从 /proc/meminfo 读总内存，单位 MB。读不到返回 0。
func memTotalMB() int {
	for _, line := range strings.Split(readProc("/proc/meminfo"), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				if kb, err := strconv.Atoi(f[1]); err == nil {
					return kb / 1024
				}
			}
		}
	}
	return 0
}

// diskFreeGB 看根分区还剩多少 G。读不到返回 -1，文本里就不写这一项。
func diskFreeGB(path string) float64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return float64(st.Bavail) * float64(st.Bsize) / (1 << 30)
}

// humanUptime 把时长说成人话：2 天 3 小时 / 5 小时 / 12 分钟。
func humanUptime(d time.Duration) string {
	if d < time.Minute {
		return "刚起来"
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%d 天 %d 小时", days, hours)
	case days > 0:
		return fmt.Sprintf("%d 天", days)
	case hours > 0:
		return fmt.Sprintf("%d 小时", hours)
	default:
		return fmt.Sprintf("%d 分钟", mins)
	}
}

// ---------- 拼反馈文本 ----------

// buildFeedbackText 拼出用户要复制的那段话。
// ev 为 nil 表示"没有对应的错误记录"，只给环境信息，让用户自己补一句。
//
// 入库时已经洗过一遍，这里再洗一遍：万一以后有别的路把事件塞进来
// （比如从文件读回旧记录），也不至于把域名原样带出去。
func buildFeedbackText(ev *ErrEvent) string {
	var b strings.Builder
	b.WriteString(brandName() + " 反馈信息\n")
	b.WriteString("时间：" + now() + "\n")
	b.WriteString(envSnapshot())
	if ev == nil {
		b.WriteString("\n（没有自动抓到错误记录，麻烦补一句：当时点了哪里、屏幕上跳出什么字）\n")
	} else {
		b.WriteString("\n错误码：" + ev.Code + "\n")
		b.WriteString("动作：" + redactText(ev.Action) + "\n")
		if ev.Detail != "" {
			b.WriteString("提示：" + redactText(ev.Detail) + "\n")
		}
		if ev.Status > 0 {
			b.WriteString(fmt.Sprintf("状态：HTTP %d\n", ev.Status))
		}
		if ev.Count > 1 {
			b.WriteString(fmt.Sprintf("次数：%d 次（最早 %s，最近 %s%s）\n", ev.Count, ev.FirstAt, ev.LastAt, agedNote(ev.LastAt)))
		} else if ev.LastAt != "" {
			b.WriteString("次数：1 次（" + ev.LastAt + agedNote(ev.LastAt) + "）\n")
		}
		if ev.Panic && ev.Stack != "" {
			b.WriteString("\n崩溃位置（前 6 行）：\n")
			b.WriteString(redactText(firstLines(ev.Stack, 6)) + "\n")
		}
	}
	b.WriteString("\n（域名、IP、绝对路径已打码，不影响排查）\n")
	return b.String()
}

// agedNote 老记录后面补一句"这是旧记录"，免得人把几天前的一次当成现在还在报。
// 两小时内算"刚发生"，不加。
func agedNote(at string) string {
	if at == "" {
		return ""
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", at, time.Local)
	if err != nil {
		return ""
	}
	if time.Since(t) > 2*time.Hour {
		return "，这条是旧记录，不是刚发生的"
	}
	return ""
}

// firstLines 取前 n 行，够看是哪一行崩的就行。
func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// ---------- 落盘 ----------

// feedbackSnapshot 拿一份副本，调用方不持锁用。
func feedbackSnapshot() []ErrEvent {
	feedbackMu.Lock()
	defer feedbackMu.Unlock()
	out := make([]ErrEvent, len(feedbackEvents))
	copy(out, feedbackEvents)
	return out
}

// loadFeedback 启动时把上次的错误记录读回来。
func loadFeedback() {
	data, err := os.ReadFile(feedbackFile()) // #nosec G304 -- 路径由数据目录拼出
	if err != nil || len(data) == 0 {
		return
	}
	var evs []ErrEvent
	if json.Unmarshal(data, &evs) != nil {
		return
	}
	if len(evs) > maxFeedbackEvents {
		evs = evs[:maxFeedbackEvents]
	}
	feedbackMu.Lock()
	feedbackEvents = evs
	feedbackMu.Unlock()
}

// feedbackFlush 把内存里的记录写到盘上。写临时文件再改名，断电也不会留半个 JSON。
func feedbackFlush() {
	feedbackMu.Lock()
	data, err := json.Marshal(feedbackEvents)
	feedbackMu.Unlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(feedbackDir(), 0o700); err != nil {
		return
	}
	tmp := feedbackFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, feedbackFile()); err != nil {
		_ = os.Remove(tmp)
		return
	}
	// 文件别无限长大：超了就从旧到新砍掉一半。
	if info, err := os.Stat(feedbackFile()); err == nil && info.Size() > feedbackFileMax {
		evs := feedbackSnapshot()
		if len(evs) > maxFeedbackEvents/2 {
			evs = evs[:maxFeedbackEvents/2]
		}
		feedbackMu.Lock()
		feedbackEvents = evs
		feedbackMu.Unlock()
		feedbackFlush()
	}
}

// startFeedbackFlusher 每 3 秒看一眼要不要落盘，不占请求时间。
func startFeedbackFlusher() {
	go func() {
		for {
			time.Sleep(3 * time.Second)
			if atomic.SwapInt32(&feedbackDirty, 0) == 1 {
				feedbackFlush()
			}
		}
	}()
}

// ---------- 中间件：顺手记账 ----------

// respSnap 包一层 ResponseWriter，为了知道这次请求回了什么状态码、
// 回了哪句人话。只截前 4KB，够解析一个 JSON 报错体。
type respSnap struct {
	http.ResponseWriter
	status   int
	body     []byte
	snapBody bool
	panicked bool
}

func (s *respSnap) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *respSnap) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if s.snapBody && len(s.body) < maxSnapBody {
		n := maxSnapBody - len(s.body)
		if len(b) < n {
			n = len(b)
		}
		s.body = append(s.body, b[:n]...)
	}
	return s.ResponseWriter.Write(b)
}

// Flush 转发给底层：下载、流式输出不能被这层壳挡住。
func (s *respSnap) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能找到底下的真家伙。
func (s *respSnap) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// recordErrors 在最外层记账。它必须待在 recoverPanic 外面：
// panic 已经被内层转成 500，这里只需要看最终状态码，不会再崩一次。
func recordErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &respSnap{
			ResponseWriter: w,
			snapBody:       strings.HasPrefix(r.URL.Path, "/api/"),
		}
		next.ServeHTTP(s, r)

		// panic 那条由 recoverPanic 亲自记（它有堆栈），这里不重复记。
		if s.panicked {
			return
		}
		if s.status >= 500 {
			recordErrEvent(ErrEvent{
				Action: actionName(r.Method, r.URL.Path),
				Detail: "接口返回 500，页面那边拿不到正常结果",
				Method: r.Method,
				Path:   r.URL.Path,
				Status: s.status,
			})
			return
		}
		// 4xx 是正常拦人（没登录、没权限、找不到），不是面板坏了，不记。
		if s.status >= 400 || !s.snapBody || len(s.body) == 0 {
			return
		}
		var env struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(s.body, &env) != nil {
			return
		}
		// code=0 成功；code=2 是"这一步要动系统，先问一句"，不是错误。
		if env.Code == 0 || env.Code == 2 {
			return
		}
		recordErrEvent(ErrEvent{
			Action: actionName(r.Method, r.URL.Path),
			Detail: env.Msg,
			Method: r.Method,
			Path:   r.URL.Path,
			Status: s.status,
		})
	})
}

// ---------- 接口 ----------

// apiFeedbackRecent 设置页用：最近出了哪些错。
func apiFeedbackRecent(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}
	evs := feedbackSnapshot()
	if len(evs) > limit {
		evs = evs[:limit]
	}
	// 次数多的排前面：同一个坑踩了十次，比只踩一次更值得看。
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].Count != evs[j].Count {
			return evs[i].Count > evs[j].Count
		}
		return evs[i].LastAt > evs[j].LastAt
	})
	okJSON(w, map[string]any{
		"items":   evs,
		"total":   len(evs),
		"contact": settingGet("feedback_contact"),
	}, "")
}

// apiFeedbackText 生成要复制的那段话。
// 优先按前端传来的 path + msg 找那一条；找不到就退到最近一条；
// 一条都没有，就给环境信息加一句提示。
func apiFeedbackText(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	wantPath := normalizeAPIPath(q.Get("path"))
	wantMsg := strings.TrimSpace(q.Get("msg"))
	wantCode := strings.ToUpper(strings.TrimSpace(q.Get("code")))

	evs := feedbackSnapshot()
	var hit *ErrEvent
	for i := range evs {
		ev := evs[i]
		if wantCode != "" && ev.Code != wantCode {
			continue
		}
		if wantPath != "" && ev.Path != "" && ev.Path != wantPath {
			continue
		}
		if wantMsg != "" {
			// 前端拿到的文案可能已经被翻译成人话了，所以用"包含"来对，别死抠相等。
			if !strings.Contains(ev.Detail, wantMsg) && !strings.Contains(wantMsg, ev.Detail) {
				continue
			}
		}
		hit = &evs[i]
		break
	}
	// 没指定条件、或者是页面按路径点过来的，就退到最近一条；
	// 但明确报了错误码却没找到的，宁可只给环境信息，
	// 也别把别的错当成这一条发出去。
	if hit == nil && wantCode == "" && len(evs) > 0 {
		hit = &evs[0]
	}
	okJSON(w, map[string]any{"text": buildFeedbackText(hit)}, "")
}

// apiFeedbackClear 把记录清空。给"这堆都修完了"用。
func apiFeedbackClear(w http.ResponseWriter, r *http.Request) {
	feedbackMu.Lock()
	feedbackEvents = nil
	feedbackMu.Unlock()
	atomic.StoreInt32(&feedbackDirty, 1)
	sess := sessionOf(r)
	if sess != nil {
		db.logOp(sess.Username, "清空错误记录", "")
	}
	okJSON(w, nil, "错误记录清空了")
}

// apiFeedbackContact 保存"遇到问题找谁"的联系方式，显示在设置页。
// 默认空，谁也不写死在代码里。
func apiFeedbackContact(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Contact string `json:"contact"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		failJSON(w, "格式不对，刷新页面重试", 1)
		return
	}
	settingSet("feedback_contact", strings.TrimSpace(req.Contact))
	db.save()
	okJSON(w, nil, "联系方式保存了")
}
