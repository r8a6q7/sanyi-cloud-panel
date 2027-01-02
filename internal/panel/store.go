// 数据访问层：纯标准库的 JSON 文件存储，离线可用，零第三方依赖。
// 数据表结构与 Python 版保持一致。
package panel

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ---------- 数据模型（与 Python 版表结构一致） ----------
type User struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Role      string `json:"role"`
	Status    int    `json:"status"`
	SessToken string `json:"sess_token,omitempty"` // 会话版本令牌：改密后更换使旧会话失效
	CreatedAt string `json:"created_at"`
	// AgreedAt 使用者点了"我看完了，同意"的时间。空 = 还没同意，登录后先押到同意页。
	AgreedAt string `json:"agreed_at,omitempty"`
	// 按人限量（0 = 不限）。老账号没有这三个字段，升级上来读出来就是 0，行为不变。
	QuotaSites     int   `json:"quota_sites,omitempty"`      // 最多几个站
	QuotaDiskMB    int64 `json:"quota_disk_mb,omitempty"`    // 网站空间合计上限（MB）
	QuotaTrafficGB int64 `json:"quota_traffic_gb,omitempty"` // 每月出流量上限（GB）
}

// SiteAdv 站点「进阶」三项：防盗链、下载限速、自定义响应头。
// 三项都空 = 生成的配置跟以前一模一样，一个字节都不多。字段一律用标量，
// 因为 Site 要能整条比较（apiSitesUpdate 靠 != 判断这半秒有没有人改过它），
// 塞进切片就会编译不过。
type SiteAdv struct {
	// AntiLeech=1：站上的图片、音视频只许本站页面引用，别人网站直接引用会被挡。
	// 没绑域名的站默认不给开——它靠 IP 打开，referer 是 IP，认不出来，会把自己也挡住。
	AntiLeech int `json:"anti_leech,omitempty"`
	// LeechAllow 额外允许引用的域名，逗号分隔（自己的另一个站、CDN 域名之类）。
	LeechAllow string `json:"leech_allow,omitempty"`
	// RateKB 下载限速，单位 KB/s，0 = 不限。只对图片以外的下载类文件生效，
	// 网页本身不受影响——限速是为了别让一个大文件把整台机器的带宽吃光。
	RateKB int `json:"rate_kb,omitempty"`
	// Headers 自定义响应头，一行一条，写法「名字: 值」（比如 X-Frame-Options: SAMEORIGIN）。
	Headers string `json:"headers,omitempty"`
	// AutoBackup 站点自动备份：1 开 / 0 关。
	//
	// 默认关，理由见 sitebackup.go 文件头：整站包很占盘，装机的人得知道这事才打开。
	// 打开之后到点自己备一份，只留最近 AutoBackupKeep 份，失败会在站点页留下原因。
	AutoBackup int `json:"auto_backup,omitempty"`
	// AutoBackupTiming 多久备一次，5 段 cron（分 时 日 月 周），默认每天 4:30。
	AutoBackupTiming string `json:"auto_backup_timing,omitempty"`
	// AutoBackupKeep 留几份，默认 3，最多 30 份（再多会把盘吃穿）。
	AutoBackupKeep int `json:"auto_backup_keep,omitempty"`
	// 下面这些是台账，面板自己写、页面读，用户改不了。
	AutoBackupLastRun  string `json:"auto_backup_last_run,omitempty"`
	AutoBackupLastOK   string `json:"auto_backup_last_ok,omitempty"`
	AutoBackupLastErr  string `json:"auto_backup_last_err,omitempty"`
	AutoBackupLastFile string `json:"auto_backup_last_file,omitempty"`
	AutoBackupLastSize int64  `json:"auto_backup_last_size,omitempty"`
	AutoBackupRuns     int    `json:"auto_backup_runs,omitempty"`
	AutoBackupFails    int    `json:"auto_backup_fails,omitempty"`

	// Rewrite 自定义伪静态规则，一行一条，只认 rewrite 和 return 两种写法。
	// 为什么不做"模板选择"：PHP 站的配置本来就是 try_files ... /index.php?$args，
	// WordPress、Laravel、现行 ThinkPHP 靠这一条内页就能开，再摆一排模板是点了
	// 看不出效果的按钮。真要改老链接、把 /a/123.html 指到 /a.php?id=123，用这个框。
	Rewrite string `json:"rewrite,omitempty"`
}

