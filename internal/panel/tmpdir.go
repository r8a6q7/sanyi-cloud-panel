package panel

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// 临时文件该放哪儿。
//
// 以前所有临时文件都落在系统 /tmp：
//   - Go 收大文件上传时，超过内存阈值的部分由标准库自动写进 os.TempDir()；
//   - 数据库还原要先把 SQL 落成一个临时文件再喂 mysql；
//   - Docker 安装包（两个七十来兆）也是先下到 /tmp。
//
// 问题是 /tmp 常常是根分区，空间小；而且不少系统把它挂成 tmpfs（内存盘）。
// 传一个几百兆的站包、或者还原一个大库，**先把 /tmp 撑满**，受害的是同一台
// 机器上的 MySQL、nginx、别的业务，不是面板自己。反过来面板的数据目录一般
// 是单独一块盘、空间也大，本来就该放这儿。
//
// 做法：启动时把 TMPDIR 指到数据目录下的 tmp/，之后所有走 os.TempDir() 的
// 地方（包括标准库的 multipart）自动跟过来；少数写死 "/tmp" 的再逐个改掉。
const tmpSubDir = "tmp"

// panelTmpDir 面板自己的临时目录。
func panelTmpDir() string {
	return filepath.Join(DataDir, tmpSubDir)
}

// setupPanelTmp 启动时调一次：建目录、收紧权限、把 TMPDIR 指过来、清掉隔夜垃圾。
//
// 权限给 0700：这底下会短暂出现上传的站包、数据库还原用的 SQL，
// 里面可能有客户数据和库密码，不能让同机别的账号顺手看。
func setupPanelTmp() {
	dir := panelTmpDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		// 建不出来就别硬指了：宁可用回系统 /tmp，也不能让上传整条路挂掉。
		log.Printf("面板临时目录建不出来（%v），临时文件继续放在 %s", err, os.TempDir())
		return
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		log.Printf("面板临时目录权限没收紧（%v），建议手动 chmod 700 %s", err, dir)
	}
	if err := os.Setenv("TMPDIR", dir); err != nil {
		log.Printf("TMPDIR 没设上（%v），临时文件继续放在 %s", err, os.TempDir())
		return
	}
	cleanPanelTmp(dir)
	log.Printf("临时文件目录：%s（不再占系统 /tmp）", dir)
}

// cleanPanelTmp 清掉隔夜垃圾。
//
// 启动这一刻不会有传输在进行，但为了不误删别的东西，只删"超过一天"的：
// 上次崩溃留下的半个包、失败的还原 SQL，隔一天就该走了。
func cleanPanelTmp(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	n := 0
	var freed int64
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err == nil { // #nosec G703 -- 条目取自 os.ReadDir 的真实目录项
			n++
			freed += info.Size()
		}
	}
	if n > 0 {
		log.Printf("清掉 %d 个隔夜的临时文件，腾出约 %d MB", n, freed/1024/1024) // #nosec G706 -- 日志只打清理条数与释放大小，没有外部字符串
	}
}

// multipartTempCleaner 收完文件把标准库落盘的临时副本删掉。
//
// r.FormFile 背后是 ParseMultipartForm(32MB)：超过内存阈值的那部分会写到
// 临时目录里一个 multipart-xxxxxx 文件。标准库不会自己删——文档明说调用方
// 要负责 RemoveAll。以前没人管，每传一个大备份包就在盘上留一整份，慢性吃盘。
// 现在临时目录挪到了数据目录里，更得当场删干净。
func multipartTempCleaner(r *http.Request) {
	if r.MultipartForm == nil {
		return
	}
	_ = r.MultipartForm.RemoveAll()
}
