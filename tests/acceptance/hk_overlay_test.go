package acceptance_test

import (
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage/sqlite"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// 测试报文固定：一根 K 线的原始数量槽为 2。正常构建下香港基金分钟倍率为 100，
// overlay 只把市场 49 的分钟倍率改为 10，因此期望值由环境变量给出。
func hkFundMinuteScale(t *testing.T) int64 {
	t.Helper()
	raw := os.Getenv("TDX_ACCEPT_HK_FUND_MINUTE_SCALE")
	if raw == "" {
		return 100
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestHKFundMinuteRuleIsolation(t *testing.T) {
	c, err := tdx.DialExWith(minuteDial(t), tdx.WithRedial(false), tdx.WithLevel(tdx.LevelNone))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetTimeout(2 * time.Second)
	fundScale := hkFundMinuteScale(t)

	// 从原始报文经 SDK 和 pull 写入 SQLite，再按统一市场和代码回读。
	store, err := sqlite.NewPull(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, err := pull.New(&pull.Config{
		Store: store, ExPool: singlePool[tdx.ExClient]{c}, StartAt: "20260101", Minute: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	unit, ok := pull.Get(protocol.MarketHKFund.String())
	if !ok {
		t.Fatal("缺少香港基金 pull 适配器")
	}
	code := model.Code{Market: protocol.MarketHKFund, Code: "02800"}
	if err := unit.FetchMinute(s, code); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if got, want := rows[0].Volume, 2*fundScale; got != want {
		t.Fatalf("SQLite 分钟量=%d, want %d", got, want)
	}
	if rows[0].Close != 10 || rows[0].Open != 10 {
		t.Fatalf("SQLite 价格字段=%+v", rows[0])
	}
}
