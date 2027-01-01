// AI 部署的静态包检查器。
//
// 干的活：收包 → 看路径 → 看后缀 → 看真实类型 → 解到隔离区 → 复算文件清单。
// 不承诺识别所有恶意前端内容；它保证的是“文件和目录结构可控”。
//
// 和备份解包器（migrate.go 的 extractZip）刻意分开：
//   - 备份包遇到软链接是“跳过”，AI 包必须整包拒绝，不能跳过了还报成功；
//   - 备份包允许 PHP，AI 包一律不收；
//   - 备份包不需要文件清单指纹，AI 包必须有，发布时要复核。
package panel

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime/multipart"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ---------- 收包 ----------

// aiReceiveFromMultipart 取 file 字段写到 dst，边写边算 SHA-256。
// 超过 20MB 立刻停，不把盘写满。
func aiReceiveFromMultipart(mr *multipart.Reader, dst string) (int64, string, error) {
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return 0, "", errAINoFile
		}
		if err != nil {
			// MaxBytesReader 超限时这里报错，按“包太大”处理
			return 0, "", err
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- dst 是刚建的隔离目录里的固定文件名
		if err != nil {
			_ = part.Close()
			return 0, "", err
		}
		h := sha256.New()
		n, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(part, aiMaxPackageBytes+1))
		cerrClose := out.Close()
		_ = part.Close()
		if cerr != nil {
			return n, "", cerr
		}
		if cerrClose != nil {
			return n, "", cerrClose
		}
		if n > aiMaxPackageBytes {
			return n, "", errAIPackageTooLarge
		}
		if n == 0 {
			return 0, "", errAINoFile
		}
		return n, hex.EncodeToString(h.Sum(nil)), nil
	}
}

// ---------- 违规清单 ----------

type aiIssueList struct {
	Items []AIDeployIssue
	Total int
	max   int
}

func newAIIssues() *aiIssueList { return &aiIssueList{Items: []AIDeployIssue{}, max: 100} }

func (l *aiIssueList) add(i AIDeployIssue) {
	l.Total++
	if len(l.Items) < l.max {
		l.Items = append(l.Items, i)
	}
}

func (l *aiIssueList) empty() bool { return l.Total == 0 }

// ---------- 扫描结果 ----------

type aiFileEntry struct {
	Rel  string
	Size int64
	SHA  string
	Mode os.FileMode
}

type aiScanResult struct {
	Files          int
	UnpackedBytes  int64
	ManifestSHA256 string
	Entrypoint     string
	Violations     []AIDeployIssue
	ViolationTotal int
	Warnings       []AIDeployIssue
	Changes        *AIDeployChanges
}

var aiDriveRe = regexp.MustCompile(`^[A-Za-z]:`)

// aiCleanEntryName 规范化 zip 条目名。返回空表示这条不能用。
func aiCleanEntryName(raw string) string {
	n := strings.ReplaceAll(raw, "\\", "/")
	for strings.HasPrefix(n, "./") {
		n = n[2:]
	}
	return n
}

// aiCheckEntryName 检查路径本身，返回可用的相对路径和问题。
func aiCheckEntryName(name string) (string, *AIDeployIssue) {
	if name == "" {
		return "", &AIDeployIssue{Error: "INVALID_PATH", Msg: "包里有空路径", Action: "重新打包"}
	}
	if strings.HasPrefix(name, "/") || aiDriveRe.MatchString(name) {
		return "", &AIDeployIssue{Error: "PATH_TRAVERSAL", Path: name, Msg: "包里用了绝对路径", Action: "改成包内相对路径"}
	}
	if utf8.RuneCountInString(name) != len(name) || !utf8.ValidString(name) {
		return "", &AIDeployIssue{Error: "INVALID_PATH", Path: name, Msg: "文件名不是合法 UTF-8", Action: "把文件名改成英文或正常中文"}
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", &AIDeployIssue{Error: "INVALID_PATH", Path: name, Msg: "文件名里有控制字符", Action: "重新打包"}
		}
	}
	segs := strings.Split(name, "/")
	clean := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" {
			return "", &AIDeployIssue{Error: "INVALID_PATH", Path: name, Msg: "路径里有空的层级（重复斜杠）", Action: "重新打包"}
		}
		if s == "." || s == ".." {
			return "", &AIDeployIssue{Error: "PATH_TRAVERSAL", Path: name, Msg: "路径里有 . 或 ..", Action: "包内只能用正常子目录"}
		}
		if strings.HasPrefix(s, ".") {
			return "", &AIDeployIssue{Error: "DOTFILE_NOT_ALLOWED", Path: name, Msg: "不允许点开头的文件或目录", Action: "删掉 " + s + " 再打包"}
		}
		if s == "node_modules" || s == "__MACOSX" {
			return "", &AIDeployIssue{Error: "INVALID_PATH", Path: name, Msg: "包里带了不该发布的目录", Action: "删掉 " + s + " 再打包"}
		}
		clean = append(clean, s)
	}
	out := strings.Join(clean, "/")
	if len(out) > aiMaxPathBytes {
		return "", &AIDeployIssue{Error: "INVALID_PATH", Path: out, Actual: itoa(len(out)) + " 字节",
			Limit: itoa(aiMaxPathBytes) + " 字节", Msg: "路径太长了", Action: "把目录层级压短一点"}
	}
	return out, nil
}

