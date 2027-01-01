// 面板里的「使用说明」：把仓库里那本《使用说明书》直接编进二进制，页面上能看、能搜，
// AI 也能通过接口问一句话拿到对应章节原文。
//
// 为什么编进二进制，而不是当静态文件跟着 web/ 走：
//   - 部署只同步二进制和 web/ 两样东西，说明书放在仓库根上一次都没被带上去，
//     装在客户机器上的面板里根本没有这份文档；
//   - 编进去以后，就算"只换程序没换页面"，说明书照样能看。
//
// 渲染是自己写的一个 markdown 子集，不引第三方库：仓库卖点之一是纯标准库、
// 依赖只有两个且内置，为一个帮助页破这个例不值当。说明书实际用到的语法就那几种
// （标题、段落、有序/无序列表、表格、代码块、引用、分割线、图片、加粗、行内代码、链接），
// 测试里拿整本真文档过一遍。
package panel

import (
	"embed"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed assets/使用说明书.md
var helpManualMD string

//go:embed assets/screenshots
var helpShotsFS embed.FS

// helpShots 是 screenshots 子目录，按 /static/help/xxx.png 提供。
var helpShots, _ = fs.Sub(helpShotsFS, "assets/screenshots")

// ---------- 数据结构 ----------

// helpSection 是说明书里的一个 ### 小节，也是给 AI 的最小单位。
type helpSection struct {
	Key     string        // "5.3"；没编号的小节是 "5-3" 这种
	Title   string        // 标题原文（不含 ###）
	ID      string        // 页面锚点
	HTML    template.HTML // 渲染好的正文（不含标题）
	Raw     string        // 正文原文，给 AI 看，省得它啃 HTML
	Plain   string        // 去格式的纯文本，搜索用
	Chapter *helpChapter
}

// helpChapter 是 ## 级别的一章。
type helpChapter struct {
	Key      string // "5"
	Title    string
	ID       string
	Intro    template.HTML // 本章第一节 ### 之前那段
	Sections []*helpSection
}

type helpBook struct {
	Chapters []*helpChapter
	byKey    map[string]*helpSection
	byID     map[string]*helpSection
}

// helpPageView 是模板要的数据。
type helpPageView struct {
	Chapters []*helpChapter
	Current  *helpChapter
	Query    string
	Results  []helpHit
}

type helpHit struct {
	Key      string
	Title    string
	Chapter  string
	ChapterQ string
	Anchor   string
	Snippet  string
}

var (
	helpOnce sync.Once
	helpData *helpBook
)

func loadHelpBook() *helpBook {
	helpOnce.Do(func() { helpData = parseHelpBook(helpManualMD) })
	return helpData
}

// ---------- 解析 ----------

var (
	reChapterTitle = regexp.MustCompile(`^第\s*([0-9]+)\s*章`)
	reSectionKey   = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)*)\s+`)
)

func parseHelpBook(md string) *helpBook {
	book := &helpBook{byKey: map[string]*helpSection{}, byID: map[string]*helpSection{}}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")

	var cur *helpChapter
	var sec *helpSection
	var buf []string

	flush := func() {
		if len(buf) == 0 {
			return
		}
		body := strings.Join(buf, "\n")
		if sec != nil {
			sec.Raw = strings.TrimSpace(body)
			sec.HTML = template.HTML(mdToHTML(buf))
			sec.Plain = stripMD(body)
		} else if cur != nil {
			cur.Intro = template.HTML(mdToHTML(buf))
		}
		buf = nil
	}

	skipTOC := false
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "## "):
			flush()
			title := strings.TrimSpace(line[3:])
			// 原文那份「目录」的链接是给 markdown 阅读器用的，页面自己生成目录
			if title == "目录" {
				skipTOC = true
				cur, sec = nil, nil
				continue
			}
			skipTOC = false
			ch := &helpChapter{Title: title}
			if m := reChapterTitle.FindStringSubmatch(title); m != nil {
				ch.Key = m[1]
				ch.ID = "ch" + m[1]
			} else {
				ch.Key = fmt.Sprintf("x%d", len(book.Chapters)+1)
				ch.ID = ch.Key
			}
			book.Chapters = append(book.Chapters, ch)
			cur, sec = ch, nil
		case strings.HasPrefix(line, "### "):
			flush()
			if skipTOC || cur == nil {
				continue
			}
			title := strings.TrimSpace(line[4:])
			s := &helpSection{Title: title, Chapter: cur}
			if m := reSectionKey.FindStringSubmatch(title); m != nil {
				s.Key = m[1]
				s.ID = "s" + strings.ReplaceAll(s.Key, ".", "-")
			} else {
				s.Key = fmt.Sprintf("%s-%d", cur.Key, len(cur.Sections)+1)
				s.ID = "s-" + s.Key
			}
			cur.Sections = append(cur.Sections, s)
			book.byKey[s.Key] = s
			book.byID[s.ID] = s
			sec = s
		default:
			if skipTOC {
				continue
			}
			buf = append(buf, line)
		}
	}
	flush()
	return book
}

// stripMD 把一段正文去掉标记，只留能读的字，搜索用。
func stripMD(s string) string {
	var out []string
	inFence := false
	for _, ln := range strings.Split(s, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "```") {
			inFence = !inFence
			continue
		}
		if inFence || t == "" || t == "---" || strings.HasPrefix(t, "|") {
			continue
		}
		t = strings.TrimLeft(t, "-*>#")
		t = strings.TrimSpace(t)
		t = reImg.ReplaceAllString(t, "$1")
		t = reLink.ReplaceAllString(t, "$1")
		t = strings.ReplaceAll(t, "**", "")
		t = strings.ReplaceAll(t, "`", "")
		if t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, " ")
}

