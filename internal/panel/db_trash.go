// 数据库回收站：删库之前先留一份，30 天之内能捞回来。
//
// 为什么要有这个：
// 删站早就有回收站兜底，删库却是一键 DROP DATABASE —— 手一抖，客户几年的数据就没了，
// 面板里连个后悔的入口都没有。这里补上：删之前先把库导出成 .sql.gz 落到数据目录，
// 台账里记一条，页面上给个「捞回来」。
//
// 一条硬规矩：**导出失败就不删**。宁可这一次删不掉，也不能删完发现没备份。
// 另一条：导入用的 SQL 全程走标准输入，密码绝不进命令行参数（ps 里能看见）。

package panel

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// dbTrashKeepDays 备份留多少天。跟站点回收站一个口径，用户不用记两套规矩。
	dbTrashKeepDays = 30
	// dbTrashQuota 回收站最多占多少磁盘。超了就不许再删库，先让人清。
	// 定 5G 是拍的：一般站点的库几十兆到几百兆，压完更小，够放几十个。
	dbTrashQuota = 5 << 30
)

// DbTrashItem 一条「删掉的库」记录。字段基本照抄 Database，
// 因为捞回来要按原样重建——库名、账号、密码、绑哪个站，一个都不能少。
type DbTrashItem struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	DbType    string `json:"db_type"`
	Charset   string `json:"charset"`
	Account   string `json:"account"`
	Password  string `json:"password,omitempty"`
	Host      string `json:"host"`
	SiteName  string `json:"site_name"`
	Remark    string `json:"remark"`
	File      string `json:"file"`
	Size      int64  `json:"size"` // 压缩后的大小，页面上显示用
	Rows      int64  `json:"rows,omitempty"`
	DeletedAt string `json:"deleted_at"`
	DeletedBy string `json:"deleted_by"`
	ExpireAt  string `json:"expire_at"`
}

func dbTrashRoot() string { return filepath.Join(DataDir, "db-trash") }

// dbTrashUsed 现有备份占了多少磁盘（只看台账里还留着的那些）。
func dbTrashUsed() int64 {
	var total int64
	for _, t := range db.DbTrash {
		total += t.Size
	}
	return total
}

func dbTrashExpireAt(t time.Time) string {
	return t.Add(dbTrashKeepDays * 24 * time.Hour).Format("2006-01-02 15:04:05")
}

// gunzipLimit 算一个压缩包解开后最多认多大。三样取小：
//
//	压缩包大小的 2000 倍（正常 SQL 备份几十倍封顶；重复度极高的表能到两三百倍，这一档是给它留的余量）
//	16 GiB（绝对天花板，防着超大文件把盘写满）
//	所在地磁盘剩余空间的九成（盘本来就快满了，更不能让它解）
//
// 文件读不到就按天花板算，宁可放过也不误杀正常备份。
func gunzipLimit(src, dst string) int64 {
	const hardCap = int64(16) << 30
	lim := hardCap
	if st, err := os.Stat(src); err == nil && st.Size() > 0 {
		if v := st.Size() * 2000; v > 0 && v < lim {
			lim = v
		}
	}
	if free := freeBytesAt(filepath.Dir(dst)); free > 0 && free*9/10 < lim {
		lim = free * 9 / 10
	}
	if lim < 1 {
		lim = 1
	}
	return lim
}