func aiExtOf(name string) string {
	base := path.Base(name)
	i := strings.LastIndex(base, ".")
	if i <= 0 || i == len(base)-1 {
		return ""
	}
	return strings.ToLower(base[i+1:])
}

// ---------- 主流程 ----------

type aiZipPlan struct {
	name string
	rel  string
	f    *zip.File
}

func aiScanPackage(pkgPath, workDir, baseRoot string) (*aiScanResult, error) {
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	res := &aiScanResult{Violations: []AIDeployIssue{}, Warnings: []AIDeployIssue{}}
	bad := newAIIssues()
	lim := currentUploadLimit() // 这台机器这一档收多大的图、多长的音频

	var plans []aiZipPlan
	seen := map[string]string{} // 小写路径 -> 第一次出现的原样路径
	var declared int64
	hasIndex := false
	tooBig := false

	for _, f := range zr.File {
		raw := aiCleanEntryName(f.Name)
		isDir := f.FileInfo().IsDir() || strings.HasSuffix(raw, "/")
		if isDir {
			raw = strings.TrimSuffix(raw, "/")
			if raw == "" {
				continue
			}
		}
		rel, issue := aiCheckEntryName(raw)
		if issue != nil {
			bad.add(*issue)
			continue
		}
		lower := strings.ToLower(rel)
		if prev, ok := seen[lower]; ok {
			note := "路径重复"
			if prev != rel {
				note = "只有大小写不同的路径，Linux 上会互相覆盖"
			}
			bad.add(AIDeployIssue{Error: "DUPLICATE_PATH", Path: rel, Msg: note, Action: "改成唯一路径"})
			continue
		}
		seen[lower] = rel

		mode := f.Mode()
		if mode&os.ModeSymlink != 0 || (!mode.IsRegular() && !isDir) {
			bad.add(AIDeployIssue{Error: "LINK_NOT_ALLOWED", Path: rel, Msg: "包里带软链接或特殊文件", Action: "删掉链接，换成真实文件"})
			continue
		}
		if isDir {
			continue
		}

		res.Files++
		if res.Files > aiMaxFiles {
			if !tooBig {
				bad.add(AIDeployIssue{Error: "TOO_MANY_FILES", Actual: itoa(res.Files), Limit: itoa(aiMaxFiles),
					Msg: "文件太多了", Action: "合并或删掉不必要的文件"})
				tooBig = true
			}
			continue
		}
		depth := strings.Count(rel, "/") + 1
		if depth > aiMaxDepth {
			bad.add(AIDeployIssue{Error: "DIRECTORY_TOO_DEEP", Path: rel, Actual: itoa(depth), Limit: itoa(aiMaxDepth),
				Msg: "目录太深了", Action: "把结构拍平一点"})
			continue
		}
		ext := aiExtOf(rel)
		if ext == "" {
			bad.add(AIDeployIssue{Error: "FILE_TYPE_NOT_ALLOWED", Path: rel, Msg: "文件没有后缀，认不出类型",
				Action: "补上正确后缀，或者删掉这个文件"})
			continue
		}
		kindOfExt, ok := aiAllowedExt[ext]
		if !ok {
			// 视频单独给一句话：不是"类型不允许"这么含糊，而是明确告诉他用外链，
			// 不然 AI 会以为补个后缀或者换个格式就能过，白折腾一轮。
			if aiExtIsVideo(ext) {
				bad.add(AIDeployIssue{Error: "VIDEO_NOT_ALLOWED", Path: rel, Actual: "." + ext,
					Msg: "这个站不收视频", Action: "传 B 站，拿嵌入代码贴到页面里；站里只放一行 iframe"})
				continue
			}
			bad.add(AIDeployIssue{Error: "FILE_TYPE_NOT_ALLOWED", Path: rel, Actual: "." + ext,
				Msg: "这个站只收纯静态文件，不收 ." + ext, Action: "删掉这个文件；服务端程序不能借着 AI 发布传上来"})
			continue
		}
		// 单个文件多大算"太大"，跟着这台机器的档位走：小机器图上 2MB 就够，
		// 放开档能给到 5MB。总上限还是不超过契约里的 10MB。
		perKind := int64(aiMaxFileBytes)
		switch kindOfExt {
		case "image":
			if v := lim.ImageMax; v > 0 && v < perKind {
				perKind = v
			}
		case "audio":
			if v := lim.AudioMax; v > 0 && v < perKind {
				perKind = v
			}
		}
		if int64(f.UncompressedSize64) > perKind {
			bad.add(AIDeployIssue{Error: "FILE_TOO_LARGE", Path: rel, Actual: humanSize(int64(f.UncompressedSize64)),
				Limit: humanSize(perKind), Msg: "单个文件太大", Action: aiSizeAction(kindOfExt)})
			continue
		}
		declared += int64(f.UncompressedSize64)
		if declared > aiMaxUnpackedBytes && !tooBig {
			bad.add(AIDeployIssue{Error: "UNPACKED_TOO_LARGE", Actual: humanSize(declared),
				Limit: humanSize(aiMaxUnpackedBytes), Msg: "解开以后太大了", Action: "精简包内容"})
			tooBig = true
		}
		if rel == "index.html" {
			hasIndex = true
		}
		plans = append(plans, aiZipPlan{name: f.Name, rel: rel, f: f})
	}

	if !hasIndex {
		bad.add(AIDeployIssue{Error: "ENTRYPOINT_MISSING", Path: "index.html",
			Msg: "包根没有 index.html", Action: "把网站首页放在 zip 最外层，别套一层文件夹"})
	}

	res.Violations = bad.Items
	res.ViolationTotal = bad.Total
	if hasIndex {
		res.Entrypoint = "index.html"
	}

	// 路径/链接/类型有问题时不解包：既省时间，也避免把可疑内容落到盘上。
	if bad.Total > 0 {
		return res, nil
	}

	unpackDir := filepath.Join(workDir, "unpacked")
	if err := os.MkdirAll(unpackDir, 0o700); err != nil {
		return res, err
	}
	entries, extractIssues := aiExtractEntries(plans, unpackDir)
	if len(extractIssues) > 0 {
		res.Violations = append(res.Violations, extractIssues...)
		res.ViolationTotal += len(extractIssues)
		return res, nil
	}
	for _, e := range entries {
		res.UnpackedBytes += e.Size
	}

	// 解包后再按真实内容查一遍：后缀说是一回事，文件里是什么是另一回事。
	contentIssues, warnings := aiInspectFiles(unpackDir, entries)
	res.Violations = append(res.Violations, contentIssues...)
	res.ViolationTotal += len(contentIssues)
	res.Warnings = append(res.Warnings, warnings...)

	sort.Slice(entries, func(i, j int) bool { return entries[i].Rel < entries[j].Rel })
	res.ManifestSHA256 = aiManifestHash(entries)
	res.Changes = aiDiffAgainst(baseRoot, entries)

	// 预检本身也要限总量：声明小、实际大，这里兜底。
	if res.UnpackedBytes > aiMaxUnpackedBytes {
		res.Violations = append(res.Violations, AIDeployIssue{
			Error: "UNPACKED_TOO_LARGE", Actual: humanSize(res.UnpackedBytes),
			Limit: humanSize(aiMaxUnpackedBytes), Msg: "解开以后太大了", Action: "精简包内容"})
	}
	return res, nil
}