type Site struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Domain   string `json:"domain"`
	RootPath string `json:"root_path"`
	// DocRoot 网站真正的根。空表示就是 RootPath。
	// 只有 Laravel / ThinkPHP 这类框架站才会不一样——根在下面的 public，
	// 但文件管理、备份、删除都该以 RootPath 为准（.env 在上一层）。
	DocRoot    string `json:"doc_root,omitempty"`
	Port       int    `json:"port"`
	PHPEnabled int    `json:"php_enabled"`
	// PHPVersion 站点用哪个 PHP，例如 "8.3"。PHPEnabled=1 时必须有值，
	// 空值一律当配置错误处理，不再回退到「随便找一个」。
	PHPVersion string `json:"php_version"`
	// Isolated=1 表示这个站的 PHP 跑在自己的系统用户、自己的 php-fpm 池里
	// （open_basedir 只放行它自己的目录）。0 表示跟以前一样，用全机共享的那个池。
	// 只有建站时才会置 1，老站一律不动——改老站要改属主、换 socket、reload php-fpm，
	// 做错一步那台机器上所有 PHP 站一起白屏。
	Isolated int `json:"isolated,omitempty"`
	Status   int `json:"status"`
	// ForceHTTPS 只让 https 访问：80 上的请求 301 过去。
	// 没证书的站这个开关不生效——硬跳过去只会给用户一串安全警告。
	ForceHTTPS int `json:"force_https,omitempty"`
	// PreferWWW 让 www 当唯一主地址：访问不带 www 的那个自动 301 过去，
	// 内页路径一起带过去。0 表示两个地址各开各的（默认）。
	// 只有绑了域名、走 80、并且证书同时管这两个名字的站才允许开。
	PreferWWW int    `json:"prefer_www,omitempty"`
	Remark    string `json:"remark"`
	// OwnerID 站点归谁管。0 表示没分配，只有管理员能碰。
	// 站点管理员只能看见、只能操作 OwnerID 等于自己的站。
	OwnerID int `json:"owner_id"`
	// CustomerID 这个站是哪个客户的（买单的人）。0 = 没挂客户。
	// 和 OwnerID 不是一回事：OwnerID 是"哪个站点管理员干活"，CustomerID 是"这是谁的站"。
	CustomerID int `json:"customer_id,omitempty"`
	// ExpiresAt 到期日（YYYY-MM-DD）。只是续费记录的缓存，真源是 Renewals 最后一条。
	ExpiresAt string `json:"expires_at,omitempty"`
	// SuspendedBy 谁停的："" 正常 / "expired" 到期自动停 / "manual" 手动停。
	// 续费时只恢复 expired 的，手动停的不会被误开。
	SuspendedBy string `json:"suspended_by,omitempty"`
	CreatedAt   string `json:"created_at"`
	// 装过 WordPress 就记下后台账号。必须跟着台账一起落盘——只在内存里留着，
	// 面板一重启（升级、改配置、机器重启）账号密码就彻底找不回来了，
	// 用户只能去数据库里翻。列表接口那边会单独把这俩字段抹掉再返回，
	// 所以只读令牌和页面列表都看不到密码，要看得单独请求那一个站。
	WPAdmin string `json:"wp_admin,omitempty"`
	WPPass  string `json:"wp_password,omitempty"`
	// AccessURL 是给前端直接点开的访问地址，按请求现场算，不进台账。
	AccessURL string `json:"access_url,omitempty"`
	// DirMissing 台账里有这个站、磁盘上那个目录却不见了。
	// 也是现场算、不落盘：目录补回来之后这个标记得自己消失，
	// 落盘就成了"修好了还挂着红灯"。
	DirMissing bool `json:"dir_missing,omitempty"`
	// DomainCN 是 domain 的中文写法，专给页面看。台账里存的是 ASCII（xn--），
	// 因为 nginx、证书、比较都只认 ASCII；这里在返回前转一次，别让用户对着
	// 一串 xn--41t256b 发愣。不落盘，save 之前会清掉。
	DomainCN string `json:"domain_cn,omitempty"`
	// CertState / CertText 是网站列表里那一格"加密锁"：有没有锁、锁到哪天。
	// 现场按证书文件和台账算，不落盘——落盘就成了会过期的副本，
	// 证书续了、删了，列表上还写着旧的。
	CertState string `json:"cert_state,omitempty"`
	CertText  string `json:"cert_text,omitempty"`
	// Adv 进阶三项（防盗链、限速、响应头）。默认零值，老台账读出来就是"什么都没加"。
	Adv SiteAdv `json:"adv,omitempty"`
	// AdvText 给列表看的一句话摘要（"防盗链开着，大文件限速 1 MB/s"）。
	// 跟 CertText 一样现场算、不落盘：落盘就成了会过期的副本。
	AdvText string `json:"adv_text,omitempty"`
}