// ---------- markdown 子集渲染 ----------

var (
	reImg     = regexp.MustCompile(`!\[([^\]]*)\]\(\s*([^)\s]+)\s*\)`)
	reLink    = regexp.MustCompile(`\[([^\]]+)\]\(\s*([^)\s]+)\s*\)`)
	reBold    = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reCode    = regexp.MustCompile("`([^`]+)`")
	reOrdered = regexp.MustCompile(`^([0-9]+)\.\s+`)
	reHr      = regexp.MustCompile(`^-{3,}$`)
	reTblSep  = regexp.MustCompile(`^\|?[\s:|-]+\|[\s:|-]*$`)
)

// inlineLine 处理一行里的行内标记。先转义再加标签，正文里写 <script> 只会显示成字。
// 行内代码先换成占位符，免得里面的 ** 被当成粗体。
func inlineLine(s string) string {
	var codes []string
	s = html.EscapeString(s)
	s = reCode.ReplaceAllStringFunc(s, func(m string) string {
		codes = append(codes, m[1:len(m)-1])
		return "\x00" + strconv.Itoa(len(codes)-1) + "\x00"
	})
	s = reImg.ReplaceAllStringFunc(s, func(m string) string {
		sub := reImg.FindStringSubmatch(m)
		src := sub[2]
		if !strings.HasPrefix(src, "http") {
			src = "/static/help/" + pathBase(src)
		}
		return `<img src="` + src + `" alt="` + sub[1] + `" loading="lazy">`
	})
	s = reLink.ReplaceAllStringFunc(s, func(m string) string {
		sub := reLink.FindStringSubmatch(m)
		if strings.HasPrefix(sub[2], "#") {
			return sub[1]
		}
		return `<a href="` + sub[2] + `" target="_blank" rel="noopener">` + sub[1] + `</a>`
	})
	s = reBold.ReplaceAllString(s, "<strong>$1</strong>")

	parts := strings.Split(s, "\x00")
	var b strings.Builder
	for i, p := range parts {
		if i%2 == 1 {
			if idx, err := strconv.Atoi(p); err == nil && idx < len(codes) {
				b.WriteString("<code>" + codes[idx] + "</code>")
				continue
			}
		}
		b.WriteString(p)
	}
	return b.String()
}

func pathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// mdToHTML 渲染一段正文（不含 ### 及更高级标题）。
func mdToHTML(lines []string) string {
	var b strings.Builder
	i := 0
	for i < len(lines) {
		t := strings.TrimSpace(lines[i])
		switch {
		case t == "":
			i++
		case strings.HasPrefix(t, "```"):
			lang := strings.TrimSpace(strings.TrimPrefix(t, "```"))
			var code []string
			i++
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				code = append(code, lines[i])
				i++
			}
			i++ // 吃掉收尾的 ```
			b.WriteString(`<pre class="help-code"><code`)
			if lang != "" {
				b.WriteString(` data-lang="` + html.EscapeString(lang) + `"`)
			}
			b.WriteString(`>` + html.EscapeString(strings.Join(code, "\n")) + "</code></pre>\n")
		case strings.HasPrefix(t, "#### "):
			b.WriteString(`<h4 class="help-h4">` + inlineLine(strings.TrimSpace(t[5:])) + "</h4>\n")
			i++
		case strings.HasPrefix(t, "|"):
			var rows []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|") {
				rows = append(rows, strings.TrimSpace(lines[i]))
				i++
			}
			b.WriteString(renderTable(rows))
		case reHr.MatchString(t):
			b.WriteString("<hr>\n")
			i++
		case strings.HasPrefix(t, ">"):
			var quoted []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				q := strings.TrimSpace(lines[i])
				quoted = append(quoted, strings.TrimSpace(strings.TrimPrefix(q, ">")))
				i++
			}
			b.WriteString("<blockquote>" + inlineLine(strings.Join(quoted, " ")) + "</blockquote>\n")
		case isListLine(lines[i]):
			var block string
			block, i = renderList(lines, i)
			b.WriteString(block)
		default:
			var para []string
			for i < len(lines) {
				ct := strings.TrimSpace(lines[i])
				if ct == "" || strings.HasPrefix(ct, "```") || strings.HasPrefix(ct, "|") ||
					strings.HasPrefix(ct, ">") || strings.HasPrefix(ct, "#### ") ||
					isListLine(lines[i]) || reHr.MatchString(ct) {
					break
				}
				para = append(para, ct)
				i++
			}
			b.WriteString("<p>" + inlineLine(joinPara(para)) + "</p>\n")
		}
	}
	return b.String()
}

// joinPara 把段落里的多行接成一句：中文直接接，英文/数字之间补一个空格。
func joinPara(lines []string) string {
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			prev := b.String()
			if prev != "" && l != "" && isASCIIWordEdge(lastRune(prev)) && isASCIIWordEdge(firstRune(l)) {
				b.WriteString(" ")
			}
		}
		b.WriteString(l)
	}
	return b.String()
}

func lastRune(s string) rune {
	rs := []rune(s)
	if len(rs) == 0 {
		return 0
	}
	return rs[len(rs)-1]
}

func firstRune(s string) rune {
	rs := []rune(s)
	if len(rs) == 0 {
		return 0
	}
	return rs[0]
}

