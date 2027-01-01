package panel

// 后台任务的通用壳。
//
// 「装软件」「装 PHP 扩展」这类活共同点：要跑 apt/dnf、systemctl，动辄几十秒到几分钟。
// 以前它们都是一个同步请求，还在全局写锁里跑——点一下全站面板跟着等，关掉页面也不知道成没成。
//
// 现在统一走这里：点一下只做校验和占坑，活丢到后台协程，
// 进度写在这份内存状态里给页面轮询；跑的过程一个锁都不碰，
// 只有最后记一条操作日志时短暂拿一下全局写锁（先记账再收尾，页面不会在日志没写完时就刷新）。
//
// 内存态：面板重启就没了。页面查到"没在装"会如实说，让用户刷新看看再点一次。

import (
	"fmt"
	"sync"
)

type bgJobState struct {
	mu         sync.Mutex
	running    bool
	key        string
	name       string
	stage      string
	final      string // 成功时想让人看到的那句话（不设就用"装好了"）
	fail       string
	ok         bool
	started    string
	finishedAt string
	result     any // 跑完想交给页面的东西（比如诊断包的 id 和大小）；没设就是 nil
}

// begin 抢占"一次只干一件"。抢不到返回 false，调用方如实回一句。
func (j *bgJobState) begin(key, name string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.running {
		return false
	}
	j.running = true
	j.key = key
	j.name = name
	j.stage = "准备中"
	j.final = ""
	j.fail = ""
	j.ok = false
	j.started = now()
	j.finishedAt = ""
	j.result = nil
	return true
}

func (j *bgJobState) setStage(s string) {
	j.mu.Lock()
	j.stage = s
	j.mu.Unlock()
}

// setResult 跑完把结果交给页面（页面轮询 job 时一起拿到）。
func (j *bgJobState) setResult(v any) {
	j.mu.Lock()
	j.result = v
	j.mu.Unlock()
}

// setFinal 收尾时想让人看到的那句话（比如"装好了，已经生效"）。
func (j *bgJobState) setFinal(s string) {
	j.mu.Lock()
	j.final = s
	j.mu.Unlock()
}

func (j *bgJobState) runningKey() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.running {
		return ""
	}
	return j.key
}

func (j *bgJobState) finish(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.running = false
	j.finishedAt = now()
	if err != nil {
		j.ok = false
		j.fail = err.Error()
		j.stage = "没成"
		return
	}
	j.ok = true
	if j.final != "" {
		j.stage = j.final
	} else {
		j.stage = "装好了"
	}
}

// snapshot 给前端轮询用。
func (j *bgJobState) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	return map[string]any{
		"running":     j.running,
		"key":         j.key,
		"name":        j.name,
		"stage":       j.stage,
		"ok":          j.ok,
		"error":       j.fail,
		"started":     j.started,
		"finished_at": j.finishedAt,
		"result":      j.result,
	}
}

// startBGJob 后台干活的标准壳：占坑 → 跑 → 先记台账再收尾。
// 返回 false 表示已经有另一件在干，调用方要说清楚。
func startBGJob(j *bgJobState, key, name, user, action string, run func(stage func(string)) error) bool {
	if !j.begin(key, name) {
		return false
	}
	safeGo(action, func() {
		var err error
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("干到一半出了内部错误，已停下，看面板日志")
			}
			// 台账只在这一下动。顺序不能反：反了的话页面一看"没在干"就去刷新，
			// 而这条日志还在写，测试里就是一次数据竞争。
			detail := key
			if err != nil {
				detail += " 失败：" + err.Error()
			}
			storeMu.Lock()
			db.logOp(user, action, detail)
			storeMu.Unlock()
			// 错误里可能带用户看得懂的整句话，别再套一层
			j.finish(err)
		}()
		err = run(j.setStage)
	})
	return true
}
