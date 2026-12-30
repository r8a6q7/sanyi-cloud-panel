package main

// 没绑到任何站点的域名（别人随手指过来的、停用站的域名、直接拿 IP 访问），
// nginx 会交给"第一个 server 块"——那可能是某个客户的站。
// 结果就是串站：A 的域名打开看到 B 的网站。这里放一个兜底 server 挡住。
//
// 但小白用户常常没有域名，只拿得到服务器 IP。这种站必须能直接用 IP 打开，
// 所以当台账里存在"无域名 + 80 端口"的站时，那个站自己占用 80 的 default_server，
// 兜底页主动让位（不带 default_server），否则两个 default_server 会让 nginx -t 直接失败。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const defaultConfName = "default"

// unboundSite80Name 台账里第一个「无域名、用 80 端口、启用中」的站名。
// 它负责接管 80 的默认请求，让拿 IP 访问的小白能看到自己的站。
func unboundSite80Name() string {
	if db == nil {
		return ""
	}
	for _, s := range db.Sites {
		if s.Status != 1 || strings.TrimSpace(s.Domain) != "" {
			continue
		}
		p := s.Port
		if p == 0 {
			p = 80
		}
		if p == 80 {
			return s.Name
		}
	}
	return ""
}

// renderDefaultConf withDefault 为 true 时占 80 默认位；为 false 时让位给无域名站。
func renderDefaultConf(withDefault bool) string {
	listen := "    listen 80 default_server;\n"
	if !withDefault {
		listen = "    listen 80;\n"
	}
	return "# " + brandName() + " · 未绑定域名的兜底（自动生成，别手改）\n" +
		"server {\n" +
		listen +
		"    server_name sanyi-unbound.invalid;\n" +
		"    charset utf-8;\n" +
		"    location /.well-known/acme-challenge/ {\n" +
		"        root " + filepath.Join(DataDir, "acme-webroot") + ";\n" +
		"    }\n" +
		"    location / {\n" +
		`        return 404 "` + brandName() + `：这台机器上的网站要用自己的域名访问。` +
		`如果你是这个站的主人，先看看域名解析有没有指到这台机器。` +
		`没有域名？去面板「网站」里把那个站的端口设成 80，就能直接用 IP 打开。\n";` + "\n" +
		"    }\n" +
		"}\n"
}

// otherDefaultServerExists 别人已经声明过 default_server 就不插手，
// 两份 default_server 会让 nginx -t 直接失败，整台机器的站一起挂。
func otherDefaultServerExists() bool {
	return defaultSlotHolder() != ""
}

// defaultSlotHolder 80 的默认位现在归哪份配置管，返回文件路径；空表示没人占。
//
// 面板自己的兜底页（sanyi-default.conf）不算：它随站点需要主动让位，
// 不该因为这个就说"位子被占了"。其余一律算，包括：
// 系统 nginx.conf 里那段默认页、另装的一个面板写的配置、手工加的文件。
func defaultSlotHolder() string {
	if b, err := os.ReadFile(systemNginxMainConf); err == nil && // #nosec G304 -- 固定路径的系统主配置
		strings.Contains(string(b), "default_server") {
		return systemNginxMainConf
	}
	files, _ := filepath.Glob(filepath.Join(systemNginxConfDir, "*.conf"))
	for _, f := range files {
		if filepath.Base(f) == systemNginxPrefix+defaultConfName+".conf" {
			continue
		}
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "default_server") { // #nosec G304 -- f 来自 /etc/nginx/conf.d 下 Glob 出来的既有文件
			return f
		}
	}
	return ""
}

