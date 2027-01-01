package panel

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// ---------- 中间件 ----------
func pageAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := readSession(r)
		if sess == nil {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		r = withSession(r, sess)
		// 客户账号只能进客户后台，管理区的页面一个都不让他落进来。
		// /agree 和 /logout 必须放行：客户没同意之前被押到同意页，
		// 要是这里再把他踢回客户后台，就会和下面的同意拦截互相踢成死循环。
		if u := currentUser(r); u != nil && u.Role == RoleClient &&
			!strings.HasPrefix(r.URL.Path, "/client") &&
			r.URL.Path != "/agree" && r.URL.Path != "/logout" &&
			!strings.HasPrefix(r.URL.Path, "/static/") {
			http.Redirect(w, r, "/client/sites", http.StatusFound)
			return
		}
		// 还没看过开工前那四句话：先押到同意页，同意完才让进。
		if u := currentUser(r); needsTerms(u) &&
			r.URL.Path != "/agree" && r.URL.Path != "/logout" &&
			!strings.HasPrefix(r.URL.Path, "/static/") {
			http.Redirect(w, r, "/agree", http.StatusFound)
			return
		}
		// 还在用初始密码：先押到设置页改掉，别让面板带着初始密码在公网上跑。
		// 只押管理员：站点管理员的号是管理员开出来的，密码不归他改，押过去只会
		// 被管理员页闸门弹回仪表盘、再弹回设置页，来回死循环。
		// /agree 必须放行：新装的机器默认同时"没同意 + 还在用初始密码"，
		// 这里要是也把同意页押走，就会和上面那条互相踢，浏览器直接报重定向次数过多。
		if db != nil && db.getSetting("default_password_in_use") == "1" && isAdmin(r) &&
			r.URL.Path != "/settings" && r.URL.Path != "/agree" && r.URL.Path != "/logout" {
			http.Redirect(w, r, "/settings?force=1", http.StatusFound)
			return
		}
		next(w, r)
	}
}

func apiAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := authReadSession(r)
		var apiTok *APIToken
		if sess == nil {
			if plain := tokenFromRequest(r); plain != "" {
				found := authFindToken(r, plain)
				if found == nil {
					recordAPICall(r, 0, http.StatusUnauthorized, 0, "令牌无效或已吊销")
					errJSON(w, http.StatusUnauthorized, codeUnauthorized, "API 令牌无效、已过期，或者已经被吊销了")
					return
				}
				apiTok = found
				tokID := apiTok.ID
				// 令牌有效：从这一行起，不管最后放不放行，这趟都记一笔。
				// 包一层响应壳拿状态码；拒绝的原因写进 note，翻账时一眼看得懂。
				sw := &respSnap{ResponseWriter: w}
				w = sw
				t0 := time.Now()
				note := ""
				defer func() {
					recordAPICall(r, tokID, auditStatus(sw.status), time.Since(t0), note)
				}()
				if apiTokenPathBlocked(r.URL.Path) {
					note = "路径不对外"
					errJSON(w, http.StatusForbidden, codeForbidden, "这个接口不对 API 开放（账号、令牌这类东西只能人在面板上看）")
					return
				}
				if !apiRateAllow(apiTok.ID) {
					note = "超频"
					w.Header().Set("Retry-After", "60")
					errJSON(w, http.StatusTooManyRequests, codeRateLimited, "调得太快了，这个令牌每分钟最多 120 次，等一分钟再来")
					return
				}
				// 单站点令牌总闸：白名单之外的路径一律拒绝，防止别的站数据从别的接口漏出去
				if apiTok.SiteID > 0 && !apiSiteScopedPathAllowed(r.Method, r.URL.Path) {
					note = "越出站点范围"
					errJSON(w, http.StatusForbidden, codeForbidden, "这串令牌绑定了单个站点，只能访问该站点相关的接口")
					return
				}
				// 写操作的边界：必须 write 级，且必须落在白名单里。
				// 白名单之外的一律拒绝——API 不给高危操作开口子。
				//
				// 部署令牌单独一条路：只认 AI 部署那几个接口，读也只认规则和状态。
				// 它永远拿不到备份、证书、文件管理这些权限。
				if apiTok.Level == apiLevelDeploy && !aiDeployPathAllowed(r.Method, r.URL.Path) {
					note = "部署令牌越权"
					errJSON(w, http.StatusForbidden, codeForbidden, "这串令牌只能用来给网站换网页，别的接口一律不开放")
					return
				}
				if !isReadMethod(r.Method) {
					if apiTok.Level != apiLevelWrite && apiTok.Level != apiLevelDeploy {
						note = "只读令牌想写"
						errJSON(w, http.StatusForbidden, codeForbidden, "这个令牌是只读的，只能查，不能改")
						return
					}
					if apiTok.Level == apiLevelWrite && !apiTokenWriteAllowed(r.Method, r.URL.Path) {
						note = "高危接口不对 API 开放"
						errJSON(w, http.StatusForbidden, codeForbidden, "这个接口不让 API 动：它属于高危操作，必须人到面板上亲手点")
						return
					}
				}
				// 用量记在令牌上：Calls 终身累计，Daily 按天记。
				// 读请求只加内存计数，写请求（此时已持写锁）才落盘。
				day := time.Now().Format("2006-01-02")
				db.mu.Lock()
				for i := range db.Tokens {
					if db.Tokens[i].ID == apiTok.ID {
						db.Tokens[i].Calls++
						db.Tokens[i].LastUsedAt = now()
						bumpTokenDaily(&db.Tokens[i], day)
						apiTok = &db.Tokens[i]
						break
					}
				}
				db.mu.Unlock()
				if !isReadMethod(r.Method) {
					authSave(r)
				}
				sess = &Session{Username: "api:" + apiTok.Name, Role: RoleAdmin}
			}
		}
		if sess == nil {
			errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
			return
		}
		r = withSession(r, sess)
		// 把令牌本身也放进 context，handler 才能判断这是不是单站点级令牌
		if apiTok != nil {
			r = withAPIToken(r, apiTok)
		}
		// 开工前那四句话没点同意的人，接口这边也不放行：
		// 否则绕开同意页直接调接口，等于条款白写。只放开"同意"这一个接口。
		if apiTok == nil {
			if u := authCurrentUser(r); needsTerms(u) && r.URL.Path != "/api/agree" {
				errJSON(w, http.StatusForbidden, codeForbidden, "还没看完开工前那四句话，回面板点一下同意再来")
				return
			}
		}
		// 初始密码没改之前，只放开设置相关的接口（改密、看日志），
		// 其它接口一律拒绝，避免拿着初始密码就能建站、删库。
		// /api/agree 也放开：新装机默认"没同意 + 还在用初始密码"，两个闸门要是
		// 互相锁住（同意要改密、改密要同意），人就被关在门外进不来。
		if db != nil && authSetting(r, "default_password_in_use") == "1" &&
			!strings.HasPrefix(r.URL.Path, "/api/settings") &&
			r.URL.Path != "/api/agree" {
			errJSON(w, http.StatusForbidden, codeForbidden, "请先在「系统设置」里改掉初始密码")
			return
		}
		next(w, r)
	}
}

type ctxKey int

const (
	sessKey   ctxKey = 0
	apiTokKey ctxKey = 1
)

// currentAPIToken 取当前请求的 API 令牌；不是令牌请求（人登录的）返回 nil。
func currentAPIToken(r *http.Request) *APIToken {
	if t, ok := r.Context().Value(apiTokKey).(*APIToken); ok {
		return t
	}
	return nil
}

func withAPIToken(r *http.Request, t *APIToken) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), apiTokKey, t))
}

func withSession(r *http.Request, s *Session) *http.Request {
	ctx := context.WithValue(r.Context(), sessKey, s)
	return r.WithContext(ctx)
}

func sessionOf(r *http.Request) *Session {
	if s, ok := r.Context().Value(sessKey).(*Session); ok {
		return s
	}
	return nil
}

// ---------- 全局面板中间件 ----------
// loginExemptFromGlobalLock 判断这条请求要不要绕开全局锁。
// 单独抽成函数是为了能被测试钉住：谁把 /login 挪回全局写锁，
// "一个人登录、全站排队"就会悄悄回来，而且不报任何错。
func loginExemptFromGlobalLock(method, path string) bool {
	return method == http.MethodPost && path == "/login"
}

// selfLockKey 给"自己管锁"的请求打个标记。
//
// storeGuard 不替这些请求拿全局锁（它们要么慢、要么内部还要再拿一遍），
// 但 apiAuth 在它们里面仍要读用户表和令牌表——一点不锁就会跟并发写请求
// 抢内存，历史上就是这么崩过。所以 apiAuth 看到这个标记，会自己套一把读锁。
const selfLockKey ctxKey = 2

