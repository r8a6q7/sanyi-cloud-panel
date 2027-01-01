package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestJudgeUpstream(t *testing.T) {
	t.Run("没挂CDN就闭嘴", func(t *testing.T) {
		st := judgeUpstream(true, "127.0.0.1", false, 1, "", false)
		if st.State != "none" || st.CanFix {
			t.Fatalf("应为 none 且没有按钮，实得 %+v", st)
		}
	})

	t.Run("域名指着别处且有开关开着，给按钮", func(t *testing.T) {
		st := judgeUpstream(false, "1.2.3.4", false, 1, "Cloudflare", true)
		if st.State != "cdn" {
			t.Fatalf("应为 cdn，实得 %q", st.State)
		}
		if !st.CanFix {
			t.Fatal("开着会打架的开关时必须给按钮")
		}
		if !strings.Contains(st.Detail, "1.2.3.4") || !strings.Contains(st.Detail, "Cloudflare") {
			t.Fatalf("说明里应写清指向和认出来的那层，实得 %q", st.Detail)
		}
	})

	t.Run("域名指着别处但本机没开跳转，不给按钮", func(t *testing.T) {
		st := judgeUpstream(false, "1.2.3.4", false, 1, "", false)
		if st.CanFix {
			t.Fatal("本机没开跳转时不该给按钮，按了也没东西可关")
		}
		if !strings.Contains(st.Action, "证书去那边续") {
			t.Fatalf("要告诉他证书去那边续，实得 %q", st.Action)
		}
	})

	t.Run("打转且本机开着跳转，话要说到点子上", func(t *testing.T) {
		st := judgeUpstream(true, "127.0.0.1", true, 8, "", true)
		if st.State != "loop" || !st.CanFix {
			t.Fatalf("打转必须能一键修，实得 %+v", st)
		}
		if !strings.Contains(st.Detail, "重定向次数过多") {
			t.Fatalf("要说明访客看到什么，实得 %q", st.Detail)
		}
	})

	t.Run("打转但本机没开跳转，指去 CDN", func(t *testing.T) {
		st := judgeUpstream(true, "127.0.0.1", true, 8, "", false)
		if st.CanFix {
			t.Fatal("本机没跳转，按钮点了也没用")
		}
		if !strings.Contains(st.Action, "CDN 控制台") {
			t.Fatalf("该叫他去 CDN 那边删规则，实得 %q", st.Action)
		}
	})
}

// 造一条正常的跳转链：http → 加 www → https，三跳落地，不该被判成打转。
func TestTraceRedirectsNormalChain(t *testing.T) {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/home", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/home", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	hops, looped, _ := traceRedirects(srv.URL+"/", upstreamMaxHops)
	if looped {
		t.Fatalf("正常链不该判打转，走过的路：%v", hops)
	}
	if len(hops) < 2 {
		t.Fatalf("至少该看见一次 301，实得 %v", hops)
	}
}

// 两边互相甩：A 甩 B、B 甩 A，必须认出来。
func TestTraceRedirectsLoop(t *testing.T) {
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/b", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/a", http.StatusMovedPermanently)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	hops, looped, _ := traceRedirects(srv.URL+"/a", upstreamMaxHops)
	if !looped {
		t.Fatalf("A 甩 B 再甩回 A 必须认成打转，实得 %v", hops)
	}
}

func TestCdnFromHeaders(t *testing.T) {
	cases := []struct {
		h    http.Header
		want string
	}{
		{http.Header{"Cf-Ray": {"abc"}}, "Cloudflare"},
		{http.Header{"Server": {"cloudflare"}}, "Cloudflare"},
		{http.Header{"X-Cache": {"HIT"}}, "CDN"},
		{http.Header{"Via": {"1.1 proxy"}}, "一层代理"},
		{http.Header{"Server": {"nginx"}}, ""},
	}
	for _, c := range cases {
		if got := cdnFromHeaders(c.h); got != c.want {
			t.Fatalf("cdnFromHeaders(%v) = %q，应为 %q", c.h, got, c.want)
		}
	}
}

// 没绑域名的站不查，也不吓人。
func TestDetectUpstreamNoDomain(t *testing.T) {
	st := detectUpstream(Site{ID: 1, Name: "t"})
	if st.State != "unknown" || st.CanFix {
		t.Fatalf("没域名应为 unknown 且无按钮，实得 %+v", st)
	}
}
