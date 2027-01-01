// 按人限量：一个站点管理员名下能用多少站、多少空间、多少流量。
//
// 为什么要有这个：把面板卖给（或借给）别人时，最怕的不是他改坏自己的站，
// 而是他把整台机器吃满——建五十个站把进程数顶死、传几个 G 的图把盘塞满、
// 一个月跑掉别人一年的流量。这些在「他有没有权限」之外，是另一层：
// 他有权限，但只该有这么多。
//
// 口径：
//   - 0 一律当「不限」。老账号升级上来没有这三个字段，读出来就是 0，行为跟以前一样。
//   - 站数和空间是硬拦：建站、上传、解压、在线保存，超了当场拒，一个字节都不写。
//   - 流量只报不拦。流量是已经发出去的东西，回头去掐站只会让客户的站在半夜挂掉，
//     而且真掐了也省不回那笔钱。这里只把「这个月已经用了多少、还差多少」摆出来，
//     要不要限速、要不要升级，是人来定。
//   - 只对站点管理员生效。管理员是机器的主人，给他自己设上限只会把自己锁在门外。
package panel

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	// quotaDiskCacheTTL 空间用量缓存多久。dirSize 要遍历整棵目录树，
	// 每传一个文件都全盘走一遍，几万个文件的站会被拖慢，所以缓存一小会儿。
	// 自己写盘之后会主动让缓存失效，用户看到的仍是准数。
	quotaDiskCacheTTL = 45 * time.Second
)

// tenantQuota 一个人的额度。三个 0 都表示不限。
type tenantQuota struct {
	Sites     int   `json:"sites"`
	DiskMB    int64 `json:"disk_mb"`
	TrafficGB int64 `json:"traffic_gb"`
}

func (q tenantQuota) unlimited() bool {
	return q.Sites <= 0 && q.DiskMB <= 0 && q.TrafficGB <= 0
}

// quotaOf 从账号上取额度。账号不存在当作不限（调用方自己会先挡掉不存在）。
func quotaOf(u *User) tenantQuota {
	if u == nil {
		return tenantQuota{}
	}
	return tenantQuota{Sites: u.QuotaSites, DiskMB: u.QuotaDiskMB, TrafficGB: u.QuotaTrafficGB}
}

// sitesOfOwner 这个人名下的站。归属按 OwnerID 算，跟「我的网站」里看到的一致。
func sitesOfOwner(owner int) []Site {
	out := make([]Site, 0, 4)
	if owner <= 0 {
		return out
	}
	for _, s := range db.Sites {
		if s.OwnerID == owner {
			out = append(out, s)
		}
	}
	return out
}

// ownerOfPath 一个绝对路径落在谁的站里。找不到就当没主人（管理员的地盘）。
func ownerOfPath(abs string) int {
	best := 0
	bestLen := -1
	for _, s := range db.Sites {
		root := siteRoot(s)
		if root == "" {
			continue
		}
		if withinDir(abs, root) && len(root) > bestLen {
			best, bestLen = s.OwnerID, len(root)
		}
	}
	return best
}

// ---------- 空间 ----------

type quotaDiskEntry struct {
	used int64
	at   time.Time
}

var (
	quotaDiskMu    sync.Mutex
	quotaDiskCache = map[int]quotaDiskEntry{}
)

// tenantDiskUsed 这个人名下所有站一共占了多少字节。带缓存，写盘后主动失效。
func tenantDiskUsed(owner int) int64 {
	if owner <= 0 {
		return 0
	}
	quotaDiskMu.Lock()
	if e, ok := quotaDiskCache[owner]; ok && time.Since(e.at) < quotaDiskCacheTTL {
		quotaDiskMu.Unlock()
		return e.used
	}
	quotaDiskMu.Unlock()

	var total int64
	for _, s := range sitesOfOwner(owner) {
		total += dirSize(siteRoot(s))
	}
	quotaDiskMu.Lock()
	quotaDiskCache[owner] = quotaDiskEntry{used: total, at: time.Now()}
	quotaDiskMu.Unlock()
	return total
}