func storeLockSelfManaged(r *http.Request) bool {
	v, _ := r.Context().Value(selfLockKey).(bool)
	return v
}

func markSelfLocked(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), selfLockKey, true))
}

// pathSelfLocked 列出"锁由 handler 自己管理"的路径，以及为什么。
// 这里必须和 storeGuard 里的豁免分支保持一致：判定为 true 的请求，
// apiAuth 会自己拿读锁去读台账，不会再有人替它挡住并发写。
func pathSelfLocked(method, path string) bool {
	// 登录：验密码是 bcrypt，几十到几百毫秒。整段占写锁 = 一个人登录全站排队。
	if loginExemptFromGlobalLock(method, path) {
		return true
	}
	// 立即执行计划任务：可能跑很久，handler 内部精细加锁。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/cron/") && strings.HasSuffix(path, "/run") {
		return true
	}
	// 列/清"台账里没有的定时片段"：读 /etc/cron.d、删几个小文件，但如果外面还拿着写锁，
	// 就会让"打开定时任务页"跟全站写请求一起排队。
	if method == http.MethodGet && path == "/api/cron/orphans" {
		return true
	}
	if method == http.MethodPost && path == "/api/cron/orphans/purge" {
		return true
	}
	// 查更新要发外网请求（6~10 秒），升级要下载十来兆，都不碰台账。
	if strings.HasPrefix(path, "/api/update/") {
		return true
	}
	// 查"域名指向谁"要连外网跟跳转，最长几秒，也不改台账。
	if method == http.MethodGet && strings.HasSuffix(path, "/upstream") {
		return true
	}
	// 试恢复（体检）：要把整包顺着读一遍，几十上百兆的包要好几秒。
	// 原来它在全局写锁里跑，点一下整站跟着排队。锁交给 handler 自己管：
	// 先读一份记录、撒手去读包、最后拿写锁只把结论写回去。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/backups/") && strings.HasSuffix(path, "/check") {
		return true
	}
	// 手动告警扫描：站点多时要十几秒，而且它自己会拿读锁（写锁里再拿读锁直接锁死）。
	if method == http.MethodPost && path == "/api/alerts/scan" {
		return true
	}
	// 清空回收站 / 清回收站里没记录的那堆：可能删几个 G，占着写锁就是全站陪着等。
	// handler 删文件在锁外，改台账自己拿一小段写锁。
	if method == http.MethodPost && (path == "/api/trash/empty" || path == "/api/trash/orphans/purge") {
		return true
	}
	// 彻底删除一条回收站记录：可能是个几个 G 的整站目录，删到一半也得好几秒。
	// 占着写锁删，全站陪着等；handler 里删文件不持锁、记账自己拿锁。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/trash/") && strings.HasSuffix(path, "/purge") {
		return true
	}
	// 删库：先导出（大库几十秒到几分钟）再 DROP，都是外部命令。删文件、导库在锁外，
	// 台账自己拿一小段写锁。
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/databases/") {
		return true
	}
	// 彻底删掉一条库备份：可能是个几百兆的 .sql.gz，删文件在锁外，记账自己拿锁。
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/db-trash/") {
		return true
	}
	// 列网站目录里不归面板管的东西：要 Walk 几万个文件数大小，占着读锁
	// 就是"打开网站页、全站写请求跟着排队"。handler 自己抄一眼台账就去扫盘。
	if method == http.MethodGet && path == "/api/sites/orphans/dirs" {
		return true
	}
	// 清掉这些目录：可能几个 G，删文件在锁外，记账自己拿一小段写锁。
	if method == http.MethodPost && path == "/api/sites/orphans/dirs/purge" {
		return true
	}
	// 站点隔离的残留（池文件、专用账号、私有目录）：要扫几个池目录、读一遍 /etc/passwd，
	// 清的时候还要 userdel + reload php-fpm，都是外部动作。台账只抄一眼，活全在锁外。
	if (method == http.MethodGet && path == "/api/sites/orphans/isolation") ||
		(method == http.MethodPost && path == "/api/sites/orphans/isolation/purge") {
		return true
	}
	// 应用托管里的孤儿服务：每个单元都要问 systemd、查账号，清的时候还要 stop/disable/userdel，
	// 单元多就是好几秒。台账只抄一眼，活全在锁外。
	if (method == http.MethodGet && path == "/api/apps/orphans") ||
		(method == http.MethodPost && path == "/api/apps/orphans/purge") {
		return true
	}
	// 停用野站配置：改名 + nginx -t + reload 三段都在锁外，读锁只扫一眼台账、
	// 写锁只记一条日志。以前整段占着写锁，孤儿多的时候全站陪着排队。
	if method == http.MethodPost && path == "/api/sites/orphans/disable" {
		return true
	}
	// 面板内 AI 对话：一次问话要等外网模型回话（十来秒），还可能连着查两三样再回，
	// 整段占着全局写锁就是"一个人问机器，全站排队"。工具自己拿一小段读锁抄数据。
	if method == http.MethodPost && path == "/api/ai/chat" {
		return true
	}
	// 搬迁扫描（几万个文件算大小）与迁移包上传（解压几百 MB），都不改台账。
	if path == "/api/migrate/scan" || path == "/api/migrate/upload" {
		return true
	}
	// AI 预检：收 20MB 包、解 100MB，只在隔离区里动。
	if method == http.MethodPost && aiDeployCheckPath.MatchString(path) {
		return true
	}
	// AI 部署整段：要换目录、连本机 nginx 验证，十几秒起步；
	// 而且这些 handler 自己会拿读写锁，外层再套写锁就是同一把锁重入。
	if aiDeployAnyPath.MatchString(path) {
		return true
	}
	// /mcp：锁挪进 handleMCPCall 里按工具拿。
	if path == "/mcp" {
		return true
	}
	// 传文件、解压：真正的慢活在锁外面做（读请求体、写磁盘、跑 tar/unzip），
	// 台账只在最后记一条操作日志。以前整段占着写锁，传一个 30MB 包
	// 就把面板冻住 1.9 秒，传几百兆的整站包等于几分钟打不开。
	if method == http.MethodPost && path == "/api/files/upload" {
		return true
	}
	if method == http.MethodPost && path == "/api/files/unzip" {
		return true
	}
	// 提上一层：跟解压同一类活（一次 rename 一整棵树），而且 handler 自己要拿
	// 写锁记一条操作日志——外层再套写锁就是同一把锁重入，当场自锁死。
	// 这条是真机上撞出来的：文件搬完了、响应回不来、之后所有请求全部等锁超时。
	if method == http.MethodPost && path == "/api/files/lift" {
		return true
	}
	// 导出备份（打包成 zip）：几份几百兆，边打边发；台账只在校验编号时读一眼、
	// 最后记一条日志。占了全局锁就是"有人在下载备份，全站等它"。
	if method == http.MethodGet && path == "/api/backups/export" {
		return true
	}
	// 手动导出数据库：dump 一个几百兆的库要几分钟，还可能要写用户指定目录。
	// 台账只在开导前读一眼库名、导完记一条；占着全局锁就是"导一个库全站等它"。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/databases/") && strings.HasSuffix(path, "/export") {
		return true
	}
	// 改密码：验原密码和算新哈希都是 bcrypt，一次 0.4~0.5 秒。
	// 整段占着写锁，就是"谁改密码谁让全站等半秒"。锁内只做三件事：
	// 抄哈希 / 复核哈希没被改过 / 换令牌，bcrypt 全在锁外。
	if method == http.MethodPost && path == "/api/settings/password" {
		return true
	}
	// 建站：发布那一段（nginx -t / reload / 等 400ms 验真）在锁外，
	// handler 自己拿"读锁校验 → 写锁记账"。两个建站之间用 siteCreateMu 排队。
	if method == http.MethodPost && (path == "/api/sites" || path == "/api/sites/paste") {
		return true
	}
	// 删站：摘 nginx 配置 + reload + 等 400ms 验真（测试机实测占锁 435ms）。
	// 锁外摘配置，锁里只做"目录挪回收站 + 删台账 + 吊销令牌"。
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/sites/") {
		return true
	}
	// 改站（PUT）：重写配置 + nginx -t + reload + 等 400ms 验真，跟建站删站一样
	// 是"改 nginx 配置"的活。已全部挪到锁外，锁里只复核"没人动过"再落账。
	if method == http.MethodPut && strings.HasPrefix(path, "/api/sites/") {
		return true
	}
	// 常用软件页的「一键 WordPress」也是建站：发布那半秒挪到锁外，
	// 真正的装库装 WordPress 本来就在后台任务里。以前整段占写锁，点一次全站等半秒。
	if method == http.MethodPost && path == "/api/market/wordpress" {
		return true
	}
	// 站点启停：启用要重发配置 + reload + 等 400ms 验真，停用要摘配置 + reload + 验真。
	// 以前整段占写锁，停一个站全站等半秒。handler 自己拿"读锁抄 → 锁外动 nginx → 写锁复核落账"。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/sites/") &&
		strings.HasSuffix(path, "/toggle") {
		return true
	}
	// 补站点目录：handler 里要读台账、还要跟建站排同一队，锁得自己管。
	if method == http.MethodPost && strings.HasPrefix(path, "/api/sites/") &&
		strings.HasSuffix(path, "/repair-dir") {
		return true
	}
	// 存量站一键改独立运行：接口只占坑就回话，真活在后台上跑。但它一开始要读
	// 一遍台账挑出哪些站没独立——外层的 storeGuard 若先拿了写锁，这里再要读锁
	// 就是同一把锁重入（12-20 冻面板那条老路）。所以锁交给 handler 自己管。
	if method == http.MethodPost && path == "/api/sites/isolate-all" {
		return true
	}
	// 把 PHP 从网页服务器身份里拆出来：同样只占坑就回话，活在后台上跑；
	// 而且开头要读一遍台账和池文件，外层先拿写锁就会自锁。
	if method == http.MethodPost && path == "/api/sites/shared-identity" {
		return true
	}
	// 装 PHP 扩展：装包几分钟，现在丢后台任务，接口本身只做校验就回话。
	if method == http.MethodPost && path == "/api/php/extensions" {
		return true
	}
	// Docker 这三件：装 Docker 要 dnf 装几百兆、起服务要等十几秒、
	// 启停容器等 docker 回话（慢的时候几十秒）。现在都丢后台任务，handler 只做校验和占坑。
	if method == http.MethodPost && (path == "/api/docker/install" || path == "/api/docker/daemon" ||
		(strings.HasPrefix(path, "/api/docker/") && strings.Count(path, "/") == 4)) {
		return true
	}
	// 查 Docker 列表：dockerInstalled/dockerDaemonOK/dockerListContainers 全是敲 docker 命令，
	// 机器上容器多了能敲好几秒，而且根本不碰台账。以前它整段挂着全局读锁，
	// 2026-12-20 实测一次占锁 248ms——这期间任何要写锁的动作（建站、改配置）都得排队。
	// 让 handler 自己管锁：apiAuth 只为查会话拿一下读锁，敲 docker 全在锁外。
	if method == http.MethodGet && path == "/api/docker" {
		return true
	}
	// 异地备份的「测一下 / 马上送」「看桶里有什么 / 拉回来」：全是等外网，
	// 传一份几十上百兆、拉一份也要几分钟。以前整段占着全局写锁，传备份期间整站排队。
	// 现在 handler 自己做网络活，台账只在末尾记一笔时拿一下写锁。
	if strings.HasPrefix(path, "/api/backup/mirror/") &&
		(method == http.MethodPost || method == http.MethodGet) &&
		(path != "/api/backup/mirror") {
		// 只有 GET/POST /api/backup/mirror 本身（读配置、存配置）仍走全局锁，其余自己管
		return true
	}
	// 打诊断包：要跑一堆命令读系统、再把日志和 nginx 配置打成 tar.gz，
	// 站点和日志多了十几秒起步。现在丢后台任务，接口只做校验和占坑。
	if method == http.MethodPost && path == "/api/diagnose" {
		return true
	}
	// 改 PHP 设置：写 php.ini / 进程池 + reload + 等 1.2 秒看进程活没活。
	// handler 用自己的 phpOpMu 排队，台账只在最后记一条日志时拿一下写锁。
	if method == http.MethodPost && path == "/api/php/settings" {
		return true
	}
	return false
}

// storeGuard：面板数据是内存切片 + JSON 落盘，多请求并发读写会触发
// "concurrent map read and map write" 直接崩进程，或写坏数据。
// 统一用读写锁包住整个 mux：GET/HEAD 走读锁（可并发），写请求串行。
// isStaticAsset 判断这条请求是不是纯静态文件：不读台账、不写台账，可以不进全局锁。
// 只放两类：/static/ 下的一切（含说明书截图 /static/help/），和站点图标兜底。
// 注意 /brand/logo 不算：它要去设置里查有没有上传白标 logo，得走锁。
func isStaticAsset(path string) bool {
	if strings.HasPrefix(path, "/static/") {
		return true
	}
	return path == "/favicon.ico"
}
