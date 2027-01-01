package panel

import (
	"strings"
	"testing"
)

// 改配置这件事只有两个纯函数能测（写盘、重启得有真机），但恰恰是这两个最容易出错：
// 一个是"改哪、怎么改"，一个是"读回来对不对"。都钉死。
func TestDBCapRenderReplaceInPlace(t *testing.T) {
	raw := `[client]
socket = /var/lib/mysql/mysql.sock

[mysqld]
datadir = /var/lib/mysql
innodb_buffer_pool_size = 128M
max_connections = 151
bind-address = 127.0.0.1

[mysqldump]
quick
`
	got := dbCapRender(raw, 410, 40)

	if !strings.Contains(got, "innodb_buffer_pool_size = 410M") {
		t.Fatalf("buffer pool 没换成 410M：\n%s", got)
	}
	if !strings.Contains(got, "max_connections = 40") {
		t.Fatalf("连接数没换成 40：\n%s", got)
	}
	// 别人的东西一行都不许动
	for _, keep := range []string{"datadir = /var/lib/mysql", "bind-address = 127.0.0.1", "socket = /var/lib/mysql/mysql.sock", "[mysqldump]", "quick"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("原有配置被改丢了：%q\n%s", keep, got)
		}
	}
	// 旧值不许残留（否则两条同名键，读的人以为没生效）
	if strings.Contains(got, "128M") || strings.Contains(got, "151") {
		t.Fatalf("旧值还在：\n%s", got)
	}
}

func TestDBCapRenderAppendIntoSection(t *testing.T) {
	// 段里两个键都没有：必须加到 [mysqld] 段尾、下一个段头之前，不能跑到别的段里
	raw := `[mysqld]
datadir = /var/lib/mysql

[client]
socket = /tmp/mysql.sock
`
	got := dbCapRender(raw, 256, 40)
	idxMysqld := strings.Index(got, "[mysqld]")
	idxClient := strings.Index(got, "[client]")
	idxPool := strings.Index(got, "innodb_buffer_pool_size = 256M")
	if idxPool < 0 {
		t.Fatalf("没写进去：\n%s", got)
	}
	if !(idxMysqld < idxPool && idxPool < idxClient) {
		t.Fatalf("写错段了：pool 在 %d，mysqld 在 %d，client 在 %d\n%s", idxPool, idxMysqld, idxClient, got)
	}
}

func TestDBCapRenderNoSection(t *testing.T) {
	// 整份文件连 [mysqld] 都没有：补一段出来，而不是把键丢在文件顶层当垃圾
	got := dbCapRender("!includedir /etc/my.cnf.d\n", 512, 60)
	if !strings.Contains(got, "[mysqld]") {
		t.Fatalf("没补 [mysqld] 段：\n%s", got)
	}
	if !strings.Contains(got, "innodb_buffer_pool_size = 512M") || !strings.Contains(got, "max_connections = 60") {
		t.Fatalf("键没写进去：\n%s", got)
	}
	if !strings.Contains(got, "!includedir /etc/my.cnf.d") {
		t.Fatalf("原有内容被吃掉了：\n%s", got)
	}
}

// 幂等：用户手欠点两下"写进去"，配置里不该多出两份注释和两行重复键。
func TestDBCapRenderIdempotent(t *testing.T) {
	raw := "[mysqld]\ndatadir = /var/lib/mysql\n"
	once := dbCapRender(raw, 410, 40)
	twice := dbCapRender(once, 410, 40)
	if once != twice {
		t.Fatalf("跑两遍结果不一样（不幂等）：\n第一次：\n%s\n第二次：\n%s", once, twice)
	}
	if n := strings.Count(twice, dbCapMark); n != 1 {
		t.Fatalf("注释标记出现了 %d 次，应该只有 1 次", n)
	}
	if n := strings.Count(twice, dbCapPoolKey+" ="); n != 1 {
		t.Fatalf("buffer pool 出现了 %d 行，应该只有 1 行", n)
	}
}

// 同一个键在段里写了两遍（发行版配置里真会有）：改完只留一行，
// 否则 INI 后者覆盖前者，用户看到两行不同数字会以为改坏了。
func TestDBCapRenderDedup(t *testing.T) {
	raw := "[mysqld]\nmax_connections = 151\ninnodb_buffer_pool_size = 128M\nmax_connections = 200\n"
	got := dbCapRender(raw, 410, 40)
	if n := strings.Count(got, "max_connections"); n != 1 {
		t.Fatalf("max_connections 还有 %d 行：\n%s", n, got)
	}
	if !strings.Contains(got, "max_connections = 40") {
		t.Fatalf("值不对：\n%s", got)
	}
}

// 值能读回来：写进去的是 410M，读出来就是 410（MB）。
// 大小写、空格、等号两边留白都得分得清。
func TestDBCapFileValues(t *testing.T) {
	raw := `[mysqld]
Innodb_Buffer_Pool_Size = 410M
Max_Connections=40
`
	pool, conns := dbCapFileValues(raw)
	if pool != 410 {
		t.Fatalf("buffer pool 读成 %d，应该是 410", pool)
	}
	if conns != 40 {
		t.Fatalf("连接数读成 %d，应该是 40", conns)
	}
}

// 键看着像、其实是别的（innodb_buffer_pool_instances、max_connections_extra）不许被认成同一个。
func TestDBCapFileValuesNoFalseMatch(t *testing.T) {
	raw := "[mysqld]\ninnodb_buffer_pool_instances = 8\nmax_connections_extra = 99\n"
	pool, conns := dbCapFileValues(raw)
	if pool != -1 || conns != -1 {
		t.Fatalf("把相近的键认成目标键了：pool=%d conns=%d", pool, conns)
	}
}