// App 是「应用托管」里的一条：一条反代规则（一期），二期会有常驻进程。
// Name 同时进文件名（app-<name>.conf）和 nginx 配置，字符集由 appNameRe 把关。
type App struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"` // proxy：反代到本机某个端口
	Domain string `json:"domain"`
	// Path 是挂载路径前缀，"/" 表示整个域名都给这个应用。
	Path      string `json:"path"`
	Target    string `json:"target"` // 127.0.0.1:端口
	Status    int    `json:"status"`
	CreatedAt string `json:"created_at"`

	// 下面三项只在 Run == "service" 时有意义（Run 为空按 manual 算，兼容老台账）。
	//   manual ：程序由用户自己起（nohup、screen、他自己的守护），面板只做反代。
	//   service：面板生成一个 systemd 单元，负责开机自启、崩了自动拉起、能看日志能停。
	// 分这两种是因为"我自己的程序我知道怎么起"和"你帮我管着别死"是两回事，
	// 不能替用户拍板。
	Run     string `json:"run,omitempty"`
	Command string `json:"command,omitempty"` // 启动命令，第一个词必须是绝对路径
	WorkDir string `json:"workdir,omitempty"` // 工作目录

	// Db 这个应用连的库（记库名，指到 db.Dbs 里那一条）。
	// 为什么不让人自己抄：小程序后端、点单这类程序一装就要一个库，
	// 以前得先去「数据库」页建库、复制账号密码、再手贴进程序配置文件——
	// 每部署一次抄一次，抄错一位程序就起不来，报错还只有"连不上"。
	// 面板知道这个库的账号密码，就顺手把参数写成一个文件放在程序目录里。
	Db string `json:"db,omitempty"`

	// 下面几个只在 Kind == "container" 时有意义：一个应用就是一个容器。
	// 反代那半截和原生程序完全一样（都是本机端口），所以 Target 照样记
	// 127.0.0.1:暴露端口，只是这个端口后面是 docker publish 出来的。
	//
	// 为什么不做 compose：多容器编排的变量（网络、依赖顺序、健康检查、
	// 滚动更新）多到不是"填几个框"能说清的，硬做出来只会生成一堆人要排错
	// 又看不懂的配置。一个应用一个容器，先把这个说清楚。
	Image   string   `json:"image,omitempty"`    // 镜像，nginx:alpine 这种
	CtrPort int      `json:"ctr_port,omitempty"` // 容器里程序听的端口
	Volumes []string `json:"volumes,omitempty"`  // 宿主机目录:容器目录
	Env     []string `json:"env,omitempty"`      // KEY=VALUE
	MemMB   int      `json:"mem_mb,omitempty"`   // 容器内存上限，0 表示不限
}

type Database struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	DbType    string `json:"db_type"`
	Charset   string `json:"charset"`
	Account   string `json:"account"`
	Password  string `json:"password"`
	Host      string `json:"host"`
	SiteName  string `json:"site_name"`
	Size      string `json:"size"`
	Remark    string `json:"remark"`
	CreatedAt string `json:"created_at"`
	// External 这个库在别的机器上（云数据库、另一台服务器）。
	// 面板只记住它、连得上、能给站点用；建库、删库、备份、改密码一概不管——
	// 那是人家的库，动了就是事故。
	External bool `json:"external,omitempty"`
	// Port 外部库的端口，空的按 3306；本机库不用它（走 socket）。
	Port int `json:"port,omitempty"`
}

type CronJob struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Timing    string `json:"timing"`
	Command   string `json:"command"`
	Status    int    `json:"status"`
	LastRun   string `json:"last_run"`
	Remark    string `json:"remark"`
	CreatedAt string `json:"created_at"`
}

type FirewallRule struct {
	ID        int    `json:"id"`
	Direction string `json:"direction"`
	Protocol  string `json:"protocol"`
	Port      string `json:"port"`
	Source    string `json:"source"`
	Action    string `json:"action"`
	Remark    string `json:"remark"`
	Status    int    `json:"status"`
	CreatedAt string `json:"created_at"`
	// 下发状态：0 只登记 / 1 已在系统防火墙上生效
	Applied   int    `json:"applied"`
	Backend   string `json:"backend,omitempty"`
	AppliedAt string `json:"applied_at,omitempty"`
	// 下发那一刻的开机标识。重启一次就换一个：拿它跟当前值比，
	// 就知道"当初用 iptables 写进去的规则是不是已经随重启没了"。
	BootID string `json:"boot_id,omitempty"`
	// 不是存下来的，是渲染前现算的：台账说已生效，系统里其实已经没了。
	Stale bool `json:"-"`
}

