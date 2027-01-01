package panel

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// 并发混合压测（配合 go test -race 跑）。
//
// 全局写锁只串行化"会改台账的写请求"，读请求是并发的；而豁免清单里的那几条
// （跑命令、查更新、告警扫描、搬迁扫描）根本不走全局锁。只要其中一条顺手
// 改了一下 db，就是"map 一边读一边写"——Go 会直接终止进程，不是报个错。
// 这个测试不判断业务对错，只让 -race 有机会抓到内存竞争。
func TestConcurrentMixedRequestsNoDataRace(t *testing.T) {
	withTestDBPath(t, func() {
		withTestDB(t, func() {
			u := mkUser(1, "admin", RoleAdmin)
			db.Users = []User{u}
			db.Settings["multi_user_enabled"] = "1"
			// 造点数据，让各个页面都有东西可读
			db.Sites = []Site{{ID: 1, Name: "demo", Domain: "demo.test", RootPath: "/tmp/sanyi-race", Status: 1}}
			db.Crons = []CronJob{{ID: 1, Name: "c", Timing: "0 0 1 1 *", Command: "true", Status: 1}}

			srv := httptest.NewServer(buildHandler())
			defer srv.Close()

			paths := []string{
				"/healthz", "/login",
				"/dashboard", "/sites", "/databases", "/files", "/trash",
				"/backup", "/cron", "/firewall", "/ssl", "/docker", "/apps",
				"/migrate",
				"/api/sites", "/api/trash", "/api/backups", "/api/cron",
				"/api/alerts", "/api/guard/status", "/api/system/overview",
				"/api/settings/logs?type=operation", "/api/tokens",
				"/api/backup/options", "/api/market/components",
				// 下面这几条是"豁免了全局写锁"的：跑命令、扫搬迁、扫告警。
				// 它们一旦顺手改台账，就会跟并发的读请求撞成 map 并发写。
				"/api/cron", "/api/migrate/scan",
			}

			var wg sync.WaitGroup
			client := &http.Client{}
			for round := 0; round < 4; round++ {
				for _, p := range paths {
					wg.Add(1)
					go func(p string) {
						defer wg.Done()
						req, _ := http.NewRequest("GET", srv.URL+p, nil)
						if resp, err := client.Do(req); err == nil {
							resp.Body.Close()
						}
					}(p)
				}
			}
			// 豁免路径里的"立即执行任务"：它会写 LastRun 并落盘
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req, _ := http.NewRequest("POST", srv.URL+"/api/cron/1/run", nil)
					if resp, err := client.Do(req); err == nil {
						resp.Body.Close()
					}
				}()
			}
			// 同时压几条写操作
			for i := 0; i < 6; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req, _ := http.NewRequest("POST", srv.URL+"/api/sites/1/toggle", nil)
					if resp, err := client.Do(req); err == nil {
						resp.Body.Close()
					}
				}()
			}
			wg.Wait()
		})
	})
}