func isASCIIWordEdge(r rune) bool {
	return r < 128 && (r == '_' ||
		(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
}

func isListLine(line string) bool {
	t := strings.TrimSpace(line)
	if reOrdered.MatchString(t) {
		return true
	}
	return strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")
}

// renderList 画列表。缩进比本级深的算子列表，挂到上一项里面。
func renderList(lines []string, start int) (string, int) {
	base := leadingSpaces(lines[start])
	ordered := reOrdered.MatchString(strings.TrimSpace(lines[start]))
	type listItem struct {
		text string
		subs []string
	}
	var items []listItem
	i := start
	for i < len(lines) {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			// 列表中间的空行：下一行还是本层列表项就跳过，否则收尾
			if i+1 < len(lines) && isListLine(lines[i+1]) && leadingSpaces(lines[i+1]) >= base {
				i++
				continue
			}
			break
		}
		if !isListLine(lines[i]) {
			break
		}
		indent := leadingSpaces(lines[i])
		if indent < base {
			break
		}
		if indent > base {
			var sub string
			sub, i = renderList(lines, i)
			if len(items) == 0 {
				items = append(items, listItem{subs: []string{sub}})
			} else {
				items[len(items)-1].subs = append(items[len(items)-1].subs, sub)
			}
			continue
		}
		items = append(items, listItem{text: stripBullet(t)})
		i++
	}

	var b strings.Builder
	if ordered {
		b.WriteString("<ol>\n")
	} else {
		b.WriteString("<ul>\n")
	}
	for _, it := range items {
		b.WriteString("<li>" + inlineLine(it.text) + strings.Join(it.subs, "") + "</li>\n")
	}
	if ordered {
		b.WriteString("</ol>\n")
	} else {
		b.WriteString("</ul>\n")
	}
	return b.String(), i
}

func stripBullet(t string) string {
	if m := reOrdered.FindString(t); m != "" {
		return strings.TrimSpace(strings.TrimPrefix(t, m))
	}
	t = strings.TrimPrefix(t, "- ")
	t = strings.TrimPrefix(t, "* ")
	return strings.TrimSpace(t)
}

func leadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func renderTable(rows []string) string {
	var b strings.Builder
	b.WriteString(`<div class="help-table"><table>`)
	body := 0
	for _, r := range rows {
		if reTblSep.MatchString(r) {
			continue
		}
		tag := "td"
		if body == 0 {
			tag = "th"
		}
		b.WriteString("<tr>")
		for _, c := range splitRow(r) {
			b.WriteString("<" + tag + ">" + inlineLine(c) + "</" + tag + ">")
		}
		b.WriteString("</tr>")
		body++
	}
	b.WriteString("</table></div>\n")
	return b.String()
}

func splitRow(r string) []string {
	r = strings.TrimSpace(r)
	r = strings.TrimPrefix(r, "|")
	r = strings.TrimSuffix(r, "|")
	parts := strings.Split(r, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

// ---------- 搜索 ----------

func helpSearch(book *helpBook, q string) []helpHit {
	var hits []helpHit
	lq := strings.ToLower(q)
	for _, ch := range book.Chapters {
		for _, s := range ch.Sections {
			idx := strings.Index(strings.ToLower(s.Title+" "+s.Plain), lq)
			if idx < 0 {
				continue
			}
			// 标题命中优先，正文命中给片段
			snippet := s.Plain
			if i := strings.Index(strings.ToLower(snippet), lq); i >= 0 {
				snippet = snippetAround(snippet, i, len(q))
			} else {
				snippet = snippetAround(s.Title+"（标题命中）", 0, 0)
			}
			hits = append(hits, helpHit{
				Key: s.Key, Title: s.Title, Chapter: ch.Title,
				ChapterQ: ch.Key, Anchor: s.ID, Snippet: snippet,
			})
			if len(hits) >= 30 {
				return hits
			}
		}
	}
	return hits
}

// snippetAround 取命中词前后一小段，按字切，不会切出半个汉字。
func snippetAround(text string, byteIdx, qlen int) string {
	if byteIdx > len(text) {
		byteIdx = 0
	}
	// 万一落到汉字中间，往回退到合法边界
	for byteIdx > 0 && !utf8.RuneStart(text[byteIdx]) {
		byteIdx--
	}
	rs := []rune(text)
	start := utf8.RuneCountInString(text[:byteIdx]) - 30
	if start < 0 {
		start = 0
	}
	end := start + 30 + qlen + 40
	if end > len(rs) {
		end = len(rs)
	}
	out := string(rs[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(rs) {
		out += "…"
	}
	return out
}

// ---------- 页面与接口 ----------

// helpPageSection 给每个功能页指到说明书里讲它的那一节。
// 没有对应章节的页面不写进来，页面上就不显示那个按钮。
var helpPageSection = map[string]string{
	"dashboard": "5.1",
	"sites":     "5.2",
	"customers": "5.2.4",
	"databases": "5.3",
	"files":     "5.4",
	"logs":      "5.4.2",
	"migrate":   "5.4.3",
	"cron":      "5.5",
	"firewall":  "5.6",
	"ssl":       "5.7",
	"apps":      "5.8",
	"php":       "5.8.1",
	"docker":    "5.9",
	"settings":  "5.10",
	"backup":    "8.2",
}

// helpLink 返回"这一页怎么用"该跳去哪儿，形如 /help?ch=5#s5-3。
func helpLink(page string) string {
	key, ok := helpPageSection[page]
	if !ok {
		return ""
	}
	book := loadHelpBook()
	s, ok := book.byKey[key]
	if !ok || s.Chapter == nil {
		return ""
	}
	return "/help?ch=" + s.Chapter.Key + "#" + s.ID
}

func handleHelp(w http.ResponseWriter, r *http.Request) {
	book := loadHelpBook()
	view := &helpPageView{Chapters: book.Chapters}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	view.Query = q
	if q != "" {
		view.Results = helpSearch(book, q)
		renderPage(w, "help", PageData{Active: "help", Help: view})
		return
	}
	want := strings.TrimSpace(r.URL.Query().Get("ch"))
	for _, ch := range book.Chapters {
		if ch.Key == want {
			view.Current = ch
			break
		}
	}
	if view.Current == nil && len(book.Chapters) > 0 {
		// 默认停在「第 5 章 逐页操作手册」——点进来多半是想找某一页怎么用
		for _, ch := range book.Chapters {
			if ch.Key == "5" {
				view.Current = ch
				break
			}
		}
		if view.Current == nil {
			view.Current = book.Chapters[0]
		}
	}
	renderPage(w, "help", PageData{Active: "help", Help: view})
}

// clientHelpChapterKey 是客户后台那本说明书的章号。
// 客户看到的不是整本：管理区那些章节（建站、数据库、防火墙）他一个按钮都没有，
// 翻到只会一头雾水。所以只给他第 13 章——那一章本来就用"你"称客户写的。
var clientHelpChapterKey = "13"

// clientHelpChapter 取客户那一章；说明书里要是把章号改了/删了，返回 nil，
// 页面显示"说明书里没有这一章"，不假装有内容。
func clientHelpChapter() *helpChapter {
	book := loadHelpBook()
	for _, ch := range book.Chapters {
		if ch.Key == clientHelpChapterKey {
			return ch
		}
	}
	return nil
}

// clientHelpView 是客户版帮助页的数据：只有一章，但左边照样给小节目录。
type clientHelpView struct {
	Chapter *helpChapter
}

// clientPageSection 给客户后台那两个页面指到第 13 章里的对应小节。
// 客户翻的是 /client/help（客户版布局），不是管理端的 /help——那边他进不去。
var clientPageSection = map[string]string{
	"client_sites":    "13.2",
	"client_renewals": "13.3",
}

// clientHelpLink 返回客户页上「这一页怎么用」该跳去哪儿，形如 /client/help#s13-2。
// 帮助页自己不挂这个按钮（点了也是原地转圈），返回空串。
func clientHelpLink(page string) string {
	if page == "client_help" {
		return ""
	}
	key, ok := clientPageSection[page]
	if !ok {
		return "/client/help"
	}
	book := loadHelpBook()
	s, ok := book.byKey[key]
	if !ok {
		return "/client/help"
	}
	return "/client/help#" + s.ID
}

func handleClientHelp(w http.ResponseWriter, r *http.Request) {
	pd := pageBase(r, "client_help")
	pd.ClientHelp = &clientHelpView{Chapter: clientHelpChapter()}
	renderPage(w, "client_help", pd)
}

// helpChapterByKey 按章号找一章（"4"、"13"）。留着给那几章没有 ### 小节的书：
// 目录里它们 sections 是空，内容却都在章首那段（第 4 章的菜单对照表就是）。
func helpChapterByKey(book *helpBook, key string) *helpChapter {
	for _, ch := range book.Chapters {
		if ch.Key == key {
			return ch
		}
	}
	return nil
}

// helpChapterView 把整章包成给 AI 的返回：章首原文（HTML）+ 小节清单 + 原文正文。
// 只认章号，不认 "4.1" 这种小节号——小节号由上面的 byKey 处理。
func helpChapterView(ch *helpChapter) map[string]any {
	secs := make([]map[string]any, 0, len(ch.Sections))
	for _, s := range ch.Sections {
		secs = append(secs, map[string]any{"topic": s.Key, "title": s.Title})
	}
	return map[string]any{
		"topic":      ch.Key,
		"kind":       "chapter",
		"title":      ch.Title,
		"intro_html": string(ch.Intro),
		"sections":   secs,
		"note":       "这是整章：这一章没有单独的小节编号，章首这段就是全文；下面 sections 里的小节可以按 topic 再取原文。",
	}
}

// apiHelp 给 AI 用：不带参数给章节目录，带 topic 给那一节原文，带 q 给搜索结果。
func apiHelp(w http.ResponseWriter, r *http.Request) {
	book := loadHelpBook()
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		hits := helpSearch(book, q)
		list := make([]map[string]any, 0, len(hits))
		for _, h := range hits {
			list = append(list, map[string]any{
				"topic": h.Key, "title": h.Title, "chapter": h.Chapter, "snippet": h.Snippet,
			})
		}
		okJSON(w, map[string]any{"query": q, "items": list}, "")
		return
	}

	topic := strings.TrimSpace(r.URL.Query().Get("topic"))
	if topic == "" {
		okJSON(w, map[string]any{"chapters": helpIndex(book)}, "")
		return
	}
	s, ok := book.byKey[topic]
	if !ok {
		// 章号（"4"）不是小节号：第 4 章界面地图这类章没有 ### 小节，
		// 内容全在章首那段。以前这里直接报"没有这一节"，等于把整章内容对 AI 藏了。
		if ch := helpChapterByKey(book, topic); ch != nil {
			okJSON(w, helpChapterView(ch), "")
			return
		}
		failJSON(w, "说明书里没有「"+topic+"」这一节。先不带 topic 拉一次目录看看有哪些", codeNotFound)
		return
	}
	okJSON(w, map[string]any{
		"topic":   s.Key,
		"title":   s.Title,
		"chapter": s.Chapter.Key + " " + s.Chapter.Title,
		"text":    s.Raw,
	}, "")
}

// helpIndex 是给 AI 的目录：章 + 节（编号和标题）。
func helpIndex(book *helpBook) []map[string]any {
	out := make([]map[string]any, 0, len(book.Chapters))
	for _, ch := range book.Chapters {
		secs := make([]map[string]any, 0, len(ch.Sections))
		for _, s := range ch.Sections {
			secs = append(secs, map[string]any{"topic": s.Key, "title": s.Title})
		}
		out = append(out, map[string]any{"chapter": ch.Key, "title": ch.Title, "sections": secs})
	}
	return out
}

// ---------- MCP ----------

var mcpHelpTools = []mcpTool{
	{
		name: "get_help",
		description: "查面板自己的使用说明。不带参数返回章节目录；带 topic（如 5.3、8.2）返回那一节原文；" +
			"带 q 按关键词搜。不确定某个按钮干什么、某个功能怎么用，先查这里，别猜。",
		inputSchema: objSchema(map[string]any{
			"topic": map[string]any{"type": "string", "description": "小节编号，如 5.3、8.2；不填就返回目录"},
			"q":     map[string]any{"type": "string", "description": "关键词，比如「备份」「证书」"},
		}),
		ownLock: true,
		run: func(r *http.Request, args map[string]any) (any, error) {
			book := loadHelpBook()
			if q := strings.TrimSpace(strVal(args, "q")); q != "" {
				hits := helpSearch(book, q)
				if len(hits) == 0 {
					return nil, fmt.Errorf("说明书里没找到「%s」。换个词，或者不带参数拉目录", q)
				}
				list := make([]map[string]any, 0, len(hits))
				for _, h := range hits {
					list = append(list, map[string]any{"topic": h.Key, "title": h.Title, "snippet": h.Snippet})
				}
				return map[string]any{"query": q, "items": list}, nil
			}
			topic := strings.TrimSpace(strVal(args, "topic"))
			if topic == "" {
				return map[string]any{"chapters": helpIndex(book)}, nil
			}
			s, ok := book.byKey[topic]
			if !ok {
				if ch := helpChapterByKey(book, topic); ch != nil {
					return helpChapterView(ch), nil
				}
				return nil, fmt.Errorf("说明书里没有「%s」这一节，先不带参数拉一次目录", topic)
			}
			return map[string]any{"topic": s.Key, "title": s.Title, "text": s.Raw}, nil
		},
	},
}

func init() { mcpTools = append(mcpTools, mcpHelpTools...) }
