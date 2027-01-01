package panel

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// 站点出站压缩。
//
// nginx 默认 gzip 是关的，而面板生成的站点配置里一条压缩设置都没有：
// 客户站点的每个 HTML、CSS、JS 都是原样发出去的。文本类压完通常只剩两三成，
// 同样一份内容，带宽和流量按比例往下掉。放在 http 级（conf.d 会被 include 进
// http 块），一次写好对这台机器上所有站点生效，包括不是面板建的站、包括存量站。
//
// 为什么不塞进每个站点的 server 块：那样每份配置都要多一段，改一次模板就得
// 给所有站重发一遍配置再 reload；而且漏掉一个站就漏一截。
const perfConfName = "perf"

// perfConfBody 这份配置的正文。只开压缩，不动别的——优化这件事越少碰越好。
//
// gzip_comp_level 取 5 不取 9：9 比 5 少省几个百分点，CPU 却要多花近一倍，
// 2 核的小机器上不值。
// gzip_proxied any：站点前面常有一层 CDN 或反代，不加这句，经过代理的请求就不压。
const perfConfBody = `# 由三亿控云生成：站点出站压缩。别手改，下次启动会覆盖回来。
# 只在浏览器说支持 gzip 时才压；图片、视频、压缩包原样发，不做无用功。
gzip on;
gzip_vary on;
gzip_comp_level 5;
gzip_min_length 1024;
gzip_proxied any;
gzip_types text/plain text/css text/xml application/javascript application/json application/xml application/rss+xml application/atom+xml image/svg+xml font/ttf font/otf application/vnd.ms-fontobject;
`

// ensurePerfConf 把全局压缩配置装到系统 nginx 里。
// 已经装好且内容一样就什么都不做（不改文件、不 reload）。
func ensurePerfConf() (installed bool, err error) {
	if DemoMode {
		return false, nil
	}
	path := filepath.Join(systemNginxConfDir, systemNginxPrefix+perfConfName+".conf")
	if b, e := os.ReadFile(path); e == nil && bytes.Equal(bytes.TrimSpace(b), bytes.TrimSpace([]byte(perfConfBody))) { // #nosec G304 -- 固定目录下的固定文件名
		return false, nil
	}
	tmp := filepath.Join(os.TempDir(), "sanyi-perf.conf")
	if e := os.WriteFile(tmp, []byte(perfConfBody), 0o644); e != nil { // #nosec G306 -- 无密钥
		return false, e
	}
	defer os.Remove(tmp)
	if _, code, e := runRoot("cp", []string{tmp, path}, nginxOpTimeout); e != nil || code != 0 {
		return false, fmt.Errorf("优化配置没写进系统 nginx，确认面板有 root 权限")
	}
	// 校验不过立刻撤回：宁可回到"不压缩"，也不能让整台机器的 nginx 起不来。
	if out, code, e := runRoot("nginx", []string{"-t"}, nginxOpTimeout); e != nil || code != 0 {
		_, _, _ = runRoot("rm", []string{"-f", path}, nginxOpTimeout)
		return false, fmt.Errorf("压缩配置没通过 nginx 校验，已撤回：%s", firstLine(out))
	}
	return true, reloadNginx()
}