// 算账用的必须和页面上那本账是同一套：dbCapSuggest 就是 buildCapacityPlan 的出口。
// 这里只验"账上的 buffer pool 不可能比数据库总预算还大"这条底线。
func TestDBCapSuggestWithinBudget(t *testing.T) {
	pool, conns, dbBudget, ok := dbCapSuggest()
	if !ok {
		t.Skip("这台机器读不到内存，跳过")
	}
	if pool > dbBudget {
		t.Fatalf("buffer pool %dM 超过了数据库预算 %dM", pool, dbBudget)
	}
	if conns < 40 {
		t.Fatalf("连接数 %d 少于地板 40", conns)
	}
}

// 用测试机上那份真实的配置当输入：段里六行别人的设置，一个都不许少、顺序也不许乱。
// 之前有一版把非目标键全删了，这条用例就是为它留的。
func TestDBCapRenderKeepsOtherKeys(t *testing.T) {
	raw := `[server]
[mysqld]
bind-address=127.0.0.1
datadir=/var/lib/mysql
socket=/var/lib/mysql/mysql.sock
log-error=/var/log/mariadb/mariadb.log
pid-file=/run/mariadb/mariadb.pid
#
# * Galera-related settings
#
[galera]
`
	got := dbCapRender(raw, 410, 40)
	keep := []string{
		"[server]", // 在文件最前面，顺序检查要按文件里的真实次序排
		"bind-address=127.0.0.1",
		"datadir=/var/lib/mysql",
		"socket=/var/lib/mysql/mysql.sock",
		"log-error=/var/log/mariadb/mariadb.log",
		"pid-file=/run/mariadb/mariadb.pid",
		"# * Galera-related settings",
		"[galera]",
	}
	prev := -1
	for _, k := range keep {
		i := strings.Index(got, k)
		if i < 0 {
			t.Fatalf("原有行被删掉了：%q\n%s", k, got)
		}
		if i < prev {
			t.Fatalf("原有行的顺序被打乱了：%q\n%s", k, got)
		}
		prev = i
	}
	// 两个新键必须贴在 pid-file 之后、那堆 galera 注释之前，
	// 不能漂到注释底下去让人以为是 galera 的配置
	iPid := strings.Index(got, "pid-file=/run/mariadb/mariadb.pid")
	iPool := strings.Index(got, "innodb_buffer_pool_size = 410M")
	iGal := strings.Index(got, "# * Galera-related settings")
	if !(iPid < iPool && iPool < iGal) {
		t.Fatalf("新键位置不对（pid=%d pool=%d galera注释=%d）：\n%s", iPid, iPool, iGal, got)
	}
}

// 有些发行版把 MariaDB 专属设置全放在 [mariadb] 段，文件里根本没有 [mysqld]。
// 这时候要写进已有的 [mariadb]，而不是另造一个 [mysqld] 段在人家文件里多开一块。
func TestDBCapRenderMariadbSectionOnly(t *testing.T) {
	raw := `[client]
socket = /run/mysqld/mysqld.sock

[mariadb]
bind-address = 127.0.0.1
datadir = /var/lib/mysql
`
	got := dbCapRender(raw, 512, 60)
	if strings.Contains(got, "[mysqld]") {
		t.Fatalf("文件里没有 [mysqld] 却造了一个：\n%s", got)
	}
	iMar := strings.Index(got, "[mariadb]")
	iPool := strings.Index(got, "innodb_buffer_pool_size = 512M")
	if iPool < 0 || iPool < iMar {
		t.Fatalf("[mariadb] 段里没写进去：\n%s", got)
	}
	if !strings.Contains(got, "datadir = /var/lib/mysql") {
		t.Fatalf("别人的键被删了：\n%s", got)
	}
}

// 两个段里各写了一个不同的值（真配置里见过）：改完整份文件只能剩一行，
// 否则 [mariadb] 覆盖 [mysqld]，用户看到两个数字会以为改了没生效。
func TestDBCapRenderTwoSectionsOneValue(t *testing.T) {
	raw := `[mysqld]
innodb_buffer_pool_size = 128M
datadir = /var/lib/mysql

[mariadb]
innodb_buffer_pool_size = 256M
`
	got := dbCapRender(raw, 410, 40)
	if n := strings.Count(got, "innodb_buffer_pool_size"); n != 1 {
		t.Fatalf("两个段加起来还有 %d 行 buffer pool：\n%s", n, got)
	}
	if n := strings.Count(got, "max_connections"); n != 1 {
		t.Fatalf("max_connections 有 %d 行：\n%s", n, got)
	}
	if !strings.Contains(got, "innodb_buffer_pool_size = 410M") {
		t.Fatalf("值不对：\n%s", got)
	}
	if !strings.Contains(got, "datadir = /var/lib/mysql") {
		t.Fatalf("别人的键被删了：\n%s", got)
	}
	// 整份文件里不该还留着旧数字
	if strings.Contains(got, "128M") || strings.Contains(got, "256M") {
		t.Fatalf("旧值没清干净：\n%s", got)
	}
	// 再跑一遍必须一样
	if again := dbCapRender(got, 410, 40); again != got {
		t.Fatalf("两个段的场景不幂等：\n%s\n---\n%s", got, again)
	}
}