// aiExtractEntries 把通过初检的条目落到隔离目录，边写边核对真实大小。
func aiExtractEntries(plans []aiZipPlan, dest string) ([]aiFileEntry, []AIDeployIssue) {
	var out []aiFileEntry
	var issues []AIDeployIssue
	var written int64
	for _, p := range plans {
		target := filepath.Join(dest, filepath.FromSlash(p.rel))
		if !isWithin(dest, target) {
			issues = append(issues, AIDeployIssue{Error: "PATH_TRAVERSAL", Path: p.rel, Msg: "解包目标越界", Action: "重新打包"})
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			issues = append(issues, AIDeployIssue{Error: "PACKAGE_INVALID", Path: p.rel, Msg: "建目录失败：" + err.Error(), Action: "重试或联系管理员"})
			continue
		}
		src, err := p.f.Open()
		if err != nil {
			issues = append(issues, AIDeployIssue{Error: "PACKAGE_INVALID", Path: p.rel, Msg: "包内文件读不出来", Action: "重新打包"})
			continue
		}
		h := sha256.New()
		mode := os.FileMode(0o644)
		outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) // #nosec G304 -- target 已用 isWithin 确认在隔离目录内
		if err != nil {
			_ = src.Close()
			issues = append(issues, AIDeployIssue{Error: "INSUFFICIENT_DISK", Path: p.rel, Msg: "写不进隔离区：" + err.Error(), Action: "检查磁盘空间"})
			continue
		}
		declared := int64(p.f.UncompressedSize64)
		limit := declared + 1
		if declared <= 0 {
			limit = aiMaxFileBytes + 1
		}
		n, cerr := io.Copy(io.MultiWriter(outF, h), io.LimitReader(src, limit))
		closeErr := outF.Close()
		_ = src.Close()
		if cerr != nil || closeErr != nil {
			issues = append(issues, AIDeployIssue{Error: "PACKAGE_INVALID", Path: p.rel, Msg: "解包失败", Action: "重新打包"})
			continue
		}
		if declared > 0 && n > declared {
			issues = append(issues, AIDeployIssue{Error: "PACKAGE_INVALID", Path: p.rel,
				Actual: humanSize(n), Limit: humanSize(declared),
				Msg: "文件实际大小和包里声明的不一致", Action: "重新打包"})
			continue
		}
		if n > aiMaxFileBytes {
			issues = append(issues, AIDeployIssue{Error: "FILE_TOO_LARGE", Path: p.rel, Actual: humanSize(n),
				Limit: humanSize(aiMaxFileBytes), Msg: "单个文件太大", Action: "压一压"})
			continue
		}
		written += n
		if written > aiMaxUnpackedBytes {
			issues = append(issues, AIDeployIssue{Error: "UNPACKED_TOO_LARGE", Actual: humanSize(written),
				Limit: humanSize(aiMaxUnpackedBytes), Msg: "解开以后太大了", Action: "精简包内容"})
			break
		}
		out = append(out, aiFileEntry{Rel: p.rel, Size: n, SHA: hex.EncodeToString(h.Sum(nil)), Mode: mode})
	}
	return out, issues
}

