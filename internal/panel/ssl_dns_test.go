package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const acmeDNSSample = `[Fri Dec 18 22:31:07 CST 2026] Using CA: https://acme-v02.api.letsencrypt.org/directory
[Fri Dec 18 22:31:07 CST 2026] Create account key ok.
[Fri Dec 18 22:31:12 CST 2026] Add the following TXT record:
[Fri Dec 18 22:31:12 CST 2026] Domain: '_acme-challenge.example.com'
[Fri Dec 18 22:31:12 CST 2026] TXT value: '2m55JBBeNDxG81xiMGJgUd7Ntr29LaNG38n7i_pkQvo'
[Fri Dec 18 22:31:12 CST 2026] Please add the TXT records to the domains, and re-run with --renew.
`

func TestParseAcmeTXTRecords(t *testing.T) {
	recs := parseAcmeTXTRecords(acmeDNSSample)
	if len(recs) != 1 {
		t.Fatalf("应该抠出 1 条记录，实际 %d 条", len(recs))
	}
	if recs[0].Name != "_acme-challenge.example.com" {
		t.Errorf("记录名不对：%q", recs[0].Name)
	}
	if recs[0].Value != "2m55JBBeNDxG81xiMGJgUd7Ntr29LaNG38n7i_pkQvo" {
		t.Errorf("记录值不对：%q", recs[0].Value)
	}
}

// 一张证书带两个名字时 acme.sh 会打印两段，必须按顺序配上，不能串了。
func TestParseAcmeTXTRecordsTwoNames(t *testing.T) {
	out := acmeDNSSample +
		"[Fri Dec 18 22:31:13 CST 2026] Add the following TXT record:\n" +
		"[Fri Dec 18 22:31:13 CST 2026] Domain: '_acme-challenge.www.example.com'\n" +
		"[Fri Dec 18 22:31:13 CST 2026] TXT value: 'SECONDVALUE'\n"
	recs := parseAcmeTXTRecords(out)
	if len(recs) != 2 {
		t.Fatalf("应该抠出 2 条记录，实际 %d 条", len(recs))
	}
	if recs[1].Name != "_acme-challenge.www.example.com" || recs[1].Value != "SECONDVALUE" {
		t.Errorf("第二条配错了：%+v", recs[1])
	}
}

// 没记录也不能瞎编：宁可为空让上层报错，也不能给用户一条假的 TXT 去加。
func TestParseAcmeTXTRecordsEmpty(t *testing.T) {
	if got := parseAcmeTXTRecords("Skipping. Next renewal time is: ..."); len(got) != 0 {
		t.Fatalf("没有记录时应该返回空，实际 %+v", got)
	}
}

// 中文域名不能甩 xn-- 给用户，DNS 后台里认的是「测试.王强.中国」。
func TestTxtNameCN(t *testing.T) {
	cn := txtNameCN("_acme-challenge.xn--0zwm56d.xn--41t256b.xn--fiqs8s")
	if !strings.HasPrefix(cn, "_acme-challenge.") {
		t.Fatalf("_acme-challenge 前缀得留着，实际 %q", cn)
	}
	if strings.Contains(cn, "xn--") {
		t.Errorf("还甩着 xn-- 呢：%q", cn)
	}
	if !strings.Contains(cn, "中国") && !strings.Contains(cn, "王强") {
		t.Errorf("没转回中文：%q", cn)
	}
	// 纯英文域名原样返回，别画蛇添足
	if got := txtNameCN("_acme-challenge.example.com"); got != "_acme-challenge.example.com" {
		t.Errorf("英文域名被改坏了：%q", got)
	}
}

// 等用户加记录的这一步必须能跨重启活着：面板一升级就得重新要记录，
// 用户刚加的那条 TXT 就白加了。
func TestDNSWaitSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	old := DataDir
	DataDir = dir
	defer func() { DataDir = old }()

	sslJob = &sslJobState{steps: newSSLSteps()}
	recs := []dnsTxtRecord{{
		Name:   "_acme-challenge.example.com",
		NameCN: "_acme-challenge.example.com",
		Value:  "abc",
	}}
	sslJob.waitDNS(recs)

	if _, err := os.Stat(filepath.Join(dir, sslJobFileName)); err != nil {
		t.Fatalf("状态没落盘：%v", err)
	}

	// 模拟重启
	sslJob = &sslJobState{steps: newSSLSteps()}
	loadSSLJob()

	sslJob.mu.Lock()
	phase := sslJob.phase
	got := sslJob.dnsRecords
	running := sslJob.running
	sslJob.mu.Unlock()

	if phase != "dns" {
		t.Errorf("重启后 phase 应该是 dns，实际 %q", phase)
	}
	if running {
		t.Error("等用户加记录时不该是 running，页面会以为还在跑")
	}
	if len(got) != 1 || got[0].Value != "abc" {
		t.Errorf("重启后记录丢了：%+v", got)
	}
}

// 这条是给真机踩过的坑上锁：手动 DNS 模式**正常**非零退出（它在等用户加记录），
// 早先面板拿退出码当失败，明明记录都打出来了却报"80 端口验证没通过"。
// 判定只看输出，不看退出码。
func TestAcmeIssueSucceededIgnoresExitCode(t *testing.T) {
	if !acmeIssueSucceeded(acmeDNSSample) {
		t.Fatal("打印了 TXT 记录就应该算成功，跟退出码无关")
	}
	issued := "[x] Your cert is in: /root/.acme.sh/a_ecc/a.cer\n"
	if !acmeIssueSucceeded(issued) {
		t.Fatal("直接签成了也该算成功（授权还有效，不用加记录）")
	}
	if acmeIssueSucceeded("error: some unrelated failure") {
		t.Fatal("既没记录也没签成，不能算成功")
	}
}