// gunzipTo 把 .gz 解开写成普通文件。用标准库而不是调 gzip 命令，
// 少一个外部依赖，测试里也好造数据。
func gunzipTo(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 -- src 来自台账里的备份路径，由程序自己拼出
	if err != nil {
		return err
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		return fmt.Errorf("备份文件坏了，解不开：%v", err)
	}
	defer zr.Close()
	out, err := os.Create(dst) // #nosec G304 -- dst 在数据目录下的临时区
	if err != nil {
		return err
	}
	// 解压要设上限，不然一个几十 KB 的备份能把盘写满：gzip 的膨胀倍数没有上限，
	// 有人故意做个"解压炸弹"放进来，看起来人畜无害，一还原就把整台机器拖死。
	// 正常数据库备份（SQL 文本）压缩比 5~15 倍，给 200 倍余量已经很宽了。
	limit := gunzipLimit(src, dst)
	if _, err := io.Copy(out, io.LimitReader(zr, limit+1)); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("解压到一半失败：%v", err)
	}
	if st, serr := os.Stat(dst); serr == nil && st.Size() > limit {
		out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("这个备份解开后大得离谱（超过上限），不像正常备份，先不还原")
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// gzipTo 把 src 压成 dst，压完返回大小。
func gzipTo(src, dst string) (int64, error) {
	in, err := os.Open(src) // #nosec G304 -- src 是刚导出的临时文件
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.Create(dst) // #nosec G304 -- dst 在数据目录下的回收站
	if err != nil {
		return 0, err
	}
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, in); err != nil {
		zw.Close()
		out.Close()
		_ = os.Remove(dst)
		return 0, err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return 0, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return 0, err
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// takeDbSnapshot 把一个库导出到回收站，成功返回那条记录（还没进台账）。
// 任何一步失败都不留垃圾文件，让调用方直接放弃删除。
func takeDbSnapshot(rec Database, by string) (*DbTrashItem, error) {
	if err := os.MkdirAll(dbTrashRoot(), 0o700); err != nil {
		return nil, fmt.Errorf("回收站目录建不起来（%v），这次先不删", err)
	}
	// 编号要占自增表、占用量要读台账，这两下用短锁；导出本身在锁外
	// （大库几十秒到几分钟，占着锁就是全站陪着等）。
	// 注意：调用方必须不持锁，否则这里自锁。
	storeMu.Lock()
	id := db.next("db_trash")
	storeMu.Unlock()
	raw := filepath.Join(dbTrashRoot(), fmt.Sprintf("%d-%s.sql", id, rec.Name))
	final := raw + ".gz"

	// 先把库导出来，导不出来就到此为止
	if err := dumpDatabase(rec, raw); err != nil {
		_ = os.Remove(raw)
		return nil, fmt.Errorf("%s 导出没成功，为了保险这次先不删（%v）", rec.Name, err)
	}
	size, err := gzipTo(raw, final)
	_ = os.Remove(raw)
	if err != nil {
		_ = os.Remove(final)
		return nil, fmt.Errorf("%s 压缩没成功，为了保险这次先不删（%v）", rec.Name, err)
	}

	// 容量闸门：放不下就不删，别把机器撑爆
	storeMu.RLock()
	used := dbTrashUsed()
	storeMu.RUnlock()
	if used+size > dbTrashQuota {
		_ = os.Remove(final)
		return nil, fmt.Errorf("「删掉的库」已经占了 %s，再放这个（%s）就超上限了。先去数据库页把不要的旧备份彻底删掉", humanSize(used), humanSize(size))
	}

	t := &DbTrashItem{
		ID: id, Name: rec.Name, DbType: rec.DbType, Charset: rec.Charset,
		Account: rec.Account, Password: rec.Password, Host: rec.Host,
		SiteName: rec.SiteName, Remark: rec.Remark,
		File: final, Size: size,
		DeletedAt: now(), DeletedBy: by,
		ExpireAt: dbTrashExpireAt(time.Now()),
	}
	return t, nil
}

// 抽成变量是为了单测能造「库里已经没有这个库」的场面（真机上靠手删库触发）。
var dbExistsOnServerFn = dbExistsOnServer

// dbTrashSweep 清掉过期的备份，返回清了几条。启动时跑一次，
// 打开「删掉的库」时也跑一次——用户不进来也不会一直堆着。
func dbTrashSweep() int {
	if db == nil || len(db.DbTrash) == 0 {
		return 0
	}
	nowStr := now()
	kept := db.DbTrash[:0]
	removed := 0
	for _, t := range db.DbTrash {
		if t.ExpireAt != "" && t.ExpireAt < nowStr {
			_ = os.Remove(t.File)
			removed++
			continue
		}
		kept = append(kept, t)
	}
	if removed > 0 {
		db.DbTrash = kept
		db.save()
	}
	return removed
}

// ---------- 接口 ----------

func apiDbTrashList(w http.ResponseWriter, r *http.Request) {
	dbTrashSweep()
	// 密码不回传：这一页只需要知道"删了什么、多大、什么时候能捞"，
	// 密码留在台账里给还原用，用不着在浏览器里过一遍。
	list := make([]map[string]any, 0, len(db.DbTrash))
	for _, t := range db.DbTrash {
		list = append(list, map[string]any{
			"id": t.ID, "name": t.Name, "account": t.Account, "site_name": t.SiteName,
			"remark": t.Remark, "size": t.Size, "size_text": humanSize(t.Size),
			"deleted_at": t.DeletedAt, "deleted_by": t.DeletedBy, "expire_at": t.ExpireAt,
		})
	}
	okJSON(w, map[string]any{
		"items":      list,
		"total":      len(list),
		"used":       dbTrashUsed(),
		"used_text":  humanSize(dbTrashUsed()),
		"quota":      int64(dbTrashQuota),
		"quota_text": humanSize(dbTrashQuota),
		"keep_days":  dbTrashKeepDays,
	}, "ok")
}

func apiDbTrashRestore(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	var idx = -1
	for i := range db.DbTrash {
		if db.DbTrash[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		failJSON(w, "这条备份找不到了，可能已经过期清掉了", 1)
		return
	}
	t := db.DbTrash[idx]
	if _, err := os.Stat(t.File); err != nil {
		failJSON(w, "备份文件不见了（"+t.File+"），这条记录恢复不了，可以把它彻底删掉", 1)
		return
	}
	// 库名被重新占用了就不给还原，否则两边打架
	for _, d := range db.Dbs {
		if d.Name == t.Name {
			failJSON(w, "现在又有一个叫 "+t.Name+" 的库了。要是想换回来，先把它删掉或者改个名", 1)
			return
		}
	}
	// 账号还被别的库用着：还原会把人家密码改掉，这个必须拦住说清楚
	for _, d := range db.Dbs {
		if d.Account != "" && d.Account == t.Account {
			failJSON(w, "账号 "+t.Account+" 现在还被库 "+d.Name+" 用着。直接捞回来会把那个库的密码一起改掉。要还原的话，先把 "+d.Name+" 换个账号，或者手工把 "+t.File+" 解开自己导入", 1)
			return
		}
	}

	// 解压到临时文件再灌回去：importDatabase 是吃普通文件的
	tmp, err := os.CreateTemp("", "sanyi-dbrestore-*.sql")
	if err != nil {
		failJSON(w, "临时文件建不起来："+err.Error(), 1)
		return
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)
	if err := gunzipTo(t.File, tmpPath); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}

	pw := t.Password
	if strings.TrimSpace(pw) == "" {
		pw = randomPassword(24)
	}
	rec, err := createDatabaseManual(createDatabaseInput{
		Name: t.Name, Account: t.Account, Password: pw,
		SiteName: t.SiteName, Remark: t.Remark,
	})
	if err != nil {
		failJSON(w, "库没建起来："+err.Error(), 1)
		return
	}
	if err := importDatabase(*rec, tmpPath); err != nil {
		// 库建好了数据没进去：别偷偷删库，把情况说清楚，文件还留着
		failJSON(w, "库已经建好了，但数据没灌进去（"+err.Error()+"）。备份文件还在 "+t.File+"，可以手工导入", 1)
		return
	}

	// 成了：台账去掉这条，备份文件删掉
	db.DbTrash = append(db.DbTrash[:idx], db.DbTrash[idx+1:]...)
	db.save()
	_ = os.Remove(t.File)
	db.logOp(sessionOf(r).Username, "还原数据库", t.Name)
	msg := "库 " + t.Name + " 已经捞回来了，账号还是 " + rec.Account
	if t.Password == "" {
		msg += "，密码是面板新生成的，去数据库页看一下"
	} else {
		msg += "，密码还是原来的"
	}
	okJSON(w, map[string]any{"id": rec.ID, "name": rec.Name, "account": rec.Account}, msg)
}

// dbTrashPurge 彻底删掉一条库备份。
// 顺序照回收站那条：先删文件，删成功了才摘台账。原来是不管删成没删成都摘，
// 删不掉的那份（几百兆的 .sql.gz）就成了"磁盘上占着、页面里看不到"的东西。
// 文件本来就不在了（被人手删过）也算删成功——这条记录留着也没用。
func dbTrashPurge(id int, user string) error {
	storeMu.RLock()
	var file, name string
	found := false
	for _, t := range db.DbTrash {
		if t.ID == id {
			file, name, found = t.File, t.Name, true
			break
		}
	}
	storeMu.RUnlock()
	if !found {
		return fmt.Errorf("这条备份找不到了")
	}
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删不掉这个备份文件（%v），它还在磁盘上占地方，过一会儿再试", err)
	}
	storeMu.Lock()
	keep := make([]DbTrashItem, 0, len(db.DbTrash))
	for _, t := range db.DbTrash {
		if t.ID != id {
			keep = append(keep, t)
		}
	}
	db.DbTrash = keep
	db.logOp(user, "彻底删除数据库备份", name)
	db.save()
	storeMu.Unlock()
	return nil
}

func apiDbTrashPurge(w http.ResponseWriter, r *http.Request) {
	if err := dbTrashPurge(pathID(r, "id"), sessionOf(r).Username); err != nil {
		failJSON(w, err.Error(), 1)
		return
	}
	okJSON(w, nil, "备份已彻底删掉，捡不回来了")
}