// quotaDiskInvalidate 自己刚写完/删完盘，把缓存丢掉，别让下一次判断用旧数。
func quotaDiskInvalidate(owner int) {
	if owner <= 0 {
		return
	}
	quotaDiskMu.Lock()
	delete(quotaDiskCache, owner)
	quotaDiskMu.Unlock()
}

// ---------- 流量 ----------

// tenantTrafficUsed 这个月这个人名下所有站一共发出去多少字节。
// 直接读面板自己的流量账，不额外采样。
func tenantTrafficUsed(owner int) int64 {
	if owner <= 0 {
		return 0
	}
	trafficMu.Lock()
	st := loadTrafficLocked(time.Now().Format("2006-01"))
	var total int64
	for _, s := range sitesOfOwner(owner) {
		if x := st.Sites[s.Name]; x != nil {
			total += x.Bytes
		}
	}
	trafficMu.Unlock()
	return total
}

// ---------- 拦截 ----------

var errQuotaSites = errors.New("quota sites")
var errQuotaDisk = errors.New("quota disk")

// quotaSiteRefusal 能不能再建一个站。返回空串表示可以。
func quotaSiteRefusal(owner int) string {
	u := db.userByID(owner)
	if u == nil || u.Role != RoleSite {
		return ""
	}
	q := quotaOf(u)
	if q.Sites <= 0 {
		return ""
	}
	have := len(sitesOfOwner(owner))
	if have >= q.Sites {
		return fmt.Sprintf("这个账号最多 %d 个网站，现在已经 %d 个了。要再加站，让管理员把这个号的上限调高", q.Sites, have)
	}
	return ""
}

// quotaDiskLeft 这个路径还允许再写多少字节。
// owner 为 0 或 left<0 表示不限（管理员、没主人、没设上限）。
func quotaDiskLeft(path string) (owner int, left int64) {
	owner = ownerOfPath(path)
	if owner <= 0 {
		return 0, -1
	}
	u := db.userByID(owner)
	if u == nil || u.Role != RoleSite {
		return 0, -1
	}
	q := quotaOf(u)
	if q.DiskMB <= 0 {
		return owner, -1
	}
	return owner, (q.DiskMB << 20) - tenantDiskUsed(owner)
}

// quotaDiskRefusal 往这个路径再写 add 字节行不行。返回空串表示可以。
// 只对站点管理员生效；管理员、没有主人的目录一律放行。
func quotaDiskRefusal(path string, add int64) string {
	owner := ownerOfPath(path)
	if owner <= 0 {
		return ""
	}
	u := db.userByID(owner)
	if u == nil || u.Role != RoleSite {
		return ""
	}
	q := quotaOf(u)
	if q.DiskMB <= 0 {
		return ""
	}
	limit := q.DiskMB << 20
	used := tenantDiskUsed(owner)
	if used+add > limit {
		return fmt.Sprintf("这个账号的网站空间是 %s，已经用了 %s，这次要写 %s，超了。先清点东西，或者让管理员把上限调高",
			humanSize(limit), humanSize(used), humanSize(add))
	}
	return ""
}

// ---------- 对外 ----------

