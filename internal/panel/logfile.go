// 面板自己的日志也要落到盘上。
//
// 原先它只往标准错误写，被 systemd 收进 journald。用户不会敲 journalctl，
// 作者隔着网络也看不到，出了事等于没有日志。这里加一份
// data/logs/panel.log：单文件 1MB 换新，最多留 2 份，加起来 2MB 封顶，
// 不会把谁的小硬盘撑满。
package panel

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const (
	panelLogMax  = 1 << 20 // 单份 1MB
	panelLogKeep = 2       // 一共留 2 份（panel.log + panel.log.1）
)

type rotatingFileWriter struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
	max  int64
	keep int
}

// newRotatingFileWriter 打开（或新建）日志文件；打不开就返回 nil，
// 调用方继续用原来的输出，绝不因为日志写不了而影响面板干活。
func newRotatingFileWriter(path string, max int64, keep int) *rotatingFileWriter {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- 路径由数据目录拼出
	if err != nil {
		return nil
	}
	var size int64
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	return &rotatingFileWriter{path: path, f: f, size: size, max: max, keep: keep}
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return len(p), nil
	}
	if w.size+int64(len(p)) > w.max {
		w.rotateLocked()
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// rotateLocked 换新文件：最老的那份删掉，其余依次后退一位，
// 当前这份挪成 panel.log.1，然后从空文件重新开始。
// keep 是"总共留几份（含当前）"，所以 keep=2 只留 panel.log 和 panel.log.1。
func (w *rotatingFileWriter) rotateLocked() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	if w.keep < 2 {
		w.keep = 2
	}
	_ = os.Remove(w.path + "." + itoa(w.keep-1)) // #nosec G703 -- w.path 是面板自己的日志文件路径（数据目录 + 写死名字）
	for i := w.keep - 2; i >= 1; i-- {
		_ = os.Rename(w.path+"."+itoa(i), w.path+"."+itoa(i+1)) // #nosec G703 -- w.path 是面板自己的日志文件路径（数据目录 + 写死名字）
	}
	_ = os.Rename(w.path, w.path+".1")                                       // #nosec G703 -- w.path 是面板自己的日志文件路径（数据目录 + 写死名字）
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304,G703 -- 同上
	if err != nil {
		return
	}
	w.f = f
	w.size = 0
}

// setupPanelLog 把日志同时写到屏幕和文件。启动时调一次。
func setupPanelLog() {
	w := newRotatingFileWriter(filepath.Join(LogDir, "panel.log"), panelLogMax, panelLogKeep)
	if w == nil {
		log.Printf("面板日志写不进 %s，只留系统日志", filepath.Join(LogDir, "panel.log"))
		return
	}
	log.SetOutput(io.MultiWriter(os.Stderr, w))
}