// foreignDefaultSlotHolder 跟 defaultSlotHolder 一样，但连"面板自己发布的站点配置"也跳过。
//
// 只给"要不要对用户说位子被占了"用：改站时这个站自己那份配置里本来就写着 default_server，
// 拿 defaultSlotHolder 去查会查到自己头上，凭空报一句"被 /etc/nginx/conf.d/站名.conf 占了"。
// 判"兜底该不该让位"不能用它——那种场合保守一点，宁可让位，否则两份 default_server 一撞，
// nginx -t 不过，整台机器的站一起发不出去。
func foreignDefaultSlotHolder() string {
	if b, err := os.ReadFile(systemNginxMainConf); err == nil && // #nosec G304 -- 固定路径的系统主配置
		strings.Contains(string(b), "default_server") {
		return systemNginxMainConf
	}
	files, _ := filepath.Glob(filepath.Join(systemNginxConfDir, "*.conf"))
	for _, f := range files {
		base := filepath.Base(f)
		if base == systemNginxPrefix+defaultConfName+".conf" {
			continue
		}
		if _, err := os.Stat(filepath.Join(nginxConfDir(), base)); err == nil {
			continue // 面板自己发的站点配置，本地目录里有同名的一份
		}
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "default_server") { // #nosec G304 -- 固定目录下 Glob 出来的既有文件
			return f
		}
	}
	return ""
}

// confOwnerSite 从面板生成的站点配置里读出它属于哪个站（取文件头那行注释）。
// 读不出来、或者不是面板生成的就返回空。
func confOwnerSite(path string) string {
	b, err := os.ReadFile(path) // #nosec G304 -- path 来自 /etc/nginx/conf.d 下 Glob 的结果
	if err != nil {
		return ""
	}
	const mark = "# 三亿控云生成 - 站点 "
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, mark) {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(line, mark))
		// 老格式后面可能还带「（www 挪到 …）」这种括注，只要名字部分
		if i := strings.IndexAny(name, "（("); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		return name
	}
	return ""
}

// defaultSlotConflict 没域名、端口 80 的站要占 80 的默认位，但位子已经被别的配置占了。
// 返回一句能直接给用户看的话（含占位文件），空表示没冲突。
//
// 为什么非要提前拦：两份 default_server 一撞，nginx -t 当场不过，整个发布撤回，
// 用户看到的只是"nginx 配置校验没通过"，既不知道是谁占着、也不知道下一步怎么办。
// 这台测试机上就是这么被挡住的——老面板的 sanyi-real1.conf 一直占着 80 的默认位。
func defaultSlotConflict(domain string, port int, name string) string {
	if DemoMode {
		return ""
	}
	if strings.TrimSpace(domain) != "" || port != 80 {
		return ""
	}
	// 台账里已经有别的无域名 80 站在用默认位：那个站该用独立端口，不是这里的事
	if !shouldBeDefault80(name) {
		return ""
	}
	holder := foreignDefaultSlotHolder()
	if holder == "" {
		return ""
	}
	// 占位那份如果是某个面板给站点生成的，把站点名说出来：用户看一眼就知道
	// 是哪个站在用这份配置，不至于手一抖把它删了、连带把那个站弄没。
	// 这时候不能再补「不是面板管的」——两句摆一起自相矛盾，读的人只会更糊涂。
	who := "（不是面板管的：另装的面板、系统自带的默认页、以前手工写的配置都算）。"
	if name := confOwnerSite(holder); name != "" {
		who = "——这份是面板给站点「" + name + "」生成的，那个站还在用着它，不归当前这个面板管。"
	}
	return "这台机器的 80 默认位已经被 " + holder + " 占了" + who +
		"你这个站没有域名、又要用 IP 直接打开，就得占同一个位置，两份撞在一起 nginx 会拒绝，整台机器的站一起发不出去。" +
		"三条路挑一条：①给这个站填个域名，用域名打开；②端口改成 8080 这类，用 IP 加端口打开（云服务器的安全组要放行那个端口）；" +
		"③确认那份配置不再用了，把它删掉或者注释掉，再回来建。"
}

