package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	updateGHOwner = "r8a6q7"
	updateGHRepo  = "sanyi-cloud-panel"

	// 资产名跟发版脚本、安装脚本共用同一套，改名三处要一起改。
	updateAssetBinPrefix = "sanyi-panel-linux-"
	updateAssetWeb       = "sanyi-panel-web.tar.gz"
	updateAssetSums      = "checksums.txt"

	updateMaxBinBytes  = 80 << 20 // 单个程序文件上限，防被塞垃圾
	updateMaxSumsBytes = 256 << 10
	updateDirName      = "update"
	updateResultName   = "result.txt"
	updateMinFreeDisk  = 200 << 20 // 换程序前至少留这么多空余
)

// updateRelease 两个平台字段名不一样，都收下，取值时按可用性挑。
type updateRelease struct {
	Tag        string `json:"tag_name"`
	Name       string `json:"name"`
	Body       string `json:"body"`
	Published  string `json:"published_at"`
	Created    string `json:"created_at"`
	Source     string `json:"-"`
	SourceRepo string `json:"-"`
}

func (r *updateRelease) when() string {
	if r.Published != "" {
		return r.Published
	}
	return r.Created
}

// Version 去掉 tag 上的 v 前缀，拿去做比较和显示。
func (r *updateRelease) Version() string {
	return strings.TrimPrefix(strings.TrimSpace(r.Tag), "v")
}

// 国内默认走 Gitee（GitHub 经常连不上）。设成空串就是「只用 GitHub」。
func updateGiteeOwner() string {
	if v, ok := os.LookupEnv("SANYI_GITEE_OWNER"); ok {
		return strings.TrimSpace(v)
	}
	return "sanyijituan"
}

func updateGiteeRepo() string {
	if v, ok := os.LookupEnv("SANYI_GITEE_REPO"); ok {
		return strings.TrimSpace(v)
	}
	return "sanyi-cloud-panel"
}

// parseVer 解析 1.3.0 / v1.3 / 1.4.0-beta 这类写法。解析不出来就不参与比较。
func parseVer(s string) (int, int, int, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return 0, 0, 0, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		parts = parts[:3]
	}
	var nums [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], true
}

// compareVer 返回 -1 / 0 / 1。任一边解析不了就返回 -2，调用方自己决定怎么说。
func compareVer(a, b string) int {
	am, an, ap, ok1 := parseVer(a)
	bm, bn, bp, ok2 := parseVer(b)
	if !ok1 || !ok2 {
		return -2
	}
	x := []int{am, an, ap}
	y := []int{bm, bn, bp}
	for i := 0; i < 3; i++ {
		if x[i] < y[i] {
			return -1
		}
		if x[i] > y[i] {
			return 1
		}
	}
	return 0
}

func updateHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 6 {
				return errors.New("跳转次数太多")
			}
			// 只允许 https：发版资产必须走加密通道，防止半路被换成别的东西
			if req.URL.Scheme != "https" {
				return fmt.Errorf("下载被引导到不安全的地址（%s），已放弃", req.URL.Scheme)
			}
			return nil
		},
	}
}

func httpFetchJSON(url string, out any, timeout time.Duration) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "sanyi-panel/"+PanelVersion)
	req.Header.Set("Accept", "application/json")
	resp, err := updateHTTPClient(timeout).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// httpDownload 下载到本地文件，超上限立刻中止（不把磁盘写满）。
func httpDownload(rawurl, dst string, limit int64) (int64, error) {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "sanyi-panel/"+PanelVersion)
	resp, err := updateHTTPClient(5 * time.Minute).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- 目标路径由面板自己的临时目录拼出
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > limit {
		return n, fmt.Errorf("文件超过 %d MB，拒绝装", limit>>20)
	}
	if n == 0 {
		return 0, errors.New("下回来是个空文件")
	}
	return n, nil
}

// downloadTo 按顺序试多个地址（Gitee → GitHub → 加速镜像），成功的那个返回其地址。
func downloadTo(dst string, urls []string, limit int64) (string, error) {
	var lastErr error
	for _, u := range urls {
		if _, err := httpDownload(u, dst, limit); err == nil {
			return u, nil
		} else {
			lastErr = err
			_ = os.Remove(dst)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载地址")
	}
	return "", lastErr
}

func fetchLatestRelease() (*updateRelease, error) {
	var problems []string

	if owner := updateGiteeOwner(); owner != "" {
		var r updateRelease
		u := fmt.Sprintf("https://gitee.com/api/v5/repos/%s/%s/releases/latest", owner, updateGiteeRepo())
		if err := httpFetchJSON(u, &r, 8*time.Second); err == nil && strings.TrimSpace(r.Tag) != "" {
			r.Source, r.SourceRepo = "gitee", "https://gitee.com/"+owner+"/"+updateGiteeRepo()
			return &r, nil
		} else if err != nil {
			problems = append(problems, "国内源："+err.Error())
		} else {
			problems = append(problems, "国内源：返回里没有版本号")
		}
	}

	var r updateRelease
	u := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", updateGHOwner, updateGHRepo)
	if err := httpFetchJSON(u, &r, 10*time.Second); err == nil && strings.TrimSpace(r.Tag) != "" {
		r.Source, r.SourceRepo = "github", "https://github.com/"+updateGHOwner+"/"+updateGHRepo
		return &r, nil
	} else if err != nil {
		problems = append(problems, "GitHub："+err.Error())
	} else {
		problems = append(problems, "GitHub：返回里没有版本号")
	}

	return nil, fmt.Errorf("查不到最新版（%s）。八成是这台机器连不上外网，或者发布仓库临时抽风，过一会儿再点一次", strings.Join(problems, "；"))
}

// updateAssetURLs 可被测试替换；生产永远走下面这份官方地址。
var updateAssetURLs = officialAssetURLs

// officialAssetURLs 一个资产的候选地址，依次尝试。
func officialAssetURLs(rel *updateRelease, asset string) []string {
	tag := strings.TrimSpace(rel.Tag)
	var out []string
	if owner := updateGiteeOwner(); owner != "" {
		out = append(out, fmt.Sprintf("https://gitee.com/%s/%s/releases/download/%s/%s",
			owner, updateGiteeRepo(), tag, asset))
	}
	gh := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s",
		updateGHOwner, updateGHRepo, tag, asset)
	out = append(out, gh, "https://ghfast.top/"+gh)
	return out
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- 只校验面板自己刚下到临时目录的文件
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// parseChecksums 认 `sha256 文件名`（中间空格或两个空格都行，文件名前可能带 *）。
func parseChecksums(b []byte) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		sum := strings.ToLower(f[0])
		if len(sum) != 64 {
			continue
		}
		name := filepath.Base(filepath.ToSlash(strings.TrimPrefix(f[len(f)-1], "*")))
		if name == "" || name == "." {
			continue
		}
		m[name] = sum
	}
	return m
}
