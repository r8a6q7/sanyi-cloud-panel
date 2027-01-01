package panel

import (
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// 说明书的解析必须认得出真文档：章节编号、锚点、目录跳过，一样不对就是页面空一半。
func TestParseHelpBookRealManual(t *testing.T) {
	book := loadHelpBook()
	if len(book.Chapters) < 10 {
		t.Fatalf("章节太少：%d，说明书没解析出来？", len(book.Chapters))
	}
	// 第 5 章逐页操作手册必须在
	var ch5 *helpChapter
	for _, c := range book.Chapters {
		if c.Key == "5" {
			ch5 = c
		}
	}
	if ch5 == nil {
		t.Fatal("没找到第 5 章")
	}
	if len(ch5.Sections) < 20 {
		t.Fatalf("第 5 章小节只有 %d 个，解析漏了", len(ch5.Sections))
	}
	// 抽查两节：编号、锚点、正文都得有
	for _, key := range []string{"5.3", "8.2"} {
		s, ok := book.byKey[key]
		if !ok {
			t.Fatalf("缺小节 %s", key)
		}
		if s.ID == "" || s.Raw == "" || s.HTML == "" {
			t.Fatalf("小节 %s 没解析完整：%+v", key, s)
		}
		if s.Chapter == nil {
			t.Fatalf("小节 %s 没挂到章上", key)
		}
	}
	// 「目录」那章不该出现在正文里（页面自己生成目录）
	for _, c := range book.Chapters {
		if c.Title == "目录" {
			t.Fatal("原文目录被当成一章了")
		}
	}
}

// 行内标记：该转的转义，该换的换成标签，图片路径要指到 /static/help/。
func TestInlineLine(t *testing.T) {
	cases := []struct{ in, want string }{
		{"**粗**", "<strong>粗</strong>"},
		{"看 `a*b` 这个", "看 <code>a*b</code> 这个"},
		{"![首页](screenshots/go-01.png)", `<img src="/static/help/go-01.png" alt="首页" loading="lazy">`},
		{"[官网](https://x.cn)", `<a href="https://x.cn" target="_blank" rel="noopener">官网</a>`},
		{"[第 5 章](#第-5-章)", "第 5 章"},
		{"<script>alert(1)</script>", "&lt;script&gt;alert(1)&lt;/script&gt;"},
	}
	for _, c := range cases {
		if got := inlineLine(c.in); got != c.want {
			t.Errorf("inlineLine(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// 表格：第一行是表头，分隔行要丢掉，单元格里的行内标记照常处理。
func TestRenderTable(t *testing.T) {
	rows := []string{
		"| 能做 | 不能做 |",
		"| --- | --- |",
		"| 看自己的站 | **改网页** |",
	}
	got := renderTable(rows)
	if strings.Count(got, "<tr>") != 2 {
		t.Fatalf("行数不对（分隔行没被丢掉？）：%s", got)
	}
	if !strings.Contains(got, "<th>能做</th>") {
		t.Fatalf("表头没出来：%s", got)
	}
	if !strings.Contains(got, "<strong>改网页</strong>") {
		t.Fatalf("单元格里的粗体没出来：%s", got)
	}
}

// 列表：两层要嵌进上一项里，不能把 <ul> 直接甩在 <ul> 底下。
func TestRenderNestedList(t *testing.T) {
	lines := []string{
		"- 第一层",
		"  - 第二层",
		"- 又一项",
	}
	got, next := renderList(lines, 0)
	if next != 3 {
		t.Fatalf("没吃完全部行，停在 %d", next)
	}
	if !strings.Contains(got, "<li>第一层<ul>") {
		t.Fatalf("子列表没挂进上一项：%s", got)
	}
	if !strings.Contains(got, "<li>又一项</li>") {
		t.Fatalf("同级第二项丢了：%s", got)
	}
}

// 代码块里的 `- ` 和 `|` 是代码，不是列表和表格。
func TestCodeFenceNotParsed(t *testing.T) {
	lines := []string{"```bash", "- 这行是命令", "| 这不是表格 |", "```"}
	got := mdToHTML(lines)
	if !strings.Contains(got, "<pre class=\"help-code\">") {
		t.Fatalf("代码块没出来：%s", got)
	}
	if strings.Contains(got, "<li>") || strings.Contains(got, "<table>") {
		t.Fatalf("代码块内容被当成了列表/表格：%s", got)
	}
	if !strings.Contains(got, "这行是命令") {
		t.Fatalf("代码内容丢了：%s", got)
	}
}

// 搜索：搜到的必须给能跳的锚点，片段不能是空的。
func TestHelpSearch(t *testing.T) {
	hits := helpSearch(loadHelpBook(), "备份")
	if len(hits) == 0 {
		t.Fatal("搜「备份」一条都没有")
	}
	for _, h := range hits {
		if h.Key == "" || h.Anchor == "" || h.ChapterQ == "" {
			t.Fatalf("命中项缺跳转信息：%+v", h)
		}
		if !strings.Contains(h.Snippet, "备份") && !strings.Contains(h.Title, "备份") {
			t.Fatalf("命中的是 %s，可是标题和片段里都没有关键词：%q", h.Title, h.Snippet)
		}
	}
}

// 「这一页怎么用」的跳转：数据库页必须指到 5.3，客户页指到 5.2.10，没章节的不给链接。
func TestHelpLink(t *testing.T) {
	if got := helpLink("databases"); got != "/help?ch=5#s5-3" {
		t.Errorf("数据库页跳转 = %q", got)
	}
	// 客户后台走的是另一套布局，顶栏没有这个按钮，所以不给它映射
	if got := helpLink("client_renewals"); got != "" {
		t.Errorf("客户页不该有跳转，却给了 %q", got)
	}
	if got := helpLink("zz_no_such_page"); got != "" {
		t.Errorf("没有章节的页面不该给链接，却给了 %q", got)
	}
	// 映射表里的每一页都得真能跳到，别写着 5.x 实际没这一节
	for page, key := range helpPageSection {
		if _, ok := loadHelpBook().byKey[key]; !ok {
			t.Errorf("页面 %s 指向的小节 %s 在说明书里不存在", page, key)
		}
		if helpLink(page) == "" {
			t.Errorf("页面 %s 有映射却拼不出链接", page)
		}
	}
}

// /api/help：不带参数给目录，带 topic 给原文，给错编号要有话说。
func TestAPIHelp(t *testing.T) {
	w := httptest.NewRecorder()
	apiHelp(w, httptest.NewRequest("GET", "/api/help", nil))
	var idx struct {
		Code int `json:"code"`
		Data struct {
			Chapters []map[string]any `json:"chapters"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &idx); err != nil {
		t.Fatalf("目录不是 JSON：%s", w.Body.String())
	}
	if len(idx.Data.Chapters) == 0 {
		t.Fatalf("目录是空的：%s", w.Body.String())
	}

	w = httptest.NewRecorder()
	apiHelp(w, httptest.NewRequest("GET", "/api/help?topic=5.3", nil))
	var one struct {
		Data struct {
			Title string `json:"title"`
			Text  string `json:"text"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil {
		t.Fatalf("单节不是 JSON：%s", w.Body.String())
	}
	if !strings.Contains(one.Data.Title, "数据库") || len(one.Data.Text) < 50 {
		t.Fatalf("5.3 拿回来的不对：%+v", one.Data)
	}

	w = httptest.NewRecorder()
	apiHelp(w, httptest.NewRequest("GET", "/api/help?topic=99.9", nil))
	if !strings.Contains(w.Body.String(), "没有") {
		t.Fatalf("不存在的编号应该给一句人话：%s", w.Body.String())
	}
}

// 帮助页真渲染一遍：骨架、正文、目录都要出来，不能是空白，也不能留 {{ 没替换。
func TestHelpPageRenders(t *testing.T) {
	book := loadHelpBook()
	view := &helpPageView{Chapters: book.Chapters, Current: book.Chapters[0]}
	for _, ch := range book.Chapters {
		if ch.Key == "5" {
			view.Current = ch
		}
	}
	w := httptest.NewRecorder()
	renderPage(w, "help", PageData{
		PanelName: "三亿控云", PanelVersion: "1", CurrentUsername: "admin", Avatar: "A",
		IsAdmin: true, RoleName: "管理员", Active: "help", Help: view,
	})
	body := w.Body.String()
	for _, want := range []string{"使用说明", "第 5 章 逐页操作手册", "5.3 数据库", "help-toc"} {
		if !strings.Contains(body, want) {
			t.Errorf("帮助页里少了 %q", want)
		}
	}
	if strings.Contains(body, "{{") {
		t.Error("帮助页里有没替换的模板标记")
	}

	// 搜索态
	w = httptest.NewRecorder()
	renderPage(w, "help", PageData{
		PanelName: "X", PanelVersion: "1", CurrentUsername: "u", Avatar: "U",
		IsAdmin: true, RoleName: "管理员", Active: "help",
		Help: &helpPageView{Chapters: book.Chapters, Query: "证书", Results: helpSearch(book, "证书")},
	})
	if !strings.Contains(w.Body.String(), "help-hit") {
		t.Error("搜索结果没渲染出来")
	}
}

// 每个功能页头顶都得有「这一页怎么用」，而且指到的锚点在帮助页里真存在。
func TestHelpButtonOnPages(t *testing.T) {
	for page := range helpPageSection {
		w := httptest.NewRecorder()
		renderPage(w, page, PageData{
			PanelName: "X", PanelVersion: "1", CurrentUsername: "u", Avatar: "U",
			IsAdmin: true, RoleName: "管理员", Active: page,
		})
		body := w.Body.String()
		if !strings.Contains(body, "这一页怎么用") {
			t.Errorf("页面 %s 上没有「这一页怎么用」", page)
		}
		link := helpLink(page)
		if !strings.Contains(body, link) {
			t.Errorf("页面 %s 上的链接不是 %s", page, link)
		}
		// 锚点那一段必须真的在那一章里
		parts := strings.SplitN(strings.TrimPrefix(link, "/help?ch="), "#", 2)
		var target *helpChapter
		for _, ch := range loadHelpBook().Chapters {
			if ch.Key == parts[0] {
				target = ch
			}
		}
		if target == nil {
			t.Fatalf("页面 %s 指的章 %s 不存在", page, parts[0])
		}
		found := false
		for _, s := range target.Sections {
			if s.ID == parts[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("页面 %s 指的锚点 %s 不在第 %s 章里", page, parts[1], parts[0])
		}
	}
}

// 整本渲染一遍：不许留裸 markdown 标记（漏了就是页面上出现一排 ``` 或 | ---）。
// 代码块和行内代码里的内容是原文，里面本来就有 ****1234、`|` 这种字面量，先剔掉再看。
func TestManualRendersClean(t *testing.T) {
	inCode := regexp.MustCompile(`(?s)<code>.*?</code>`)
	book := loadHelpBook()
	for _, ch := range book.Chapters {
		for _, s := range ch.Sections {
			h := inCode.ReplaceAllString(string(s.HTML), "")
			if strings.Contains(h, "```") {
				t.Errorf("小节 %s 里漏了代码块标记", s.Key)
			}
			if strings.Contains(h, "| ---") {
				t.Errorf("小节 %s 里漏了表格分隔行", s.Key)
			}
			if strings.Contains(h, "**") {
				t.Errorf("小节 %s 里漏了加粗标记", s.Key)
			}
		}
	}
}

// 客户那一章必须真的在：客户版说明书只有第 13 章，章没了页面就是空的。
func TestClientHelpChapter(t *testing.T) {
	ch := clientHelpChapter()
	if ch == nil {
		t.Fatal("说明书里找不到第 13 章（客户后台），客户版使用说明会是空的")
	}
	want := []string{"13.1", "13.2", "13.3", "13.4"}
	got := map[string]bool{}
	for _, s := range ch.Sections {
		got[s.Key] = true
		if strings.TrimSpace(s.Raw) == "" {
			t.Errorf("小节 %s 没正文", s.Key)
		}
		if s.ID == "" {
			t.Errorf("小节 %s 没锚点", s.Key)
		}
	}
	for _, k := range want {
		if !got[k] {
			t.Errorf("第 13 章少了 %s 这一节", k)
		}
	}
}

// 客户页上的「这一页怎么用」必须跳到客户版说明书，不能跳到管理端的 /help。
func TestClientHelpLink(t *testing.T) {
	cases := map[string]string{
		"client_sites":    "/client/help#s13-2",
		"client_renewals": "/client/help#s13-3",
		"client_help":     "",
	}
	for page, want := range cases {
		if got := clientHelpLink(page); got != want {
			t.Errorf("页面 %s 的按钮链接是 %q，应为 %q", page, got, want)
		}
	}
	// 锚点必须真在那一章里，点过去不能落空
	ch := clientHelpChapter()
	ids := map[string]bool{}
	for _, s := range ch.Sections {
		ids[s.ID] = true
	}
	for _, p := range clientPageSection {
		for _, s := range ch.Sections {
			if s.Key == p && !ids[s.ID] {
				t.Errorf("小节 %s 的锚点不在页面上", p)
			}
		}
	}
}

// 客户版说明书真渲染一遍：客户壳、目录、正文都得在，而且不能漏出管理端菜单。
func TestClientHelpPageRenders(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	ch := clientHelpChapter()
	w := httptest.NewRecorder()
	renderPage(w, "client_help", PageData{
		PanelName: "三亿控云", PanelVersion: "1", CurrentUsername: "zhang", Avatar: "Z",
		IsClient: true, RoleName: "客户", Active: "client_help",
		ClientHelp: &clientHelpView{Chapter: ch},
	})
	body := w.Body.String()
	for _, want := range []string{"客户中心", "使用说明", "chelp-toc", ch.Title, "13.1", "13.2", "13.4", "客户后台"} {
		if !strings.Contains(body, want) {
			t.Errorf("客户版说明书少了 %q", want)
		}
	}
	if strings.Contains(body, "{{") {
		t.Error("客户版说明书里有没替换的模板标记")
	}
	// 客户壳的侧边栏只有三行，管理区那些不能出现
	for _, bad := range []string{`href="/databases"`, `href="/firewall"`, `href="/docker"`} {
		if strings.Contains(body, bad) {
			t.Errorf("客户页面漏出了管理端菜单：%s", bad)
		}
	}
	// 每个小节都得有锚点，目录点了才跳得过去
	for _, s := range ch.Sections {
		if !strings.Contains(body, `id="`+s.ID+`"`) {
			t.Errorf("小节 %s 没渲染出锚点", s.Key)
		}
	}
}

// 客户那两个页面的按钮要真出现在 HTML 里，指向客户版说明书。
func TestClientHelpButtonOnPages(t *testing.T) {
	old := db
	db = &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	defer func() { db = old }()

	for page := range clientPageSection {
		w := httptest.NewRecorder()
		renderPage(w, page, PageData{
			PanelName: "X", PanelVersion: "1", CurrentUsername: "zhang", Avatar: "Z",
			IsClient: true, RoleName: "客户", Active: page,
		})
		body := w.Body.String()
		if !strings.Contains(body, "这一页怎么用") {
			t.Errorf("客户页 %s 上没有「这一页怎么用」", page)
		}
		if !strings.Contains(body, clientHelpLink(page)) {
			t.Errorf("客户页 %s 上的链接不是 %s", page, clientHelpLink(page))
		}
	}
}

// 章号也能取到内容：第 4 章界面地图没有 ### 小节，以前 topic=4 直接被判"没有这一节"，
// 等于把整章正文（菜单对照表）对 AI 藏了。现在按章号回整章。
func TestAPIHelpByChapterNumber(t *testing.T) {
	w := httptest.NewRecorder()
	apiHelp(w, httptest.NewRequest("GET", "/api/help?topic=4", nil))
	var ch struct {
		Code int `json:"code"`
		Data struct {
			Kind      string           `json:"kind"`
			Title     string           `json:"title"`
			IntroHTML string           `json:"intro_html"`
			Sections  []map[string]any `json:"sections"`
			Note      string           `json:"note"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ch); err != nil {
		t.Fatalf("章号不是 JSON：%s", w.Body.String())
	}
	if ch.Code != 0 || ch.Data.Kind != "chapter" {
		t.Fatalf("章号 4 应该回整章：%s", w.Body.String())
	}
	if !strings.Contains(ch.Data.Title, "界面地图") {
		t.Fatalf("章标题不对：%q", ch.Data.Title)
	}
	// 章首那段必须真的带正文（菜单对照表在里面），不能只回一个标题。
	if !strings.Contains(ch.Data.IntroHTML, "菜单名") || len(ch.Data.IntroHTML) < 300 {
		t.Fatalf("章首正文太短或没内容：%d 字", len(ch.Data.IntroHTML))
	}
	if ch.Data.Note == "" {
		t.Fatalf("整章返回要说明这是整章，不然 AI 会以为漏了小节")
	}

	// 真没有的编号仍然要说人话，不能因为加了章号回退就一律放行。
	w = httptest.NewRecorder()
	apiHelp(w, httptest.NewRequest("GET", "/api/help?topic=99", nil))
	if !strings.Contains(w.Body.String(), "没有") {
		t.Fatalf("不存在的章号应该给一句人话：%s", w.Body.String())
	}
}
