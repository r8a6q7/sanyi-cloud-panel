package panel

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// heavyGate：会长时间动网站文件的大活（备份、恢复、导入）互斥开关。
// 备份改到锁外跑之后，它就可能和「恢复」「导入」同时动同一批文件——
// 那会打出一个半新半旧的包，或者恢复做到一半被覆盖。
//
// 这里用原子开关而不是互斥锁，是因为恢复还在全局写锁里跑、备份在锁外跑，
// 两者若用锁互相等待就会形成锁顺序死锁（A 等 B 的锁，B 等 A 的锁）。
// 原子开关只尝试一次，占不到就立刻告诉用户，不会卡住任何一方。
var heavyGate int32

func claimHeavy() bool {
	return atomic.CompareAndSwapInt32(&heavyGate, 0, 1)
}

func releaseHeavy() {
	atomic.StoreInt32(&heavyGate, 0)
}

// beginHeavy 给大活占坑，占不到返回一句给用户看的话。
func beginHeavy() string {
	if !claimHeavy() {
		return "现在有另一件大活正在跑（备份、恢复或导入），等它干完再来"
	}
	return ""
}

// 备份是面板里最慢的动作：全量要打包所有网站文件，还要逐个库 mysqldump，
// 大站能跑好几分钟。以前它整段跑在全局写锁里——备份期间整站转圈，
// 首页都打不开，用户以为面板死了。
//
// 现在改成后台任务：点一下立刻返回，前端轮询进度。锁只在两个地方短暂拿一下：
//   1) 读台账快照（读锁，毫秒级，拿完就放）
//   2) 写回一条备份记录（写锁，毫秒级）
// 中间最慢的导出和打包全程在锁外跑，别的请求该干嘛干嘛。

type backupJobState struct {
	mu         sync.Mutex
	running    bool
	started    string
	stage      string // 正在干什么，给人看的大白话
	fail       string // 上一次失败的原因
	lastID     int    // 上一次成功的备份 id
	lastMsg    string // 上一次成功的提示
	finishedAt string
}

var backupJob = &backupJobState{}

func (b *backupJobState) begin() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return false
	}
	b.running = true
	b.started = now()
	b.stage = "准备中"
	b.fail = ""
	b.lastID = 0
	b.lastMsg = ""
	b.finishedAt = ""
	return true
}

func (b *backupJobState) setStage(s string) {
	b.mu.Lock()
	b.stage = s
	b.mu.Unlock()
}

func (b *backupJobState) failWith(s string) {
	b.mu.Lock()
	b.fail = s
	b.running = false
	b.finishedAt = now()
	b.mu.Unlock()
}

func (b *backupJobState) succeed(id int, msg string) {
	b.mu.Lock()
	b.lastID = id
	b.lastMsg = msg
	b.running = false
	b.finishedAt = now()
	b.mu.Unlock()
}

func (b *backupJobState) snapshot() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return map[string]any{
		"running":     b.running,
		"started":     b.started,
		"stage":       b.stage,
		"fail":        b.fail,
		"last_id":     b.lastID,
		"last_msg":    b.lastMsg,
		"finished_at": b.finishedAt,
	}
}

// apiBackupStatus 给前端轮询：备份跑到哪一步了、上一次成没成。
func apiBackupStatus(w http.ResponseWriter, r *http.Request) {
	okJSON(w, backupJob.snapshot(), "")
}