// ---------- 内容检查 ----------

var (
	aiExtScriptRe = regexp.MustCompile(`(?i)<script[^>]+src\s*=\s*["']https?://`)
	aiExtIframeRe = regexp.MustCompile(`(?i)<iframe[^>]+src\s*=\s*["']https?://`)
	aiExtFormRe   = regexp.MustCompile(`(?i)<form[^>]+action\s*=\s*["']https?://`)
)

// aiInspectFiles 逐文件核对真实类型、编码和服务端代码标记。
func aiInspectFiles(dir string, entries []aiFileEntry) ([]AIDeployIssue, []AIDeployIssue) {
	var issues []AIDeployIssue
	var warns []AIDeployIssue
	for _, e := range entries {
		p := filepath.Join(dir, filepath.FromSlash(e.Rel))
		data, err := os.ReadFile(p) // #nosec G304 -- p 由隔离目录 + 已校验的相对路径拼出
		if err != nil {
			issues = append(issues, AIDeployIssue{Error: "PACKAGE_INVALID", Path: e.Rel, Msg: "读不出解包后的文件", Action: "重新打包"})
			continue
		}
		ext := aiExtOf(e.Rel)
		kind := aiAllowedExt[ext]

		switch kind {
		case "image", "font", "media", "doc":
			if ext == "svg" {
				if !utf8.Valid(data) {
					issues = append(issues, AIDeployIssue{Error: "FILE_TYPE_MISMATCH", Path: e.Rel, Msg: "SVG 不是正常文本", Action: "换成真正的 SVG 文件"})
					continue
				}
				if !bytes.Contains(bytes.ToLower(data), []byte("<svg")) {
					issues = append(issues, AIDeployIssue{Error: "FILE_TYPE_MISMATCH", Path: e.Rel, Msg: "后缀是 .svg，内容不像 SVG", Action: "核对文件内容"})
					continue
				}
			} else if !aiMagicOK(ext, data) {
				issues = append(issues, AIDeployIssue{Error: "FILE_TYPE_MISMATCH", Path: e.Rel,
					Msg: "后缀是 ." + ext + "，但文件内容不是这种格式", Action: "别把程序或别的格式改成图片后缀"})
				continue
			}
		default: // 文本类
			if !utf8.Valid(data) {
				issues = append(issues, AIDeployIssue{Error: "FILE_TYPE_MISMATCH", Path: e.Rel,
					Msg: "文本文件不是 UTF-8，或者根本不是文本", Action: "另存为 UTF-8；二进制文件别改后缀"})
				continue
			}
		}

		if aiIsTextExt(ext) {
			if bytes.Contains(data, []byte("<?php")) || bytes.Contains(data, []byte("<?=")) {
				issues = append(issues, AIDeployIssue{Error: "SERVER_CODE_NOT_ALLOWED", Path: e.Rel,
					Msg: "文件里写了 PHP 代码", Action: "这里只收不用后台的纯网页，把服务端代码去掉"})
				continue
			}
		}

		if ext == "html" || ext == "htm" || ext == "svg" {
			var kinds []string
			if aiExtScriptRe.Match(data) {
				kinds = append(kinds, "外部脚本")
			}
			if aiExtIframeRe.Match(data) {
				kinds = append(kinds, "外部 iframe")
			}
			if aiExtFormRe.Match(data) {
				kinds = append(kinds, "外部表单提交地址")
			}
			if len(kinds) > 0 {
				warns = append(warns, AIDeployIssue{Path: e.Rel,
					Msg: "这个页面引用了" + strings.Join(kinds, "、"), Action: "确认这些外部资源是你信任的"})
			}
		}
	}
	return issues, warns
}