type SSLCert struct {
	ID     int    `json:"id"`
	Domain string `json:"domain"`
	// Domains 这张证书覆盖的所有名字（含 Domain 本身）。一张证书管
	// example.com + www.example.com 时，这里有两个；老记录没有这个字段，
	// 读的时候要按"只有 Domain 一个"处理，别当成空。
	Domains   []string `json:"domains,omitempty"`
	Issuer    string   `json:"issuer"`
	ValidFrom string   `json:"valid_from"`
	ValidTo   string   `json:"valid_to"`
	Status    string   `json:"status"`
	CertPath  string   `json:"cert_path"`
	KeyPath   string   `json:"key_path"`
	Remark    string   `json:"remark"`
	CreatedAt string   `json:"created_at"`
	// DomainCN 同站点那边：台账存 ASCII，页面上显示中文。不落盘。
	DomainCN string `json:"domain_cn,omitempty"`
	// CoverNote 台账记的名字跟证书文件里实际覆盖的名字对不上时，页面要说的话。不落盘。
	// 26 年 12 月那批"名单带 www、证书里没有 www"的老记录就是这个样子：
	// 页面上写着"这一张还管 www.xxx"，实际一打开浏览器就报证书不对。
	CoverNote string `json:"cover_note,omitempty"`
	// FileGone 台账上写着证书文件在哪，磁盘上却没有了（被人清过证书目录、换机器只搬了台账）。
	// 这时候页面上还显示"有效"，可站点其实起不来 HTTPS——nginx 找不到证书直接不起来。
	// 只算给页面用，不落盘。
	FileGone bool `json:"file_gone,omitempty"`
}

type LoginLog struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	IP        string `json:"ip"`
	Result    string `json:"result"`
	Msg       string `json:"msg"`
	CreatedAt string `json:"created_at"`
}

type OperationLog struct {
	ID        int    `json:"id"`
	Username  string `json:"username"`
	Action    string `json:"action"`
	Detail    string `json:"detail"`
	CreatedAt string `json:"created_at"`
}

// AuditEntry 是"这一次调用到底动了什么"的逐条账。
//
// 跟 OperationLog 的区别：那个记的是"人点了什么按钮"，一条一句中文；
// 这个记的是"哪串钥匙、从哪个 IP、调了哪个接口、花了多久、结果几号"，
// 专门用来回答出事之后最难答的那几个问题：是谁、几点、动了哪个站、成没成。
//
// 只记带令牌的调用（含 MCP）。人大按钮的操作已经在 OperationLog 里，
// 两套合起来看才是一条完整的链：人点了什么 → 哪个接口 → 动了哪个对象。
type AuditEntry struct {
	ID     int    `json:"id"`
	At     string `json:"at"`
	Source string `json:"source"` // api / mcp
	Actor  string `json:"actor"`  // api:令牌名，或"无效令牌"
	Token  string `json:"token,omitempty"`
	Tenant string `json:"tenant,omitempty"`
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	Status int    `json:"status,omitempty"` // HTTP 状态码
	CostMS int64  `json:"cost_ms,omitempty"`
	IP     string `json:"ip,omitempty"`
	Note   string `json:"note,omitempty"`
}

// ---------- 存储 ----------
// Customer 客户档案：谁买的站、怎么联系。
type Customer struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Phone   string `json:"phone"`
	Wechat  string `json:"wechat"`
	Company string `json:"company"`
	Note    string `json:"note"`
	// UserID 客户的登录账号（client 角色）。0 = 还没开登录账号。
	UserID    int    `json:"user_id,omitempty"`
	Status    int    `json:"status"`
	CreatedAt string `json:"created_at"`
	// Email 收信地址。到期提醒、停站通知发这里；空着就不发，页面会标"缺邮箱"。
	Email string `json:"email,omitempty"`
	// MailSent 已经发过的提醒：键是提醒种类（expiring7/expiring1/expired），值是发送日期。
	// 续费时整张清掉，下一个周期重新算，不用人工腾地方。
	MailSent map[string]string `json:"mail_sent,omitempty"`
}

// MailQueueItem 待发的信。续费通知这种"当场发生"的事先塞队列，
// 由发信循环取走再发——接口里不等邮件服务器，慢的、挂的都不拖累页面。
type MailQueueItem struct {
	ID         int    `json:"id"`
	Kind       string `json:"kind"`
	CustomerID int    `json:"customer_id,omitempty"`
	To         string `json:"to"`
	Subject    string `json:"subject"`
	Body       string `json:"body"`
	// Tries 试了几次。连试 3 次还不成就放弃，记一笔到 MailLog，别在队列里烂着。
	Tries     int    `json:"tries"`
	CreatedAt string `json:"created_at"`
}

// MailLog 发信台账：最近 50 条，用来回答"客户说没收到"。
type MailLog struct {
	At      string `json:"at"`
	To      string `json:"to"`
	Subject string `json:"subject"`
	OK      bool   `json:"ok"`
	Err     string `json:"err,omitempty"`
}