// writeDefaultConf 把兜底配置写本地并发布，返回是否真有变化。
func writeDefaultConf(withDefault bool) (bool, error) {
	want := renderDefaultConf(withDefault)
	local := filepath.Join(nginxConfDir(), defaultConfName+".conf")
	if cur, err := os.ReadFile(local); err == nil && string(cur) == want { // #nosec G304 -- local 由常量 defaultConfName 拼出，不含任何外部输入
		// 面板目录里那份对了还不够：系统里真正生效的是 /etc/nginx 下那份。
		// 早先只 os.Stat 一下"文件在不在"就当成了"已经发过"，于是出现过
		// 本地是让位版、系统还是占位版，接着给无域名站补 default_server 时
		// 撞出"duplicate default server"，自愈当场失败。这里要比内容。
		if sys, err2 := os.ReadFile(systemNginxConf(defaultConfName)); err2 == nil && string(sys) == want { // #nosec G304 -- 固定目录下的固定文件名
			return false, nil
		}
	}
	if err := os.MkdirAll(nginxConfDir(), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(local, []byte(want), 0o644); err != nil {
		return false, err
	}
	if err := publishNginx(defaultConfName, local); err != nil {
		return false, fmt.Errorf("%v", err)
	}
	return true, nil
}

// ensureDefaultServer 兜底配置不在就装上；有没有域名站要占 80 时自动让位。
func ensureDefaultServer() (bool, error) {
	if DemoMode {
		return false, nil
	}
	// 早先的写法会生成 sanyi-sanyi-default.conf。先清掉：留着它，
	// 既会让"别人已经有 default_server"的检查误判，又会和新文件撞成
	// 两个 default_server，nginx -t 直接失败，全机的站一起挂。
	_ = os.Remove(systemNginxConf("sanyi-default"))
	// 有无域名站要接 80 的默认位：兜底必须让位，不能抢。
	if name := unboundSite80Name(); name != "" {
		// 让位之前先确认那个站自己真占着默认位。从旧面板接管来的、老版本面板
		// 生成的配置里常常没有 default_server（server_name 还写着站点名），
		// 这时兜底一让位，nginx 就把 80 的默认请求交给排在最前面的 server 块
		// ——通常正是兜底页本身。结果用户拿 IP 打开自己的站，看到的是
		// "这台机器上的网站要用自己的域名访问"，整站像坏了。踩过。
		if err := ensureSiteHolds80Default(name); err != nil {
			// 补不上就自己继续占着默认位：IP 打开是兜底页，但不会串到别人的站
			return writeDefaultConf(true)
		}
		return writeDefaultConf(false)
	}
	if otherDefaultServerExists() {
		return false, nil
	}
	return writeDefaultConf(true)
}

// confHasDefaultServer 这份配置里有没有占 80 的默认位。
func confHasDefaultServer(text string) bool {
	return strings.Contains(text, "default_server")
}

// ensureSiteHolds80Default 无域名 80 站必须自己占着 80 的默认位，
// 没占就按台账重发一次它的配置。
func ensureSiteHolds80Default(name string) error {
	if b, err := os.ReadFile(systemNginxConf(name)); err == nil && confHasDefaultServer(string(b)) { // #nosec G304 -- name 来自台账里的站点名，拼的是固定目录下的固定文件名
		return nil
	}
	if db == nil {
		return fmt.Errorf("台账还没读进来")
	}
	var site Site
	found := false
	for i := range db.Sites {
		if db.Sites[i].Name == name && db.Sites[i].Status == 1 {
			site = db.Sites[i]
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("台账里找不到启用中的站点 %s", name)
	}
	// 先让兜底退出默认位：两份 default_server 同时在，nginx -t 当场失败，
	// 重发永远发不成功。
	if _, err := writeDefaultConf(false); err != nil {
		return err
	}
	return republishSiteConf(site)
}

// yieldDefaultServer 建站前先把兜底改成让位版：新站还没进台账，
// ensureDefaultServer 判断不出来，必须显式调用，避免两个 default_server 撞车。
func yieldDefaultServer() error {
	if DemoMode {
		return nil
	}
	_, err := writeDefaultConf(false)
	return err
}

// removeDefaultServer 关掉兜底（目前只在测试/切换时用得到）。
func removeDefaultServer() {
	_ = os.Remove(filepath.Join(nginxConfDir(), defaultConfName+".conf"))
	_ = unpublishNginx(defaultConfName)
}