// aiExtIsVideo 视频后缀。这些一律不收，理由跟网站文件上传那边一样：流量扛不住。
func aiExtIsVideo(ext string) bool {
	switch ext {
	case "mp4", "webm", "mov", "m4v", "avi", "mkv", "flv", "wmv", "mpeg", "mpg", "3gp", "ts", "m3u8":
		return true
	}
	return false
}

// aiSizeAction 超限时给 AI 的下一步动作，别只说"太大"。
func aiSizeAction(kind string) string {
	switch kind {
	case "image":
		return "把图压一下再打包：长边 2000 像素、质量 80 的 JPEG/WebP，一般能小到十分之一"
	case "audio":
		return "音频降码率到 128k，或者截短；再不行就外链到音频平台"
	}
	return "压一压这个文件"
}

func aiIsTextExt(ext string) bool {
	switch ext {
	case "html", "htm", "css", "js", "mjs", "json", "txt", "xml", "webmanifest", "svg":
		return true
	}
	return false
}

// aiMagicOK 用文件头判断真实类型。宁可错杀改名文件，也不放行。
func aiMagicOK(ext string, b []byte) bool {
	has := func(off int, sig string) bool {
		if len(b) < off+len(sig) {
			return false
		}
		return string(b[off:off+len(sig)]) == sig
	}
	switch ext {
	case "png":
		return len(b) > 8 && b[0] == 0x89 && string(b[1:4]) == "PNG"
	case "jpg", "jpeg":
		return len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF
	case "gif":
		return has(0, "GIF8")
	case "webp":
		return has(0, "RIFF") && has(8, "WEBP")
	case "avif":
		return has(4, "ftypavi")
	case "ico":
		return len(b) > 4 && b[0] == 0 && b[1] == 0 && b[2] == 1 && b[3] == 0
	case "woff":
		return has(0, "wOFF")
	case "woff2":
		return has(0, "wOF2")
	case "ttf":
		return has(0, "\x00\x01\x00\x00") || has(0, "true") || has(0, "ttcf")
	case "otf":
		return has(0, "OTTO")
	case "mp4":
		return has(4, "ftyp")
	case "webm":
		return len(b) > 4 && b[0] == 0x1A && b[1] == 0x45 && b[2] == 0xDF && b[3] == 0xA3
	case "mp3":
		return has(0, "ID3") || (len(b) > 1 && b[0] == 0xFF && b[1]&0xE0 == 0xE0)
	case "ogg":
		return has(0, "OggS")
	case "wav":
		return has(0, "RIFF") && has(8, "WAVE")
	case "pdf":
		return has(0, "%PDF")
	}
	return false
}