// quotaView 一个人当前的额度与用量，页面和接口共用一份口径。
func quotaView(u *User) map[string]any {
	q := quotaOf(u)
	sites := len(sitesOfOwner(u.ID))
	disk := tenantDiskUsed(u.ID)
	traffic := tenantTrafficUsed(u.ID)
	out := map[string]any{
		"username":         u.Username,
		"role":             u.Role,
		"unlimited":        q.unlimited(),
		"quota_sites":      q.Sites,
		"quota_disk_mb":    q.DiskMB,
		"quota_traffic_gb": q.TrafficGB,
		"sites_used":       sites,
		"disk_used":        disk,
		"disk_used_str":    humanSize(disk),
		"traffic_used":     traffic,
		"traffic_used_str": humanSize(traffic),
	}
	if q.Sites > 0 {
		out["sites_left"] = maxInt(q.Sites-sites, 0)
		out["sites_over"] = sites > q.Sites
	}
	if q.DiskMB > 0 {
		limit := q.DiskMB << 20
		out["disk_limit"] = limit
		out["disk_limit_str"] = humanSize(limit)
		out["disk_left"] = maxInt64(limit-disk, 0)
		out["disk_left_str"] = humanSize(maxInt64(limit-disk, 0))
		out["disk_over"] = disk > limit
	}
	if q.TrafficGB > 0 {
		limit := q.TrafficGB << 30
		out["traffic_limit"] = limit
		out["traffic_limit_str"] = humanSize(limit)
		out["traffic_left"] = maxInt64(limit-traffic, 0)
		out["traffic_over"] = traffic > limit
	}
	return out
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// apiQuotaMine 当前登录人自己的额度和用量。站点管理员、客户都能看；
// 管理员没额度，回一份 unlimited，页面据此不显示这一块。
func apiQuotaMine(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u == nil {
		errJSON(w, http.StatusUnauthorized, codeUnauthorized, "未登录或登录已过期")
		return
	}
	okJSON(w, quotaView(u), "ok")
}

// quotaForSiteRoot 给文件页用：这个目录属于谁、还剩多少空间。
// 站点管理员拿它算「还能传多少」，管理员拿到 unlimited。
func quotaForSiteRoot(root string) map[string]any {
	owner := ownerOfPath(root)
	if owner <= 0 {
		return map[string]any{"unlimited": true}
	}
	u := db.userByID(owner)
	if u == nil {
		return map[string]any{"unlimited": true}
	}
	return quotaView(u)
}

// setUserQuota 把请求里的三个额度写到账号上。传了才改，没传保持原样；
// 传 0 就是「不限」。负数当错误拒掉——负数没有含义，静默当 0 会让人以为设上了。
func setUserQuota(u *User, m map[string]any) error {
	if v, ok := m["quota_sites"]; ok {
		n := intFromAny(v, u.QuotaSites)
		if n < 0 {
			return errors.New("网站个数上限不能是负数，填 0 表示不限")
		}
		u.QuotaSites = n
	}
	if v, ok := m["quota_disk_mb"]; ok {
		n := int64(intFromAny(v, int(u.QuotaDiskMB)))
		if n < 0 {
			return errors.New("空间上限不能是负数，填 0 表示不限")
		}
		u.QuotaDiskMB = n
	}
	if v, ok := m["quota_traffic_gb"]; ok {
		n := int64(intFromAny(v, int(u.QuotaTrafficGB)))
		if n < 0 {
			return errors.New("流量上限不能是负数，填 0 表示不限")
		}
		u.QuotaTrafficGB = n
	}
	return nil
}

// archiveUncompressedSize 压缩包解开之后大概占多少字节。
// zip 直接读中央目录里的原始大小；tar.gz 得顺着流读一遍包头（不落盘）。
// 读不出来就返回 0，调用方按「不知道」处理，不因此拒绝用户。
func archiveUncompressedSize(kind, pkgAbs string) int64 {
	switch kind {
	case "zip":
		zr, err := zip.OpenReader(pkgAbs)
		if err != nil {
			return 0
		}
		defer zr.Close()
		var total int64
		for _, f := range zr.File {
			total += int64(f.UncompressedSize64)
		}
		return total
	case "targz":
		f, err := os.Open(pkgAbs) // #nosec G304 -- 路径已在 apiFilesUnzip 里通过 scope 校验
		if err != nil {
			return 0
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return 0
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		var total int64
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if h.Size > 0 {
				total += h.Size
			}
		}
		return total
	}
	return 0
}

// quotaSummaryLine 一句话说清「还能放多少」，给文件页顶上用。
func quotaSummaryLine(root string) string {
	v := quotaForSiteRoot(root)
	if b, _ := v["unlimited"].(bool); b {
		return ""
	}
	if s, ok := v["disk_left_str"].(string); ok {
		return "这个站还能放 " + s
	}
	return ""
}
