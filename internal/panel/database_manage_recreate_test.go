package panel

import (
	"strings"
	"testing"
)

// 重建库这一步要把台账里的库名、账号名直接拼进 SQL，所以格式必须在拼之前就挡住。
// 这些名字正常都过 validDbIdent（建库时就校验过），能走到“不寻常”这条路上的，
// 只有台账被手改过、或者从别处搬来一份老台账两种情况。
func TestRecreateDatabaseFromRecordRejectsOddIdent(t *testing.T) {
	cases := []struct {
		name    string
		rec     Database
		wantWho string
	}{
		{
			name:    "库名带反引号",
			rec:     Database{Name: "shop`; DROP DATABASE x; --", Account: "shop"},
			wantWho: "库的名字",
		},
		{
			name:    "库名带中文",
			rec:     Database{Name: "商店", Account: "shop"},
			wantWho: "库的名字",
		},
		{
			name:    "账号带单引号",
			rec:     Database{Name: "shop", Account: "o'brien"},
			wantWho: "账号名",
		},
		{
			name:    "账号带空格",
			rec:     Database{Name: "shop", Account: "a b"},
			wantWho: "账号名",
		},
		{
			name:    "库名以数字开头",
			rec:     Database{Name: "1shop", Account: ""},
			wantWho: "库的名字",
		},
	}
	for _, c := range cases {
		err := recreateDatabaseFromRecord(c.rec)
		if err == nil {
			t.Fatalf("%s：本该拒绝，却放过去了", c.name)
		}
		if !strings.Contains(err.Error(), c.wantWho) {
			t.Fatalf("%s：报错没点明是哪个字段（%v）", c.name, err)
		}
		if strings.Contains(err.Error(), "数据库服务") {
			t.Fatalf("%s：名字都不合规了，不该还去碰数据库服务（%v）", c.name, err)
		}
	}
}

// 账号为空是合法情况（早期手工加的库没记账号），这种情况不该被名字校验拦下，
// 而应该继续往后走，直到发现服务不可用为止。
func TestRecreateDatabaseFromRecordEmptyAccountPassesIdentCheck(t *testing.T) {
	err := recreateDatabaseFromRecord(Database{Name: "shop_ok", Account: ""})
	if err != nil && strings.Contains(err.Error(), "不寻常") {
		t.Fatalf("空账号是允许的，不该被名字校验拦下：%v", err)
	}
}
