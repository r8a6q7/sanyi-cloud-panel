package panel

// 按站分账：从每个站的 nginx access log 里累加"发给访客的响应体字节"。
//
// 只统计这个，是因为它回答的是"哪个站吃流量"；系统更新、备份外传这些
// 不归任何站，那些算在整机总账里。两个数不能相加，页面上也分开说。
//
// 一行标准的 nginx combined 日志长这样：
//   1.2.3.4 - - [18/Dec/2026:10:00:00 +0800] "GET /a.png HTTP/1.1" 200 12345 "-" "curl/8.0"
// 其中 12345 就是这一次发出的字节（压缩后的大小）。

import (
	"bytes"
	"io"
	"os"
	"strconv"
	"strings"
)

// parseAccessBytes 从一行日志里取响应的字节数。取不到按 0 算。
//
// 不能简单按空格切：request 里本身带空格，切出来全错位。正确做法是先跳过
// 引号里的 request，后面紧跟的两个字段才是状态码和字节数。
// request 里的引号 nginx 会转义成 \x22，所以"找下一个引号"是安全的。
func parseAccessBytes(line []byte) int64 {
	s := strings.TrimRight(string(line), "\r\n")
	open := strings.IndexByte(s, '"')
	if open < 0 {
		return 0
	}
	close := strings.IndexByte(s[open+1:], '"')
	if close < 0 {
		return 0
	}
	rest := s[open+1+close+1:]
	f := strings.Fields(rest)
	if len(f) < 2 {
		return 0
	}
	// f[0] = 状态码（不校验也行），f[1] = 字节数；304 之类给 "-"
	n, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// trafficReadLog 从 offset 往后读一段，返回（这一段里发出的字节, 新的 offset, 能不能算）。
//
// offset 只前进到"最后一个完整的行尾"：日志是边写边读的，最后一截常常是半行，
// 现在数了、下次又从这半行的开头重读，就会重复记账。
func trafficReadLog(path string, prev *siteTraffic) (int64, int64, bool) {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return 0, 0, false
	}
	var offset int64
	if prev != nil && prev.Offset > 0 {
		offset = prev.Offset
	}
	// 文件比记下的位置还短 = 轮转过（logrotate 会新建一个空文件），从头读
	if fi.Size() < offset {
		offset = 0
	}
	left := fi.Size() - offset
	if left <= 0 {
		return 0, offset, true
	}
	if left > trafficLogChunk {
		left = trafficLogChunk
	}
	f, err := os.Open(path) // #nosec G304 -- path 由 siteLogFile 拼出，站点名过了 safeToken
	if err != nil {
		return 0, offset, false
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, offset, false
	}
	buf := make([]byte, left)
	n, rerr := io.ReadFull(f, buf)
	if n == 0 {
		if rerr != nil {
			return 0, offset, false
		}
		return 0, offset, true
	}
	data := buf[:n]
	lastNL := bytes.LastIndexByte(data, '\n')
	if lastNL < 0 {
		// 这一整段里连一个换行都没有：不是正常日志行（或者行长得离谱）。
		// 跳过这一段，不然每分钟都卡在同一个位置，永远追不上。
		return 0, offset + int64(n), true
	}
	var got int64
	for _, line := range bytes.Split(data[:lastNL], []byte{'\n'}) {
		got += parseAccessBytes(line)
	}
	return got, offset + int64(lastNL) + 1, true
}