// ---------- 指纹与差异 ----------

func aiManifestHash(entries []aiFileEntry) string {
	h := sha256.New()
	for _, e := range entries {
		_, _ = io.WriteString(h, e.Rel+"\x00"+itoa(int(e.Size))+"\x00"+e.SHA+"\x00"+e.Mode.String()+"\n")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// aiTreeHash 给一棵目录算稳定指纹。
// 优先算内容 SHA-256（静态站够用）；超过 256MB 就退回“大小 + 修改时间 + 权限”，
// 并在返回里标明模式，让人知道这份指纹有多硬。
func aiTreeHash(root string) (string, string, error) {
	if strings.TrimSpace(root) == "" {
		return "", "content", nil
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return "", "content", nil
	}
	const budget = 256 << 20
	var total int64
	mode := "content"
	type rec struct{ line string }
	var recs []rec

	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 读不了的条目跳过，不让整棵树失败
		}
		if p == root {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			tgt, _ := os.Readlink(p)
			recs = append(recs, rec{"L " + rel + " -> " + filepath.ToSlash(tgt)})
		case info.IsDir():
			recs = append(recs, rec{"D " + rel + " " + info.Mode().Perm().String()})
		case info.Mode().IsRegular():
			line := "F " + rel + " " + itoa(int(info.Size())) + " " + info.Mode().Perm().String()
			if total+info.Size() <= budget {
				if sum, herr := aiSHA256File(p); herr == nil {
					line += " " + sum
					total += info.Size()
				} else {
					line += " mtime:" + itoa64(info.ModTime().UnixNano())
					mode = "meta"
				}
			} else {
				line += " mtime:" + itoa64(info.ModTime().UnixNano())
				mode = "meta"
			}
			recs = append(recs, rec{line})
		default:
			recs = append(recs, rec{"X " + rel})
		}
		return nil
	})
	if err != nil {
		return "", mode, err
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].line < recs[j].line })
	h := sha256.New()
	for _, r := range recs {
		_, _ = io.WriteString(h, r.line+"\n")
	}
	return hex.EncodeToString(h.Sum(nil)), mode, nil
}

// aiDiffAgainst 算新包相对当前线上文件的变化，给确认页看。
func aiDiffAgainst(baseRoot string, entries []aiFileEntry) *AIDeployChanges {
	out := &AIDeployChanges{Items: []AIDeployChangeItem{}}
	newMap := make(map[string]aiFileEntry, len(entries))
	for _, e := range entries {
		newMap[e.Rel] = e
	}
	oldMap := map[string]aiFileEntry{}
	if st, err := os.Stat(baseRoot); err == nil && st.IsDir() {
		_ = filepath.WalkDir(baseRoot, func(p string, d os.DirEntry, err error) error {
			if err != nil || p == baseRoot {
				return nil
			}
			rel, rerr := filepath.Rel(baseRoot, p)
			if rerr != nil {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil || !info.Mode().IsRegular() {
				return nil
			}
			sum, herr := aiSHA256File(p)
			if herr != nil {
				sum = ""
			}
			oldMap[filepath.ToSlash(rel)] = aiFileEntry{Rel: filepath.ToSlash(rel), Size: info.Size(), SHA: sum}
			return nil
		})
	}
	const maxItems = 100
	addItem := func(it AIDeployChangeItem) {
		if len(out.Items) < maxItems {
			out.Items = append(out.Items, it)
		} else {
			out.Truncated = true
		}
	}
	for rel, e := range newMap {
		old, ok := oldMap[rel]
		if !ok {
			out.Added++
			addItem(AIDeployChangeItem{Path: rel, Change: "added", Size: e.Size})
			continue
		}
		if old.SHA != e.SHA || old.Size != e.Size {
			out.Modified++
			addItem(AIDeployChangeItem{Path: rel, Change: "modified", Size: e.Size})
		}
	}
	for rel, old := range oldMap {
		if _, ok := newMap[rel]; !ok {
			out.Deleted++
			addItem(AIDeployChangeItem{Path: rel, Change: "deleted", Size: old.Size})
		}
	}
	sort.Slice(out.Items, func(i, j int) bool {
		if out.Items[i].Change != out.Items[j].Change {
			return out.Items[i].Change < out.Items[j].Change
		}
		return out.Items[i].Path < out.Items[j].Path
	})
	return out
}

func itoa64(n int64) string {
	return strconv.FormatInt(n, 10)
}
