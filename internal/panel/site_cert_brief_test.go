package panel

// 网站列表那一格"加密锁"的判据测试。
// 这一格写错不会报错，只会让人以为"已经有锁了"或"还没锁"——
// 两种都是把人往坑里带，所以每个状态都钉一条。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSiteCertBriefStates(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			cp := filepath.Join(dir, "fullchain.pem")
			kp := filepath.Join(dir, "key.pem")
			for _, p := range []string{cp, kp} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			db.Certs = nil // 先当台账是空的

			// 1. 没绑域名：不该说"没加锁"，该说"没域名"——让人先去绑域名
			if st, tx := siteCertBrief(""); st != "nohost" || !strings.Contains(tx, "域名") {
				t.Fatalf("空域名应该是 nohost/没域名，实际 %q/%q", st, tx)
			}
			if st, _ := siteCertBrief("   "); st != "nohost" {
				t.Fatalf("空白域名也该当没域名，实际 %q", st)
			}

			// 2. 有域名、台账里没有：没有
			if st, tx := siteCertBrief("nocert.test"); st != "none" {
				t.Fatalf("没证书应该是 none，实际 %q/%q", st, tx)
			}

			// 3. 台账有、文件在、离到期还远：有效
			db.Certs = []SSLCert{{
				ID: 1, Domain: "ok.test", CertPath: cp, KeyPath: kp,
				ValidTo: time.Now().AddDate(0, 2, 0).Format("2006-01-02 15:04:05"),
			}}
			if st, tx := siteCertBrief("ok.test"); st != "ok" || !strings.HasPrefix(tx, "有效至") {
				t.Fatalf("长期有效应该是 ok/有效至…，实际 %q/%q", st, tx)
			}

			// 4. 十天内到期：要提前提醒，别等过期才亮红
			db.Certs[0].ValidTo = time.Now().Add(5*24*time.Hour + 2*time.Hour).Format("2006-01-02 15:04:05")
			if st, tx := siteCertBrief("ok.test"); st != "soon" || !strings.Contains(tx, "5") {
				t.Fatalf("快到期应该是 soon/还剩 5 天，实际 %q/%q", st, tx)
			}

			// 5. 到期时间按本机时区算：离到期 3 小时，不能被 UTC 差出 8 小时算成"已过期"
			db.Certs[0].ValidTo = time.Now().Add(3 * time.Hour).Format("2006-01-02 15:04:05")
			if st, _ := siteCertBrief("ok.test"); st != "soon" {
				t.Fatalf("还剩 3 小时应该算 soon，实际 %q", st)
			}

			// 6. 真的过期了
			db.Certs[0].ValidTo = time.Now().Add(-time.Hour).Format("2006-01-02 15:04:05")
			if st, tx := siteCertBrief("ok.test"); st != "expired" || !strings.Contains(tx, "过期") {
				t.Fatalf("过期应该是 expired/已过期，实际 %q/%q", st, tx)
			}

			// 7. 台账写着有、证书文件被删了：不能显示成绿的——
			//    配置里引着不存在的证书，nginx 起不来，站是打不开的
			if err := os.Remove(cp); err != nil {
				t.Fatal(err)
			}
			if st, _ := siteCertBrief("ok.test"); st != "none" {
				t.Fatalf("证书文件没了就该回到 none，实际 %q", st)
			}
		})
	})
}

// 一张证书管主域名 + www 时，列表里两个站（或者同一个站的 www 写法）
// 都该认出这张证书，不能只认"名字一模一样"的那条台账。
func TestSiteCertBriefCoversWWW(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			dir := t.TempDir()
			cp := filepath.Join(dir, "c.pem")
			kp := filepath.Join(dir, "k.pem")
			for _, p := range []string{cp, kp} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			db.Certs = []SSLCert{{
				ID: 2, Domain: "pair.test", Domains: []string{"pair.test", "www.pair.test"},
				CertPath: cp, KeyPath: kp,
				ValidTo: time.Now().AddDate(0, 3, 0).Format("2006-01-02 15:04:05"),
			}}
			if st, _ := siteCertBrief("www.pair.test"); st != "ok" {
				t.Fatalf("证书覆盖 www 时也该认，实际 %q", st)
			}
		})
	})
}
