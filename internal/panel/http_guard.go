package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

// jsonBodyGuard：JSON 接口的请求体先过一遍。
//
// 以前 jsonBody 解析失败只是回一个空 map，接口照自己的"传了才改"逻辑往下走，
// 于是坏 JSON、超 1MB 的 body 都会拿到 200 和一句"已保存"——面板说存了，
// 其实一个字节都没动。这种"说得比做得多"的回应比直接报错更伤人：
// 用户以为改好了，回头发现没生效，再也不知道该信哪一句。
//
// 所以在这里挡：正文超过上限回 413，解析不了回 400 并说清哪里不对，
// 而且正文要原样放回去给下游读（jsonBody、r.FormValue 都还得能用）。
// 只认 Content-Type 里写着 application/json 的请求：表单登录、multipart 上传、
// 纯文本粘贴都不受影响，行为跟原来完全一样。
func jsonBodyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, jsonBodyMaxLen+1))
		_ = r.Body.Close()
		if err != nil {
			errJSON(w, http.StatusBadRequest, codeBadParam, "请求体没读全（连接断在中途），这一次什么都没改，重发一次")
			return
		}
		if len(body) > jsonBodyMaxLen {
			errJSON(w, http.StatusRequestEntityTooLarge, codeTooLarge, fmt.Sprintf("请求内容太大了（超过 %d KB），面板不收这么大的 JSON；要传文件请走上传", jsonBodyMaxLen/1024))
			return
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var probe any
			if jerr := json.Unmarshal(body, &probe); jerr != nil {
				errJSON(w, http.StatusBadRequest, codeBadParam, fmt.Sprintf("发过来的不是合法的 JSON（%v），这一次什么都没改——检查一下引号、逗号和末尾多不多逗号", jerr))
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// jsonBodyMaxLen 单个 JSON 请求体的上限，跟 jsonBody 里 LimitReader 同一个数。
const jsonBodyMaxLen = 1 << 20

func storeGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 先给"自己管锁"的请求打标，apiAuth 据此决定要不要自己拿读锁。
		selfLocked := pathSelfLocked(r.Method, r.URL.Path)
		if selfLocked {
			r = markSelfLocked(r)
		}
		// 健康检查不碰台账，必须绕开全局锁，两个原因：
		// 1) 面板开启 HTTPS 时的自检就是打到 /healthz，如果不豁免，
		//    自检会卡在它自己持有的写锁上，非死即超时；
		// 2) 外部监控探活也不该被面板的长写操作（建站、备份）连带卡死。
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		// 静态资源（css / js / 说明书截图 / 站点图标）一个字节都不碰台账，没有理由排队。
		// 它们以前也拿读锁，而且是"进锁 → 读文件 → 往慢客户端写"整段不撒手：
		// 测试机日志里 `GET /static/help/xxx.png` 占着锁 1.5~3.4 秒，说明书一开就十几张，
		// 这期间任何保存动作都得在外面等。读锁能并发、写锁不能，所以真正被堵的是写请求。
		if isStaticAsset(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// 「整机只读」排在最前面：连下面那些为性能开的豁免口子（跑计划任务、
		// 传迁移包、点升级、AI 发布）也要挡。这些恰恰都是"改东西"的重头。
		// 只读原子变量，不碰台账，所以放在锁外面是安全的。
		if readonlyBlocks(r) {
			readonlyReject(w, r)
			return
		}
		// 自己管锁的请求，这里一律不加锁——但已经打过标记了（apiAuth 会自己补读锁）。
		//
		// 「谁自管锁」只有一个出处：上面的 pathSelfLocked。这里只认它的结果，
		// 不再按路径另列一份名单。
		//
		// 2026-12-20 清掉了这里原来那批逐条内联的豁免分支（跑计划任务、登录、
		// 查更新、域名指向、告警扫描、搬迁扫描与传包、AI 预检与部署、/mcp、上传解压、
		// 改密码、建站/改站/删站/启停、一键 WordPress、PHP 扩展与设置、Docker）。
		// 它们排在 return 后面，一句都执行不到，纯死代码；留着最坏的后果是让人以为
		// "豁免要在两处都写一遍"，然后只改一处——那就正好是 2026-12-20 在测试机上
		// 真踩过的那次自锁（拿着写锁再去要读锁，整个面板连 /api/sites 都不回）。
		//
		// 下面只剩两条真正特殊的：备份下单（要读锁不要写锁）、登出（GET 但要写锁）。
		if selfLocked {
			next.ServeHTTP(w, r)
			return
		}
		// 创建备份：真正的打包已经交给后台任务（backup_job.go），这里只下单。
		// 注意这里给的是读锁、不是完全不锁：storeGuard 在 apiAuth 外层，
		// 鉴权要读用户表和令牌表，一点不锁就会跟并发写请求抢内存（历史上崩过）。
		// 下单本身毫秒级，台账由后台任务自己单独持写锁写，不用整段占写锁。
		if r.Method == http.MethodPost && r.URL.Path == "/api/backups" {
			if !waitStoreLock(r, false) {
				storeBusy(w, r)
				return
			}
			defer storeMu.RUnlock()
			next.ServeHTTP(w, r)
			return
		}
		// 登出虽然挂在 GET 上，但它要作废服务端会话令牌（写台账），
		// 所以必须走写锁。当成只读请求处理会让它在读锁改 Users，跟别的请求抢内存。
		if r.URL.Path == "/logout" {
			st := time.Now()
			if !waitStoreLock(r, true) {
				storeBusy(w, r)
				return
			}
			done := lockTiming(r.Method, r.URL.Path, true, st)
			defer done()
			defer storeMu.Unlock()
			next.ServeHTTP(w, r)
			return
		}
		// 等锁最多 storeLockWait 秒：等不到就回 503「面板正忙」，不再无限期转圈。
		// 这段话写在 lock_bound.go 的头顶，那里也解释了为什么。
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			st := time.Now()
			if !waitStoreLock(r, false) {
				storeBusy(w, r)
				return
			}
			done := lockTiming(r.Method, r.URL.Path, false, st)
			defer done()
			defer storeMu.RUnlock()
		} else {
			st := time.Now()
			if !waitStoreLock(r, true) {
				storeBusy(w, r)
				return
			}
			done := lockTiming(r.Method, r.URL.Path, true, st)
			defer done()
			defer storeMu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders：补齐面板常用安全响应头，降低点击劫持/嗅探/MIME 混淆风险。
// 模板里有内联 script，CSP 对 script 放宽，其余仍收紧。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self' 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// recoverPanic：单个请求 panic 时返回 500，不让整个面板进程退出。
//
// 顺带把这次崩溃留个底：记进反馈账本（带堆栈），页面上也给出四位错误码。
// 用户报"7F3A"的时候，作者在设置页一看就知道是哪个动作崩的。
func recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				stack := debug.Stack()
				log.Printf("请求 %s %s panic: %v", r.Method, r.URL.Path, rec)
				recordPanic(r, rec, stack)

				s, isSnap := w.(*respSnap)
				if isSnap {
					s.panicked = true
					// 已经吐过头了（比如下载到一半崩的），再写就是画蛇添足。
					if s.status != 0 {
						return
					}
				}
				code := actionCode(actionName(r.Method, r.URL.Path))
				if wantsHTML(r) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(panicPage(code)))
					return
				}
				errJSON(w, http.StatusInternalServerError, codeInternal,
					"面板内部出了个错（错误码 "+code+"），刷新再试一次；还不行就把错误码告诉作者")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