// runBackupJob 后台跑一次备份。m 是请求体（goroutine 独占，不会再被改）。
func runBackupJob(m map[string]any, rel, user string) {
	// 占不到坑说明有恢复/导入正在动文件，这次直接作罢，别两边搅在一起
	if msg := beginHeavy(); msg != "" {
		backupJob.failWith(msg)
		return
	}
	defer releaseHeavy()
	// 后台 goroutine 不在 HTTP 的 recoverPanic 保护内，panic 不接住会让整个面板进程崩掉，
	// 而且任务状态会永远卡在 running。这里把 panic 转成一次失败，进程不挂、状态不卡死。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("备份任务 panic: %v", r)
			backupJob.failWith("备份任务出了内部错误，已自动停下，看面板日志排查")
		}
	}()

	ts := time.Now().Format("20060102-150405")
	fname := "backup-" + ts + ".tar.gz"
	fpath := filepath.Join(backupsDir(), fname)

	kind, note, scope := "full", "全部网站文件和面板台账", ""
	var entries []archiveEntry

	if rel != "" {
		p, err := safePath(rel)
		if err != nil {
			backupJob.failWith("无权访问这个路径")
			return
		}
		entries = append(entries, archiveEntry{p, "files/" + filepath.ToSlash(rel)})
		kind, note = "path", rel
	} else {
		backupJob.setStage("读取要备份的东西")
		storeMu.RLock()
		plan, msg := parseBackupPlan(m)
		storeMu.RUnlock()
		if plan == nil {
			backupJob.failWith(msg)
			return
		}
		// entries() 会把每个库导出成 SQL（慢），必须在锁外做
		backupJob.setStage("导出数据库")
		ent, man, err := plan.entries()
		defer os.RemoveAll(filepath.Join(DataDir, "tmp-sql"))
		defer os.RemoveAll(filepath.Join(DataDir, "tmp-manifest"))
		if err != nil {
			backupJob.failWith("备份准备失败：" + err.Error())
			return
		}
		entries = ent
		kind = man.Kind
		scope = plan.scopeDesc()
		note = scope
	}

	backupJob.setStage("打包中（网站文件 + 数据库），大站要等一会儿")
	// 备份包里有证书私钥和库密码，落盘就加密（钥匙不存在会当场生成一把）。
	if err := createTarGzOpt(fpath, entries, backupEncryptEnabled()); err != nil {
		_ = os.Remove(fpath)
		backupJob.failWith("备份失败：" + err.Error())
		return
	}
	// 包里可能有证书私钥和库密码，只给 root 读写
	_ = os.Chmod(fpath, 0o600)
	info, _ := os.Stat(fpath)
	var size int64
	if info != nil {
		size = info.Size()
	} else {
		size = 0
	}

	// 落盘就验一遍：读整包是慢活，放在锁外做，别占着台账锁
	vstate, vmsg := verifyBackupPackage(fpath)
	verifiedAt := ""
	if vstate != backupVerifyNone {
		verifiedAt = now()
	}

	// 只有写台账这一下才拿全局写锁
	storeMu.Lock()
	item := BackupItem{
		ID: db.next("backups"), Filename: fname, Kind: kind, Scope: scope, Note: note,
		Size: size, CreatedAt: now(),
		VerifyState: vstate, VerifyMsg: vmsg, VerifiedAt: verifiedAt,
	}
	db.Backups = append(db.Backups, item)
	// 到手就核一次总量上限：超了从最老的删，刚做的这份永远留
	pruned, freed := pruneSiteBackupsTo(capLimitBytes(setCapSiteMB, capSiteDefaultMB))
	if pruned > 0 {
		db.logOp(user, "按上限清旧备份", itoa(pruned)+" 个，腾出 "+humanSize(freed))
	}
	db.save()
	db.logOp(user, "创建备份", fname+" "+scope)
	storeMu.Unlock()
	// 台账变了，存储总览的缓存跟着作废
	invalidateStorageCache()

	hint := "备份完成，存在面板自己的备份目录里（" + humanSize(size) + "）"
	if kind == "selective" {
		hint = "备份完成（" + humanSize(size) + "）。这个包里可能有证书私钥和库密码，别放网盘"
	}
	if pruned > 0 {
		hint += "；按上限清掉了 " + itoa(pruned) + " 个更老的，腾出 " + humanSize(freed)
	}
	// 开了"备份存到别处"就先送一份，再报完成：这样"备份完成"这句话出口的时候，
	// 另一份已经在路上或者已经明确知道没送到。送失败不改这次备份的结果，只多一句说明。
	if msg := mirrorPushWithin(fpath); msg != "" {
		hint += "；" + msg
	}
	backupJob.succeed(item.ID, hint)
}