// maxMailLogs 发信台账保留条数。只留最近这些，免得台账越写越大。
const maxMailLogs = 50

// Announcement 一条公告。给客户看的通知，带生效时间窗，到点自动出现、到点自动消失。
// StartsAt / EndsAt 都是 YYYY-MM-DD，留空表示"立刻生效"/"一直有效"。
type Announcement struct {
	ID        int    `json:"id"`
	Content   string `json:"content"`
	StartsAt  string `json:"starts_at,omitempty"`
	EndsAt    string `json:"ends_at,omitempty"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
}

// Renewal 一笔续费/收款记录。站点到期日以这里最后一条为准。
type Renewal struct {
	ID     int     `json:"id"`
	SiteID int     `json:"site_id"`
	Amount float64 `json:"amount"`
	// PayMethod 怎么收的：offline 线下记账（现在只有这个）。
	// 支付通道预留：以后接微信/支付宝，这里写 wechat/alipay，老数据不冲突。
	PayMethod string `json:"pay_method"`
	// PayStatus 支付状态：paid 已收（线下确认）/ pending 待支付（留给在线支付）。
	PayStatus  string `json:"pay_status"`
	PeriodFrom string `json:"period_from"`
	PeriodTo   string `json:"period_to"`
	Note       string `json:"note"`
	CreatedAt  string `json:"created_at"`
}

type Store struct {
	mu     sync.Mutex
	Users  []User         `json:"users"`
	Sites  []Site         `json:"sites"`
	Dbs    []Database     `json:"databases"`
	Crons  []CronJob      `json:"cron_jobs"`
	Rules  []FirewallRule `json:"firewall_rules"`
	Certs  []SSLCert      `json:"ssl_certs"`
	Logins []LoginLog     `json:"login_logs"`
	Ops    []OperationLog `json:"operation_logs"`
	// Audits 是带令牌调用的逐条账（上限 3000 条，环形覆盖）。
	Audits []AuditEntry `json:"audits,omitempty"`
	Trash  []TrashItem  `json:"trash_items"`
	// DbTrash 是「删掉的库」：删库前导出的备份台账。跟站点回收站是两回事——
	// 那个存的是文件目录，这个存的是数据库导出文件。
	DbTrash []DbTrashItem `json:"db_trash_items,omitempty"`
	Backups []BackupItem  `json:"backup_items"`
	// DBBackupPlans 是「哪个库、多久备一次、留几份」。一个库最多一条。
	DBBackupPlans []DBBackupPlan `json:"db_backup_plans,omitempty"`
	Diags         []DiagItem     `json:"diagnostic_items"`
	Tokens        []APIToken     `json:"api_tokens,omitempty"`
	// AIDeploy 是每个站的 AI 部署开关和模式。默认没有记录 = 关闭 + 只检查。
	AIDeploy []AIDeploySetting `json:"ai_deploy,omitempty"`
	// Apps 应用托管：反代规则由面板生成、发布、启动自检补建。
	Apps      []App          `json:"apps,omitempty"`
	Customers []Customer     `json:"customers,omitempty"`
	Renewals  []Renewal      `json:"renewals,omitempty"`
	Notices   []Announcement `json:"notices,omitempty"`
	// MailQueue 待发的信；MailLogs 发过的信（只留最近 50 条）。
	MailQueue []MailQueueItem   `json:"mail_queue,omitempty"`
	MailLogs  []MailLog         `json:"mail_logs,omitempty"`
	Settings  map[string]string `json:"settings"`
	Seq       map[string]int    `json:"seq"`
}

func now() string { return time.Now().Format("2006-01-02 15:04:05") }

var db *Store

// storeMu 是面板全局数据读写锁（由 server.go 的 storeGuard 中间件统一持有）。
// 读请求并发、写请求串行，避免并发读写内存切片与 JSON 落盘造成崩溃/脏数据。
var storeMu sync.RWMutex

func loadStore() *Store {
	s := &Store{Settings: map[string]string{}, Seq: map[string]int{}}
	data, err := os.ReadFile(DBPath) // #nosec G304 -- DBPath 在启动时由数据目录拼出，不含外部输入
	if err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, s)
	}
	if s.Settings == nil {
		s.Settings = map[string]string{}
	}
	if s.Seq == nil {
		s.Seq = map[string]int{}
	}
	if s.Trash == nil {
		s.Trash = []TrashItem{}
	}
	if s.Backups == nil {
		s.Backups = []BackupItem{}
	}
	if s.Diags == nil {
		s.Diags = []DiagItem{}
	}
	// 默认管理员与面板设置（首次启动）
	if len(s.Users) == 0 {
		// 不再用全网都知道的固定密码：首次启动随机生成一个，
		// 落到数据目录里（0600），安装脚本会打印出来。改过密码后这文件就没用了。
		initPw := randomPassword(16)
		s.Users = append(s.Users, User{
			ID: 1, Username: DefaultAdminUser,
			Password: hashPassword(initPw),
			Role:     "admin", Status: 1, SessToken: randomToken(), CreatedAt: now(),
		})
		s.Seq["users"] = 1
		s.Settings["default_password_in_use"] = "1"
		pwFile := filepath.Join(DataDir, "initial_password.txt")
		_ = os.WriteFile(pwFile, []byte("账号："+DefaultAdminUser+"\n密码："+initPw+
			"\n\n首次登录必须先改掉这个密码，改完这个文件就没用了。\n"), 0o600)
		log.Printf("【首次启动】已生成随机管理员密码，查看：cat %s", pwFile)
	}
	// 迁移：证书台账里的域名只许存 ASCII（中文域名存 xn-- 形态）。
	// 老版本打开一次证书页会把中文显示值写回台账，中文域名一进台账就全乱：
	// nginx 配置里的 server_name 对不上证书、按证书改台账对不上、列表上还显示得很正常。
	s.normalizeCertDomains()
	// 迁移：为旧数据中缺少会话令牌的用户补齐
	for i := range s.Users {
		if s.Users[i].SessToken == "" {
			s.Users[i].SessToken = randomToken()
		}
	}
	for k, v := range map[string]string{
		"panel_name":    PanelName,
		"panel_version": PanelVersion,
		"site_count":    "0",
		"db_count":      "0",
		// 标记是否仍在用出厂默认密码，用于前端红条警示
		"default_password_in_use": "1",
	} {
		if _, ok := s.Settings[k]; !ok {
			s.Settings[k] = v
		}
	}
	// 版本号跟着二进制走。台账里存的是首次安装时的号，
	// 换了新版本二进制后不刷新，设置页就会一直显示旧版本（用户以为升级没生效）。
	if s.Settings["panel_version"] != PanelVersion {
		s.Settings["panel_version"] = PanelVersion
	}
	s.save()
	return s
}

// normalizeCertDomains 把证书台账里的域名统一成 ASCII 形态。
// 只动"能转"的：转不了的（乱填的、带空格的）原样留着，交给页面去提示，
// 私下丢字段比留着更容易让人查不出问题。
func (s *Store) normalizeCertDomains() {
	for i := range s.Certs {
		if a, err := domainToASCII(s.Certs[i].Domain); err == nil && a != "" {
			s.Certs[i].Domain = a
		}
		if len(s.Certs[i].Domains) == 0 {
			continue
		}
		out := make([]string, 0, len(s.Certs[i].Domains))
		seen := map[string]bool{}
		for _, d := range s.Certs[i].Domains {
			a, err := domainToASCII(d)
			if err != nil || a == "" || seen[a] {
				continue
			}
			seen[a] = true
			out = append(out, a)
		}
		if len(out) > 0 {
			s.Certs[i].Domains = out
		}
	}
}

// save 原子落盘：先写临时文件再 rename，避免进程被杀时把 store.json 写坏；
// 权限 0600，避免同机其他用户读取密码哈希。调用方需持有全局读/写锁。
// 落盘失败一律记进 lastSaveErr：只打日志的话，用户看到的是"操作成功"，
// 重启之后改动凭空消失，最难查。
// storeFile 是落盘时的视图：把设置表换成刚抄的快照，其余字段照原样走。
// 不直接复制 Store 结构体——里面有 sync.Mutex，复制会被 vet 判成"连锁一起搬"。
type storeFile struct {
	*Store
	Settings map[string]string `json:"settings"`
}

func (s *Store) save() {
	// DomainCN 是给页面看的临时字段，存进台账就变成一份会过期的副本：
	// 域名改了、它没跟着改，下次启动读回来还是老的。
	for i := range s.Sites {
		s.Sites[i].DomainCN = ""
		s.Sites[i].AccessURL = ""
		s.Sites[i].CertState = ""
		s.Sites[i].CertText = ""
		s.Sites[i].AdvText = ""
	}
	for i := range s.Certs {
		s.Certs[i].DomainCN = ""
	}
	// 设置表是单独一把锁护着的，落盘时先抄一份快照再序列化：
	// 一直攥着 settingsMu 去 MarshalIndent，等于把保存设置整段卡住。
	data, err := json.MarshalIndent(&storeFile{Store: s, Settings: s.settingsCopy()}, "", "  ")
	if err != nil {
		noteSaveFail("数据整理失败，这次改动没存进去：" + err.Error())
		return
	}
	tmp := DBPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		noteSaveFail("写不进数据文件（多半是磁盘满了或权限不对）：" + err.Error())
		return
	}
	if err := os.Rename(tmp, DBPath); err != nil {
		_ = os.Remove(tmp)
		noteSaveFail("替换数据文件失败：" + err.Error())
		return
	}
	_ = os.Chmod(DBPath, 0o600)
	clearSaveFail()
}

// 最近一次落盘失败的原因。用独立的小锁，不跟 storeMu / db.mu 混，
// 避免在持锁路径里再加一层可能反序的锁。
var (
	saveFailMu  sync.Mutex
	lastSaveErr string
	lastSaveAt  string
)

func noteSaveFail(reason string) {
	saveFailMu.Lock()
	lastSaveErr = reason
	lastSaveAt = now()
	saveFailMu.Unlock()
	log.Printf("[数据] %s", reason) // #nosec G706 -- reason 是面板自己写的错误说明
}

func clearSaveFail() {
	saveFailMu.Lock()
	if lastSaveErr != "" {
		lastSaveErr = ""
		lastSaveAt = ""
	}
	saveFailMu.Unlock()
}

// saveFailState 给页面用：有错就把原因和时间一起交出去。
func saveFailState() (string, string) {
	saveFailMu.Lock()
	defer saveFailMu.Unlock()
	return lastSaveErr, lastSaveAt
}

func (s *Store) next(table string) int {
	s.Seq[table]++
	s.save()
	return s.Seq[table]
}

// maxID 取一组记录里最大的编号，空集返回 0。
func maxID[T any](items []T, get func(T) int) int {
	m := 0
	for _, it := range items {
		if v := get(it); v > m {
			m = v
		}
	}
	return m
}

// resyncSeq 把各表序号校正到「不小于现有最大编号」。
// 恢复备份时台账整份换成备份那一刻的，序号也跟着退回去了，
// 而磁盘上的东西（回收站条目、站点目录）还是新的。
// 不校正的话，恢复后新建的东西会拿到已经用过的编号，
// 轻则顶掉老记录，重则撞上回收站里同号的目录直接失败。
func (s *Store) resyncSeq() {
	if s.Seq == nil {
		s.Seq = map[string]int{}
	}
	set := func(table string, max int) {
		if max > s.Seq[table] {
			s.Seq[table] = max
		}
	}
	set("users", maxID(s.Users, func(x User) int { return x.ID }))
	set("sites", maxID(s.Sites, func(x Site) int { return x.ID }))
	set("databases", maxID(s.Dbs, func(x Database) int { return x.ID }))
	set("cron_jobs", maxID(s.Crons, func(x CronJob) int { return x.ID }))
	set("db_backup_plans", maxID(s.DBBackupPlans, func(x DBBackupPlan) int { return x.ID }))
	set("firewall_rules", maxID(s.Rules, func(x FirewallRule) int { return x.ID }))
	set("ssl_certs", maxID(s.Certs, func(x SSLCert) int { return x.ID }))
	set("login_logs", maxID(s.Logins, func(x LoginLog) int { return x.ID }))
	set("operation_logs", maxID(s.Ops, func(x OperationLog) int { return x.ID }))
	set("trash", maxID(s.Trash, func(x TrashItem) int { return x.ID }))
	set("backups", maxID(s.Backups, func(x BackupItem) int { return x.ID }))
	set("diagnostic", maxID(s.Diags, func(x DiagItem) int { return x.ID }))
	set("api_tokens", maxID(s.Tokens, func(x APIToken) int { return x.ID }))
}

// ---------- 查询与写日志 ----------
func (s *Store) findUser(username string) *User {
	for i := range s.Users {
		if s.Users[i].Username == username {
			return &s.Users[i]
		}
	}
	return nil
}

func (s *Store) userByID(id int) *User {
	for i := range s.Users {
		if s.Users[i].ID == id {
			return &s.Users[i]
		}
	}
	return nil
}

// settingsMu 只护 Settings 这一张表，是一把"叶子锁"：拿到它的人绝不在这期间去等 storeMu。
//
// 为什么要单独一把锁：保存设置是在全局写锁里改 map，而登录（锁外跑 bcrypt）、
// 发信、异地镜像、巡检、流量统计这些后台活儿读设置时根本不在全局锁里。
// 两边同时落到同一个 map 上，Go 抛的是 concurrent map read and map write，
// 直接 abort 整个进程，recover 兜不住 —— 用户看到的是"面板突然没了"。
// 所以设置表统一走下面三个入口，别再由谁直接摸 db.Settings。
var settingsMu sync.RWMutex

// settingGet 读一个设置项。任何地方都能调，包括已经拿着 storeMu 的时候。
// db 还没挂上（启动加载中途）就当没有，别在这儿空指针崩启动。
func settingGet(key string) string {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	if db == nil {
		return ""
	}
	return db.Settings[key]
}

// settingSet 只改内存，不落盘；要落盘的地方自己随后调 db.save()。
func settingSet(key, val string) {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	if db == nil {
		return // 启动加载阶段还没挂表，写了也无处安放
	}
	if db.Settings == nil {
		db.Settings = map[string]string{}
	}
	db.Settings[key] = val
}

// settingUpdate 一次改好几项（免得七次加解锁拼出半套配置）。
func settingUpdate(fn func(m map[string]string)) {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	if db == nil {
		return
	}
	if db.Settings == nil {
		db.Settings = map[string]string{}
	}
	fn(db.Settings)
}

// settingSnapshot 抄一份设置表出来（拼配置时用，避免一件一件拿锁拼出前后不一致的一套）。
func settingSnapshot() map[string]string {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	out := map[string]string{}
	if db == nil {
		return out
	}
	for k, v := range db.Settings {
		out[k] = v
	}
	return out
}

// settingsCopy 抄某个台账自己的设置表。落盘必须用它，而不是全局 settingSnapshot：
// 启动时 loadStore 会在"还没挂到全局 db 上"就先存一次（版本号迁移、首次密码标记），
// 那时候全局 db 还是空的，用全局快照就是空指针崩在启动第一步。
func (s *Store) settingsCopy() map[string]string {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	out := make(map[string]string, len(s.Settings))
	for k, v := range s.Settings {
		out[k] = v
	}
	return out
}

func (s *Store) getSetting(key string) string {
	return settingGet(key)
}

func (s *Store) setSetting(key, val string) {
	settingSet(key, val)
	s.save()
}

// 日志保留上限：面板长期运行日志会无限增长，超出后只保留最近 N 条。
const maxLogRows = 5000

func (s *Store) logLogin(username, ip, result, msg string) {
	s.mu.Lock()
	if len(s.Logins) >= maxLogRows {
		s.Logins = append([]LoginLog(nil), s.Logins[len(s.Logins)-maxLogRows+1:]...)
	}
	s.Logins = append(s.Logins, LoginLog{
		ID: s.next("login_logs"), Username: username, IP: ip,
		Result: result, Msg: msg, CreatedAt: now(),
	})
	s.mu.Unlock()
}

func (s *Store) logOp(username, action, detail string) {
	s.mu.Lock()
	if len(s.Ops) >= maxLogRows {
		s.Ops = append([]OperationLog(nil), s.Ops[len(s.Ops)-maxLogRows+1:]...)
	}
	s.Ops = append(s.Ops, OperationLog{
		ID: s.next("operation_logs"), Username: username,
		Action: action, Detail: detail, CreatedAt: now(),
	})
	s.mu.Unlock()
}

// maxAuditRows 是审计账的上限。逐条记就不能无限涨——一台被扫描器盯上的
// 机器一天就能打出几十万条 401，台账撑爆整个 store.json，面板连启动都慢。
// 3000 条按"出事往前翻几天"的量够用。
const maxAuditRows = 3000

// logAudit 追加一条审计。调用方必须已经持有 storeMu（读或写都行），
// 这里只碰内存；落盘跟着本次请求的 db.save() 一起走。
// 纯读请求不会触发 save，所以那部分审计重启会丢——刻意这么定：
// 为了记一条读请求就去抢写锁落盘，等于用整个面板的响应速度换日志。
func (s *Store) logAudit(e AuditEntry) {
	s.mu.Lock()
	if len(s.Audits) >= maxAuditRows {
		s.Audits = append([]AuditEntry(nil), s.Audits[len(s.Audits)-maxAuditRows+1:]...)
	}
	e.ID = s.next("audits")
	if e.At == "" {
		e.At = now()
	}
	s.Audits = append(s.Audits, e)
	s.mu.Unlock()
}

// redactDatabases 返回一份不含密码的副本，专门给「往外发」的场合用：
// 列表接口、MCP、页面模板、任何要序列化成 JSON 交出去的地方。
//
// 为什么必须有这一道：Database 的 Password 是带 json 标签的正文字段，
// 直接把 db.Dbs 交给 JSON 就会把每个库的明文密码原样吐出去——只读钥匙
// 一亮出来，等于把整台机器的库都交出去了。页面从来不显示密码（改密码是
// 另外的接口），所以抹掉不影响任何现有界面。
//
// 服务端自己干活（建站、装 WordPress、dump、备份）都直接用 db.Dbs，不经过这里。
func redactDatabases(in []Database) []Database {
	out := make([]Database, len(in))
	copy(out, in)
	for i := range out {
		out[i].Password = ""
	}
	return out
}
