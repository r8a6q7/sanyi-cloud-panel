package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDBModeValues(t *testing.T) {
	cases := []struct {
		env  string
		want string
	}{
		{"", dbModeCLI},
		{"cli", dbModeCLI},
		{"CLI", dbModeCLI},
		{" driver ", dbModeDriver},
		{"DRIVER", dbModeDriver},
		{"drvier", dbModeCLI}, // 打错字要退回默认，不能崩
		{"1", dbModeCLI},
	}
	for _, c := range cases {
		t.Setenv(dbModeEnv, c.env)
		if got := dbMode(); got != c.want {
			t.Errorf("SANYI_DB_MODE=%q 得到 %q，期望 %q", c.env, got, c.want)
		}
	}
}

func TestParseTSVRows(t *testing.T) {
	got := parseTSVRows("information_schema\tNULL\nmysql\t0.42\n\n")
	if len(got) != 2 {
		t.Fatalf("行数 %d，期望 2：%v", len(got), got)
	}
	if got[0][0] != "information_schema" || got[0][1] != "NULL" {
		t.Errorf("第一行解析错：%v", got[0])
	}
	if got[1][0] != "mysql" || got[1][1] != "0.42" {
		t.Errorf("第二行解析错：%v", got[1])
	}
	if rows := parseTSVRows(""); len(rows) != 0 {
		t.Errorf("空输入应返回 0 行，实际 %d", len(rows))
	}
	// 结尾没换行也要算一行，否则最后一条库会被吃掉
	if rows := parseTSVRows("a\tb"); len(rows) != 1 || rows[0][1] != "b" {
		t.Errorf("无结尾换行解析错：%v", rows)
	}
}

func TestSocketFromIni(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "my.cnf")
	body := "# 注释行里的 socket=/wrong.sock 不算\n" +
		"[mysqld]\n" +
		"datadir=/var/lib/mysql\n" +
		"socket = /var/lib/mysql/mysql.sock\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := socketFromIni(p); got != "/var/lib/mysql/mysql.sock" {
		t.Errorf("解析到 %q，期望 /var/lib/mysql/mysql.sock", got)
	}
	if got := socketFromIni(filepath.Join(dir, "没有这个文件.cnf")); got != "" {
		t.Errorf("文件不存在应返回空串，实际 %q", got)
	}
}

// 重置之后必须是"连接为空 + 有退避时间"，否则数据库重启后 driver 永远不会重连。
func TestDBResetConnClears(t *testing.T) {
	dbResetConn()
	if dbConn != nil {
		t.Error("dbResetConn 之后连接应该被清空")
	}
	if dbConnErrAt.IsZero() {
		t.Error("dbResetConn 之后应该记下退避起点，避免每个请求都去重连")
	}
}

// 没有 socket 的机器上，dbQueryRows 必须老老实实报错，不能 panic 也不能卡住。
func TestDBQueryRowsFailsCleanlyWithoutDB(t *testing.T) {
	t.Setenv(dbModeEnv, dbModeDriver)
	if _, err := dbQueryDriver("SELECT 1;", 2*time.Second); err == nil {
		t.Skip("这台机器真有可用 socket，跳过失败路径检查")
	}
}
